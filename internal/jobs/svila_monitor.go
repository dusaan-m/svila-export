package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/svila"
)

const (
	defaultSvilaPollInterval = 30 * time.Second
	defaultSvilaWaitTimeout  = 60 * time.Minute
)

func (m *Manager) launchSvilaMonitor(job db.Job) {
	if m.resolver == nil || strings.TrimSpace(job.SourceURL) == "" {
		return
	}

	m.mu.Lock()
	started := m.started
	runCtx := m.runCtx
	if !started || runCtx == nil || runCtx.Err() != nil {
		// Queue for launch once Start() runs (e.g. if Submit is called before Start in tests).
		if !started {
			m.pendingSvilaWaits = append(m.pendingSvilaWaits, job)
		}
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	m.svilaMonitorMu.Lock()
	if m.svilaMonitors == nil {
		m.svilaMonitors = make(map[string]context.CancelFunc)
	}
	if _, exists := m.svilaMonitors[job.ID]; exists {
		m.svilaMonitorMu.Unlock()
		return
	}
	monCtx, cancel := context.WithCancel(runCtx)
	m.svilaMonitors[job.ID] = cancel
	m.svilaMonitorWG.Add(1)
	m.svilaMonitorMu.Unlock()

	go func() {
		defer m.svilaMonitorWG.Done()
		defer func() {
			cancel()
			m.svilaMonitorMu.Lock()
			delete(m.svilaMonitors, job.ID)
			m.svilaMonitorMu.Unlock()
		}()
		m.monitorSvilaJob(monCtx, job)
	}()
}

func (m *Manager) cancelSvilaMonitor(jobID string) {
	m.svilaMonitorMu.Lock()
	cancel := m.svilaMonitors[jobID]
	m.svilaMonitorMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) monitorSvilaJob(ctx context.Context, initialJob db.Job) {
	baseTime := initialJob.CreatedAt
	if baseTime.IsZero() {
		baseTime = m.now()
	}
	deadline := baseTime.Add(m.svilaWaitTimeout)

	if m.pollSvilaOnce(ctx, initialJob.ID, deadline) {
		return
	}

	ticker := time.NewTicker(m.svilaPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if m.pollSvilaOnce(ctx, initialJob.ID, deadline) {
				return
			}
		}
	}
}

func (m *Manager) pollSvilaOnce(ctx context.Context, jobID string, deadline time.Time) bool {
	curJob, err := m.store.GetJob(ctx, jobID)
	if err != nil || curJob.Status != db.JobStatusWaitingSvila {
		return true
	}

	settings, err := m.store.GetUserSettings(ctx, curJob.UserID)
	if err != nil {
		if ctx.Err() != nil {
			return true
		}
		m.logger.Warn("load user settings during svila wait failed", "job_id", jobID, "err", err)
		return false
	}

	creds, err := m.decryptSvilaCredentials(settings)
	if err != nil {
		m.failWaitingSvila(jobID, err.Error())
		return true
	}

	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	resolved, err := m.resolver.ResolveVideo(pollCtx, creds, curJob.SourceURL, svila.ResolveOptions{
		TitleTemplate: settings.DefaultTitleTemplate,
		Location:      m.location,
	})
	cancel()

	if err == nil {
		metaBytes, mErr := json.Marshal(resolved.Metadata)
		if mErr != nil {
			metaBytes = []byte("{}")
		}
		updated, tErr := m.store.TransitionWaitingSvilaToQueued(
			ctx,
			curJob.ID,
			resolved.PlaylistURL,
			resolved.MatchDate,
			string(metaBytes),
			durationPtrIfPos(resolved.Metadata.DurationSeconds),
			func(currentTitle string) string {
				tpl := strings.TrimSpace(currentTitle)
				if tpl == "" {
					tpl = settings.DefaultTitleTemplate
				}
				return svila.RenderTitleFromMetadata(tpl, resolved.MatchDate, resolved.Metadata, m.location)
			},
			"Svila recording ready — queued for download…",
		)
		if tErr != nil {
			if !errors.Is(tErr, db.ErrInvalidJobState) && !errors.Is(tErr, db.ErrNotFound) && ctx.Err() == nil {
				m.logger.Warn("transition waiting_svila job to queued failed", "job_id", jobID, "err", tErr)
			}
			return true
		}
		m.emitTransition(updated, true, false)
		m.notifyQueue()
		return true
	}

	if ctx.Err() != nil {
		return true
	}

	if errors.Is(err, svila.ErrPlaylistNotReady) || errors.Is(err, svila.ErrRecordingActive) {
		if m.now().After(deadline) {
			timeoutMin := max(1, int(m.svilaWaitTimeout.Round(time.Minute).Minutes()))
			m.failWaitingSvila(jobID, fmt.Sprintf("Svila did not finish processing this recording within %d minutes — tap Retry to check again.", timeoutMin))
			return true
		}

		checkedAt := m.now().In(m.location).Format("15:04")
		msg := fmt.Sprintf("Waiting for Svila to finish processing… (checked %s)", checkedAt)
		if errors.Is(err, svila.ErrRecordingActive) {
			msg = fmt.Sprintf("Match is still recording on Svila — will start automatically when ready (checked %s)", checkedAt)
		}
		if updated, uErr := m.store.UpdateWaitingSvilaMessage(ctx, jobID, msg); uErr == nil {
			m.emitProgress(updated)
		} else if errors.Is(uErr, db.ErrInvalidJobState) || errors.Is(uErr, db.ErrNotFound) {
			return true
		}
		return false
	}

	if errors.Is(err, svila.ErrColdArchived) ||
		errors.Is(err, svila.ErrVideoNotFound) ||
		errors.Is(err, svila.ErrAccessDenied) ||
		errors.Is(err, svila.ErrAuthFailed) ||
		errors.Is(err, svila.ErrMissingCredentials) {
		m.failWaitingSvila(jobID, err.Error())
		return true
	}

	// Transient error (network hiccup, temporary 5xx): keep retrying until deadline.
	m.logger.Warn("svila readiness poll failed transiently", "job_id", jobID, "err", err)
	if m.now().After(deadline) {
		m.failWaitingSvila(jobID, fmt.Sprintf("Could not check Svila recording status before timeout: %v", err))
		return true
	}
	return false
}

func (m *Manager) failWaitingSvila(jobID, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	updated, err := m.store.FailWaitingSvilaJob(ctx, jobID, reason)
	if err != nil {
		if !errors.Is(err, db.ErrInvalidJobState) && !errors.Is(err, db.ErrNotFound) {
			m.logger.Error("fail waiting_svila job failed", "job_id", jobID, "err", err)
		}
		return
	}
	m.emitTransition(updated, true, true)
	if m.notifier != nil {
		jobCopy := *updated
		m.dispatchNotification(func(nctx context.Context) {
			m.notifier.NotifyJobFailed(nctx, jobCopy)
		})
	}
}
