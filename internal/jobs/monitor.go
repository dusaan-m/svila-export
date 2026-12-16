package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
)

const maxConsecutiveNotFoundPolls = 5

func (m *Manager) launchYouTubeMonitor(job db.Job) {
	if m.statusChecker == nil || strings.TrimSpace(job.YouTubeVideoID) == "" {
		return
	}

	m.mu.Lock()
	started := m.started
	runCtx := m.runCtx
	m.mu.Unlock()
	if !started || runCtx == nil || runCtx.Err() != nil {
		return
	}

	m.monitorMu.Lock()
	if m.monitors == nil {
		m.monitors = make(map[string]context.CancelFunc)
	}
	if _, exists := m.monitors[job.ID]; exists {
		m.monitorMu.Unlock()
		return
	}
	monCtx, cancel := context.WithCancel(runCtx)
	m.monitors[job.ID] = cancel
	m.monitorWG.Add(1)
	m.monitorMu.Unlock()

	go func() {
		defer m.monitorWG.Done()
		defer func() {
			cancel()
			m.monitorMu.Lock()
			delete(m.monitors, job.ID)
			m.monitorMu.Unlock()
		}()
		if !job.PlaylistAdded && job.PlaylistError == "" && strings.TrimSpace(job.TargetPlaylistID) != "" {
			if updated, err := m.addVideoToPlaylistAndPersist(monCtx, &job); updated != nil {
				job = *updated
			} else if err != nil {
				m.logger.Error("recover YouTube playlist insertion failed", "job_id", job.ID, "err", err)
			}
		}
		m.monitorYouTubeJob(monCtx, job)
	}()
}

func (m *Manager) cancelYouTubeMonitor(jobID string) {
	m.monitorMu.Lock()
	cancel := m.monitors[jobID]
	m.monitorMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) notifyYouTubeProgress(job db.Job, prev *YouTubeProcessing, cur YouTubeProcessing) {
	if m.onYouTubeProgress != nil {
		m.onYouTubeProgress(job, prev, cur)
	}
	if m.notifier != nil && job.Status != db.JobStatusFailed {
		m.dispatchNotification(func(ctx context.Context) {
			m.notifier.NotifyYouTubeProgress(ctx, job, prev, cur)
		})
	}
}

func (m *Manager) monitorYouTubeJob(ctx context.Context, initialJob db.Job) {
	deadline := m.now().Add(m.youtubeMonitorTimeout)
	notFoundCount := 0

	if m.pollYouTubeOnce(ctx, initialJob.ID, deadline, &notFoundCount) {
		return
	}

	ticker := time.NewTicker(m.youtubePollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if m.pollYouTubeOnce(ctx, initialJob.ID, deadline, &notFoundCount) {
				return
			}
		}
	}
}

func (m *Manager) pollYouTubeOnce(ctx context.Context, jobID string, deadline time.Time, notFoundCount *int) bool {
	curJob, err := m.store.GetJob(ctx, jobID)
	if ctx.Err() != nil {
		return true
	}
	if errors.Is(err, db.ErrNotFound) {
		return true
	}
	if err != nil {
		m.logger.Warn("load youtube_processing job failed", "job_id", jobID, "err", err)
		return false
	}
	if curJob.Status != db.JobStatusYouTubeProcessing {
		return true
	}

	prev := ParseYouTubeProcessing(curJob.YTProcessingJSON)
	proc, err := m.statusChecker.CheckVideoProcessing(ctx, curJob.UserID, curJob.YouTubeVideoID)
	if ctx.Err() != nil {
		// Graceful shutdown: leave status='youtube_processing' untouched for startup recovery.
		return true
	}
	if err != nil {
		if errors.Is(err, ErrYouTubeAuthExpired) {
			msg := "Uploaded to YouTube, but authorization expired before processing finished — reconnect YouTube in Settings."
			updated, updErr := m.updateYouTubeProcessingDetached(curJob.ID, db.JobStatusCompleted, msg, curJob.YTProcessingJSON, true)
			if updErr != nil {
				if ctx.Err() != nil || monitorJobGoneOrChanged(updErr) {
					return true
				}
				m.logger.Warn("save youtube authorization-expired result failed", "job_id", curJob.ID, "err", updErr)
				return false
			}
			m.emitTransition(updated, true, true)
			return true
		}

		if errors.Is(err, ErrYouTubeVideoNotFound) {
			*notFoundCount++
			if *notFoundCount >= maxConsecutiveNotFoundPolls {
				msg := "Video was not found on YouTube (it may have been deleted)."
				updated, updErr := m.updateYouTubeProcessingDetached(curJob.ID, db.JobStatusFailed, msg, curJob.YTProcessingJSON, false)
				if updErr != nil {
					if ctx.Err() != nil || monitorJobGoneOrChanged(updErr) {
						return true
					}
					m.logger.Warn("save youtube not-found result failed", "job_id", curJob.ID, "err", updErr)
					return false
				}
				m.emitTransition(updated, true, true)
				m.dispatchNotification(func(ctx context.Context) {
					m.notifier.NotifyJobFailed(ctx, *updated)
				})
				return true
			}
		} else {
			m.logger.Warn("youtube processing check failed", "job_id", curJob.ID, "err", err)
		}

		if !m.now().Before(deadline) {
			return m.completeMonitorOnTimeout(ctx, curJob, prev, prev)
		}
		return false
	}

	*notFoundCount = 0
	now := m.now()
	if proc.CheckedAt == nil {
		t := now
		proc.CheckedAt = &t
	}
	if prev != nil {
		if prev.PlayableAt != nil && proc.PlayableAt == nil {
			proc.PlayableAt = prev.PlayableAt
		}
		if prev.HDReadyAt != nil && proc.HDReadyAt == nil {
			proc.HDReadyAt = prev.HDReadyAt
		}
		if proc.SourceQuality == "" && prev.SourceQuality != "" {
			proc.SourceQuality = prev.SourceQuality
		}
	}
	if proc.Playable && proc.PlayableAt == nil {
		t := now
		proc.PlayableAt = &t
	}
	if proc.HDReady && proc.HDReadyAt == nil {
		t := now
		proc.HDReadyAt = &t
	}

	if isYouTubeProcessingFailed(*proc) {
		reason := proc.FailureReason
		if reason == "" {
			if proc.UploadStatus != "" {
				reason = "upload " + proc.UploadStatus
			} else {
				reason = "processing " + proc.ProcessingStatus
			}
		}
		msg := fmt.Sprintf("YouTube processing failed: %s.", reason)
		updated, updErr := m.updateYouTubeProcessingDetached(curJob.ID, db.JobStatusFailed, msg, MarshalYouTubeProcessing(*proc), false)
		if updErr != nil {
			return m.retryAfterYouTubeUpdateFailure(ctx, curJob.ID, updErr)
		}
		m.emitTransition(updated, true, true)
		m.notifyYouTubeProgress(*updated, prev, *proc)
		m.dispatchNotification(func(ctx context.Context) {
			m.notifier.NotifyJobFailed(ctx, *updated)
		})
		return true
	}

	isComplete := proc.HDReady || (proc.Playable && IsNonHDSource(proc.SourceQuality) && (proc.ProcessingStatus == "succeeded" || proc.UploadStatus == "processed"))
	if isComplete {
		msg := youtubeCompletedMessage(*proc)
		updated, updErr := m.updateYouTubeProcessingDetached(curJob.ID, db.JobStatusCompleted, msg, MarshalYouTubeProcessing(*proc), true)
		if updErr != nil {
			return m.retryAfterYouTubeUpdateFailure(ctx, curJob.ID, updErr)
		}
		m.emitTransition(updated, true, true)
		m.notifyYouTubeProgress(*updated, prev, *proc)
		return true
	}

	if !m.now().Before(deadline) {
		return m.completeMonitorOnTimeout(ctx, curJob, prev, proc)
	}

	msg := "YouTube is processing video…"
	if proc.Playable {
		msg = "Playable on YouTube (SD) — waiting for HD processing…"
	}
	updated, updErr := m.updateYouTubeProcessingDetached(curJob.ID, db.JobStatusYouTubeProcessing, msg, MarshalYouTubeProcessing(*proc), false)
	if updErr != nil {
		return m.retryAfterYouTubeUpdateFailure(ctx, curJob.ID, updErr)
	}
	m.emitProgress(updated)
	m.notifyYouTubeProgress(*updated, prev, *proc)
	return false
}

func (m *Manager) retryAfterYouTubeUpdateFailure(ctx context.Context, jobID string, err error) bool {
	if ctx.Err() != nil || monitorJobGoneOrChanged(err) {
		return true
	}
	m.logger.Warn("save youtube processing state failed", "job_id", jobID, "err", err)
	return false
}

func monitorJobGoneOrChanged(err error) bool {
	return errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrInvalidJobState)
}

func (m *Manager) updateYouTubeProcessingDetached(jobID, status, msg, ytProcJSON string, markCompleted bool) (*db.Job, error) {
	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return m.store.UpdateJobYouTubeProcessing(saveCtx, jobID, status, msg, ytProcJSON, markCompleted)
}

func (m *Manager) completeMonitorOnTimeout(ctx context.Context, curJob *db.Job, prev, latest *YouTubeProcessing) bool {
	now := m.now()
	var proc YouTubeProcessing
	if latest != nil {
		proc = *latest
	}
	proc.TimedOut = true
	proc.CheckedAt = &now

	msg := "Uploaded to YouTube (SD/HD status check timed out after 6h)."
	if proc.Playable {
		msg = "Playable on YouTube in SD (HD processing check timed out after 6h)."
	}
	updated, updErr := m.updateYouTubeProcessingDetached(curJob.ID, db.JobStatusCompleted, msg, MarshalYouTubeProcessing(proc), true)
	if updErr != nil {
		return m.retryAfterYouTubeUpdateFailure(ctx, curJob.ID, updErr)
	}
	m.emitTransition(updated, true, true)
	m.notifyYouTubeProgress(*updated, prev, proc)
	return true
}

func isYouTubeProcessingFailed(proc YouTubeProcessing) bool {
	if strings.TrimSpace(proc.FailureReason) != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(proc.UploadStatus)) {
	case "failed", "rejected", "deleted":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(proc.ProcessingStatus)) {
	case "failed", "terminated":
		return true
	}
	return false
}

func youtubeCompletedMessage(proc YouTubeProcessing) string {
	if proc.HDReady {
		if proc.SourceQuality != "" {
			return fmt.Sprintf("Available on YouTube in HD (%s).", proc.SourceQuality)
		}
		return "Available on YouTube in HD."
	}
	if proc.SourceQuality != "" {
		return fmt.Sprintf("Available on YouTube (%s).", proc.SourceQuality)
	}
	return "Available on YouTube (SD)."
}
