package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/svila"
)

const diskCheckInterval = 2 * time.Second

type progressThrottler struct {
	mu      sync.Mutex
	lastSSE time.Time
	lastDB  time.Time
}

func (t *progressThrottler) allow(force bool) (shouldSSE, shouldDB bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	shouldSSE = force || t.lastSSE.IsZero() || now.Sub(t.lastSSE) >= sseThrottleInterval
	shouldDB = force || t.lastDB.IsZero() || now.Sub(t.lastDB) >= dbThrottleInterval
	if shouldSSE {
		t.lastSSE = now
	}
	if shouldDB {
		t.lastDB = now
	}
	return shouldSSE, shouldDB
}

func (m *Manager) workerLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		claimed, err := m.store.ClaimNextQueuedJob(ctx, m.determineStartStatus)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(err, db.ErrNotFound) {
				m.logger.Error("claim next queued job failed", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-m.queueSignal:
				continue
			case <-time.After(5 * time.Second):
				continue
			}
		}

		// Notify UI that the claimed job entered a running state and remaining queue positions shifted.
		m.emitTransition(claimed, true, false)

		m.processJob(ctx, claimed)
	}
}

func (m *Manager) determineStartStatus(j db.Job) (string, string) {
	if jobDir, err := SafeJobDir(m.jobsDir, j.ID); err == nil {
		if j.MP4State == db.ArtifactStateAvailable {
			if _, _, ok := VerifyMP4(jobDir); ok {
				if j.UploadEnabled {
					return db.JobStatusUploading, "Preparing YouTube upload…"
				}
				return db.JobStatusAssembling, "Finalizing local MP4…"
			}
		}
		if j.SegmentsState == db.ArtifactStateAvailable && AllLocalSegmentsPresent(jobDir) {
			return db.JobStatusAssembling, "Starting FFmpeg stream-copy remux…"
		}
	}
	if strings.TrimSpace(j.PlaylistURL) != "" {
		return db.JobStatusDownloading, "Starting HLS download…"
	}
	return db.JobStatusResolving, "Resolving Svila video link…"
}

func (m *Manager) isActiveCancelled(jobID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activeJobID == jobID && m.activeCancelled
}

func (m *Manager) processJob(workerCtx context.Context, job *db.Job) {
	jobCtx, jobCancel := context.WithCancel(workerCtx)
	done := make(chan struct{})

	m.mu.Lock()
	m.activeJobID = job.ID
	m.activeCancel = jobCancel
	m.activeCancelled = false
	m.activeDone = done
	m.mu.Unlock()

	defer func() {
		jobCancel()
		m.mu.Lock()
		if m.activeJobID == job.ID {
			m.activeJobID = ""
			m.activeCancel = nil
			m.activeCancelled = false
			m.activeDone = nil
		}
		m.mu.Unlock()
		close(done)
	}()

	jobDir, err := SafeJobDir(m.jobsDir, job.ID)
	if err != nil {
		m.failJob(job, err.Error(), ParseProgressJSON(job.ProgressJSON))
		return
	}
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		m.failJob(job, fmt.Sprintf("create job directory: %v", err), ParseProgressJSON(job.ProgressJSON))
		return
	}

	settings, err := m.store.GetUserSettings(jobCtx, job.UserID)
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return
		}
		m.failJob(job, fmt.Sprintf("load user settings: %v", err), ParseProgressJSON(job.ProgressJSON))
		return
	}

	progress := ParseProgressJSON(job.ProgressJSON)

	// 1. Skip download + assembly if a verified MP4 is already on disk.
	if job.MP4State == db.ArtifactStateAvailable {
		if mp4Path, _, ok := VerifyMP4(jobDir); ok {
			m.cleanupJobSegments(jobCtx, job, jobDir)
			m.finishOrUpload(jobCtx, job, settings, mp4Path, progress)
			return
		}
	}

	// 2. Skip network download if skipped_segments or all local segments are already verified on disk.
	skipDownload := job.SegmentsState == db.ArtifactStateAvailable &&
		((job.SkippedSegments != "" && AllLocalSegmentsPresent(jobDir)) ||
			(job.MissingSegments == "" && AllLocalSegmentsPresent(jobDir)))

	if !skipDownload {
		// 3. Resolve Svila link & metadata if playlist URL is not yet known.
		if strings.TrimSpace(job.PlaylistURL) == "" {
			resolvedJob, ok := m.runResolveStage(jobCtx, job, settings, &progress)
			if !ok {
				return
			}
			job = resolvedJob
		}

		// 4. Disk guard #1 + HLS download.
		dlJob, ok := m.runDownloadStage(jobCtx, job, settings, jobDir, &progress)
		if !ok {
			return
		}
		job = dlJob
	}

	// 5. Disk guard #2 + FFmpeg stream-copy remux.
	asmJob, mp4Path, ok := m.runAssemblyStage(jobCtx, job, settings, jobDir, &progress)
	if !ok {
		return
	}
	job = asmJob

	// 6. Post-assembly completion or YouTube upload.
	m.finishOrUpload(jobCtx, job, settings, mp4Path, progress)
}

func (m *Manager) enterStage(jobCtx context.Context, job *db.Job, status, detail string, progress *JobProgress) (*db.Job, bool) {
	progress.Stage = status
	progress.Detail = detail
	updated, err := m.store.UpdateJobStage(jobCtx, job.ID, status, detail, MarshalProgressJSON(*progress), false)
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, false
		}
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}
	m.emitCardUpdate(updated)
	return updated, true
}

func (m *Manager) runResolveStage(
	jobCtx context.Context,
	job *db.Job,
	settings *db.UserSettings,
	progress *JobProgress,
) (*db.Job, bool) {
	if job.Status != db.JobStatusResolving {
		var ok bool
		job, ok = m.enterStage(jobCtx, job, db.JobStatusResolving, "Resolving Svila video link…", progress)
		if !ok {
			return nil, false
		}
	}

	creds, err := m.decryptSvilaCredentials(settings)
	if err != nil {
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}

	resolved, err := m.resolver.ResolveVideo(jobCtx, creds, job.SourceURL, svila.ResolveOptions{
		TitleTemplate: settings.DefaultTitleTemplate,
		Location:      m.location,
		OnProgress: func(msg string) {
			if jobCtx.Err() != nil {
				return
			}
			progress.Stage = db.JobStatusResolving
			progress.Detail = msg
			progJSON := MarshalProgressJSON(*progress)
			_ = m.store.UpdateJobProgress(jobCtx, job.ID, msg, progJSON, nil, nil)
			snap := *job
			snap.Message = msg
			snap.ProgressJSON = progJSON
			m.emitProgress(&snap)
		},
	})
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, false
		}
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}

	metaBytes, err := json.Marshal(resolved.Metadata)
	if err != nil {
		metaBytes = []byte("{}")
	}

	updated, err := m.store.UpdateJobResolved(
		jobCtx,
		job.ID,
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
	)
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, false
		}
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}

	m.emitCardUpdate(updated)
	return updated, true
}

func (m *Manager) runDownloadStage(
	jobCtx context.Context,
	job *db.Job,
	settings *db.UserSettings,
	jobDir string,
	progress *JobProgress,
) (*db.Job, bool) {
	var ok bool
	job, ok = m.enterStage(jobCtx, job, db.JobStatusDownloading, "Checking disk space and preparing HLS download…", progress)
	if !ok {
		return nil, false
	}

	if err := CheckMinFreeDisk(m.freeSpace, m.dataDir, settings.MinFreeDiskGB); err != nil {
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}

	downloadCtx, stopDiskMonitor, diskMonitorDone := monitorFreeDisk(jobCtx, m.freeSpace, m.dataDir, settings.MinFreeDiskGB, diskCheckInterval)
	defer func() {
		stopDiskMonitor(nil)
		<-diskMonitorDone
	}()
	var throttler progressThrottler
	res, err := m.downloader.Download(downloadCtx, hls.DownloadOptions{
		JobDir:      jobDir,
		PlaylistURL: job.PlaylistURL,
		Concurrency: settings.DownloadConcurrency,
		MaxMbps:     settings.DownloadMaxMbps,
		OnProgress: func(dp hls.DownloadProgress) {
			if jobCtx.Err() != nil {
				return
			}
			force := dp.Status == "preparing" || dp.Status == "complete" || dp.Percent >= 100
			shouldSSE, shouldDB := throttler.allow(force)
			if !shouldSSE && !shouldDB {
				return
			}

			progress.Stage = db.JobStatusDownloading
			progress.Detail = dp.Detail
			dm := dp
			progress.Download = &dm
			progJSON := MarshalProgressJSON(*progress)

			if shouldDB {
				_ = m.store.UpdateJobProgress(jobCtx, job.ID, dp.Detail, progJSON,
					durationPtrIfPos(dp.DurationSeconds), intPtrIfPos(dp.SegmentCount))
			}
			if shouldSSE {
				snap := *job
				snap.Status = db.JobStatusDownloading
				snap.Message = dp.Detail
				snap.ProgressJSON = progJSON
				if dp.DurationSeconds > 0 {
					v := dp.DurationSeconds
					snap.DurationSeconds = &v
				}
				if dp.SegmentCount > 0 {
					v := dp.SegmentCount
					snap.SegmentCount = &v
				}
				m.emitProgress(&snap)
			}
		},
	})
	if guardErr := diskMonitorError(downloadCtx); guardErr != nil {
		m.failJob(job, guardErr.Error(), *progress)
		return nil, false
	}
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, false
		}
		var missingErr *hls.MissingSegmentsError
		if errors.As(err, &missingErr) {
			missingBytes, marshalErr := json.Marshal(missingErr.Segments)
			if marshalErr != nil {
				missingBytes = []byte("[]")
			}
			segState := db.ArtifactStatePending
			if hasAnyDownloadedSegments(filepath.Join(jobDir, "segments")) {
				segState = db.ArtifactStateAvailable
			}
			msg := fmt.Sprintf("%d segment(s) could not be downloaded (%s). Tap Retry or Skip missing parts.",
				len(missingErr.Segments), missingErr.Error())
			progress.Stage = db.JobStatusFailed
			progress.Detail = msg
			failed, dbErr := m.store.UpdateJobMissingSegments(jobCtx, job.ID, string(missingBytes), segState, msg, MarshalProgressJSON(*progress))
			if dbErr == nil {
				m.emitTransition(failed, true, true)
				m.dispatchNotification(func(ctx context.Context) {
					m.notifier.NotifyJobFailed(ctx, *failed)
				})
				return nil, false
			}
		}
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}

	progress.Stage = db.JobStatusDownloading
	progress.Detail = fmt.Sprintf("Downloaded %d HLS segments.", res.SegmentCount)
	completedDL, err := m.store.UpdateJobDownloadComplete(jobCtx, job.ID, res.DurationSeconds, res.SegmentCount, MarshalProgressJSON(*progress))
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, false
		}
		m.failJob(job, err.Error(), *progress)
		return nil, false
	}
	return completedDL, true
}

func (m *Manager) runAssemblyStage(
	jobCtx context.Context,
	job *db.Job,
	settings *db.UserSettings,
	jobDir string,
	progress *JobProgress,
) (*db.Job, string, bool) {
	var ok bool
	job, ok = m.enterStage(jobCtx, job, db.JobStatusAssembling, "Checking disk space and remuxing MP4 with FFmpeg…", progress)
	if !ok {
		return nil, "", false
	}

	assemblyBytes, err := estimateAssemblyBytes(jobDir)
	if err != nil {
		m.failJob(job, err.Error(), *progress)
		return nil, "", false
	}
	// Leave segments intact when there is not enough room for the remux output and reserve.
	if err := CheckRequiredFreeDisk(m.freeSpace, m.dataDir, settings.MinFreeDiskGB, assemblyBytes); err != nil {
		m.failJob(job, err.Error(), *progress)
		return nil, "", false
	}

	localPlaylist := filepath.Join(jobDir, "local.m3u8")
	outputPath := filepath.Join(jobDir, "match.mp4")

	var durationSec float64
	if job.DurationSeconds != nil && *job.DurationSeconds > 0 {
		durationSec = *job.DurationSeconds
	} else if raw, readErr := os.ReadFile(localPlaylist); readErr == nil {
		durationSec = hls.PlaylistDurationSeconds(string(raw))
	}

	assemblyCtx, stopDiskMonitor, diskMonitorDone := monitorFreeDisk(jobCtx, m.freeSpace, m.dataDir, settings.MinFreeDiskGB, diskCheckInterval)
	defer func() {
		stopDiskMonitor(nil)
		<-diskMonitorDone
	}()
	var throttler progressThrottler
	res, err := m.remuxer.Remux(assemblyCtx, ffmpeg.RemuxOptions{
		PlaylistPath:    localPlaylist,
		OutputPath:      outputPath,
		DurationSeconds: durationSec,
		OnProgress: func(fp ffmpeg.Progress) {
			if jobCtx.Err() != nil {
				return
			}
			force := fp.Status == "starting" || fp.Status == "finalizing" || fp.Status == "complete" || fp.Percent >= 100
			shouldSSE, shouldDB := throttler.allow(force)
			if !shouldSSE && !shouldDB {
				return
			}

			progress.Stage = db.JobStatusAssembling
			progress.Detail = fp.Detail
			am := fp
			progress.Assembly = &am
			progJSON := MarshalProgressJSON(*progress)

			if shouldDB {
				_ = m.store.UpdateJobProgress(jobCtx, job.ID, fp.Detail, progJSON, nil, nil)
			}
			if shouldSSE {
				snap := *job
				snap.Status = db.JobStatusAssembling
				snap.Message = fp.Detail
				snap.ProgressJSON = progJSON
				m.emitProgress(&snap)
			}
		},
	})
	if guardErr := diskMonitorError(assemblyCtx); guardErr != nil {
		m.failJob(job, guardErr.Error(), *progress)
		return nil, "", false
	}
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, "", false
		}
		m.failJob(job, err.Error(), *progress)
		return nil, "", false
	}

	progress.Stage = db.JobStatusAssembling
	progress.Detail = "Final MP4 verified on disk."
	completedAsm, err := m.store.UpdateJobAssemblyComplete(jobCtx, job.ID, res.OutputBytes, MarshalProgressJSON(*progress))
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return nil, "", false
		}
		m.failJob(job, err.Error(), *progress)
		return nil, "", false
	}
	m.cleanupJobSegments(jobCtx, job, jobDir)
	return completedAsm, res.OutputPath, true
}

func monitorFreeDisk(
	parent context.Context,
	freeFn func(string) (uint64, error),
	dataDir string,
	minGB int,
	interval time.Duration,
) (context.Context, context.CancelCauseFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if minGB <= 0 {
			<-ctx.Done()
			return
		}
		if interval <= 0 {
			interval = diskCheckInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := CheckMinFreeDisk(freeFn, dataDir, minGB); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, cancel, done
}

func diskMonitorError(ctx context.Context) error {
	err := context.Cause(ctx)
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

func (m *Manager) cleanupJobSegments(ctx context.Context, job *db.Job, jobDir string) {
	segmentsDir := filepath.Join(jobDir, "segments")
	if err := hls.CleanupSegments(segmentsDir); err != nil {
		m.logger.Warn("cleanup HLS segments failed", "job_id", job.ID, "err", err)
		return
	}
	if err := m.store.MarkJobSegmentsDeleted(ctx, job.ID); err != nil {
		m.logger.Warn("mark HLS segments deleted failed", "job_id", job.ID, "err", err)
	}
}

func (m *Manager) finishOrUpload(
	jobCtx context.Context,
	job *db.Job,
	settings *db.UserSettings,
	mp4Path string,
	progress JobProgress,
) {
	// Re-read job and settings so any inline edits made during download/assembly take effect immediately.
	if latestJob, err := m.store.GetJob(jobCtx, job.ID); err == nil {
		job = latestJob
	}
	if latestSettings, err := m.store.GetUserSettings(jobCtx, job.UserID); err == nil {
		settings = latestSettings
	}
	if m.handleCtxError(jobCtx, job) {
		return
	}

	if strings.TrimSpace(job.YouTubeVideoID) != "" {
		m.finishAcceptedUpload(jobCtx, job, settings, job.YouTubeVideoID, job.YouTubeURL, progress, true)
		return
	}

	if !job.UploadEnabled {
		progress.Stage = db.JobStatusCompleted
		progress.Detail = "MP4 ready for preview and download."
		completed, err := m.store.UpdateJobStage(jobCtx, job.ID, db.JobStatusCompleted, progress.Detail, MarshalProgressJSON(progress), true)
		if err != nil {
			if m.handleCtxError(jobCtx, job) {
				return
			}
			m.failJob(job, err.Error(), progress)
			return
		}
		m.emitTransition(completed, true, true)
		m.dispatchNotification(func(ctx context.Context) {
			m.notifier.NotifyDownloadReady(ctx, *completed)
		})
		return
	}

	if m.uploader == nil || len(settings.YouTubeTokensEnc) == 0 {
		progress.Stage = db.JobStatusReady
		progress.Detail = "MP4 ready — connect YouTube in Settings to upload."
		readyJob, err := m.store.UpdateJobStage(jobCtx, job.ID, db.JobStatusReady, progress.Detail, MarshalProgressJSON(progress), false)
		if err != nil {
			if m.handleCtxError(jobCtx, job) {
				return
			}
			m.failJob(job, err.Error(), progress)
			return
		}
		m.emitTransition(readyJob, true, true)
		return
	}

	uploadingJob, ok := m.enterStage(jobCtx, job, db.JobStatusUploading, "Uploading MP4 to YouTube…", &progress)
	if !ok {
		return
	}
	job = uploadingJob

	var throttler progressThrottler
	res, err := m.uploader.Upload(jobCtx, *job, *settings, mp4Path, func(um UploadMetrics) {
		if jobCtx.Err() != nil {
			return
		}
		shouldSSE, shouldDB := throttler.allow(um.Percent >= 100)
		if !shouldSSE && !shouldDB {
			return
		}
		progress.Stage = db.JobStatusUploading
		progress.Detail = um.Detail
		progress.Upload = &um
		progJSON := MarshalProgressJSON(progress)
		if shouldDB {
			_ = m.store.UpdateJobProgress(jobCtx, job.ID, um.Detail, progJSON, nil, nil)
		}
		if shouldSSE {
			snap := *job
			snap.Status = db.JobStatusUploading
			snap.Message = um.Detail
			snap.ProgressJSON = progJSON
			m.emitProgress(&snap)
		}
	})
	if err != nil {
		if m.handleCtxError(jobCtx, job) {
			return
		}
		if errors.Is(err, ErrYouTubeAuthExpired) {
			progress.Stage = db.JobStatusReady
			progress.Detail = "YouTube authorization expired — reconnect YouTube in Settings, then tap Retry upload."
			readyJob, readyErr := m.store.UpdateJobStage(jobCtx, job.ID, db.JobStatusReady, progress.Detail, MarshalProgressJSON(progress), false)
			if readyErr != nil {
				if m.handleCtxError(jobCtx, job) {
					return
				}
				m.failJob(job, readyErr.Error(), progress)
				return
			}
			m.emitTransition(readyJob, true, true)
			return
		}
		m.failJob(job, err.Error(), progress)
		return
	}

	if res == nil || strings.TrimSpace(res.VideoID) == "" {
		m.failJob(job, "YouTube upload succeeded without returning a video ID.", progress)
		return
	}

	m.finishAcceptedUpload(jobCtx, job, settings, res.VideoID, res.VideoURL, progress, false)
}

func (m *Manager) finishAcceptedUpload(
	jobCtx context.Context,
	job *db.Job,
	settings *db.UserSettings,
	videoID, videoURL string,
	progress JobProgress,
	preservePlaylistResult bool,
) {
	now := m.now()
	ytProc := YouTubeProcessing{ProcessingStatus: "processing", CheckedAt: &now}
	if existing := ParseYouTubeProcessing(job.YTProcessingJSON); existing != nil {
		ytProc = *existing
		ytProc.CheckedAt = &now
	}
	playlistAdded, playlistError := false, ""
	if preservePlaylistResult {
		playlistAdded, playlistError = job.PlaylistAdded, job.PlaylistError
	}
	msg := "Uploaded to YouTube; checking video processing…"
	progress.Stage = db.JobStatusYouTubeProcessing
	progress.Detail = msg
	if progress.Upload != nil {
		progress.Upload.Percent = 100
		progress.Upload.Status = "complete"
		progress.Upload.Detail = "Uploaded to YouTube."
	}

	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	// A cancelled request must not discard an accepted upload. Retry only the
	// local write, never the remote insert, within the shutdown budget.
	var ytJob *db.Job
	var err error
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		ytJob, err = m.store.UpdateJobUploadComplete(
			persistCtx,
			job.ID,
			videoID,
			videoURL,
			playlistAdded,
			playlistError,
			msg,
			MarshalProgressJSON(progress),
			MarshalYouTubeProcessing(ytProc),
		)
		if err == nil || errors.Is(err, db.ErrNotFound) || persistCtx.Err() != nil {
			break
		}
		select {
		case <-persistCtx.Done():
		case <-time.After(delay):
			continue
		}
		break
	}
	cancel()
	if err != nil {
		m.logger.Error("persist accepted YouTube upload failed", "job_id", job.ID, "video_id", videoID, "err", err)
		return
	}

	if !ytJob.PlaylistAdded && ytJob.PlaylistError == "" && strings.TrimSpace(ytJob.TargetPlaylistID) != "" {
		if updated, addErr := m.addVideoToPlaylistAndPersist(jobCtx, ytJob); updated != nil {
			ytJob = updated
		} else if addErr != nil {
			m.logger.Error("persist YouTube playlist result failed", "job_id", job.ID, "err", addErr)
		}
	}

	if latestSettings, sErr := m.store.GetUserSettings(jobCtx, ytJob.UserID); sErr == nil {
		settings = latestSettings
	}
	if settings.MP4RetentionMode == "after_upload" && ytJob.UploadEnabled && ytJob.YouTubeVideoID != "" {
		if swept, _, sweepErr := m.sweepJobMP4(jobCtx, *ytJob); sweepErr == nil && swept != nil {
			ytJob = swept
		} else if sweepErr != nil {
			m.logger.Warn("immediate after_upload MP4 sweep failed", "job_id", ytJob.ID, "err", sweepErr)
		}
	}

	m.emitTransition(ytJob, true, false)
	m.launchYouTubeMonitor(*ytJob)
}

func (m *Manager) addVideoToPlaylistAndPersist(ctx context.Context, job *db.Job) (*db.Job, error) {
	var addErr error
	if m.playlistAdder == nil {
		addErr = errors.New("YouTube playlist service is unavailable")
	} else {
		addErr = m.playlistAdder.AddVideoToPlaylist(ctx, job.UserID, job.TargetPlaylistID, job.YouTubeVideoID)
	}

	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updated, err := m.store.UpdateJobPlaylistResult(persistCtx, job.UserID, job.ID, addErr == nil, errorMessage(addErr))
	if err != nil {
		return nil, err
	}
	m.emitCardUpdate(updated)
	return updated, addErr
}

func errorMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (m *Manager) handleCtxError(jobCtx context.Context, job *db.Job) bool {
	if jobCtx.Err() == nil {
		return false
	}
	if m.isActiveCancelled(job.ID) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cancelled, err := m.store.MarkJobCancelled(ctx, job.ID, "Cancelled by user.")
		if err != nil {
			m.logger.Error("mark job cancelled failed", "job_id", job.ID, "err", err)
			return true
		}
		m.emitTransition(cancelled, true, true)
		return true
	}
	// Graceful server shutdown: preserve in-progress SQLite state for startup recovery.
	m.logger.Info("pausing active transfer for graceful shutdown", "job_id", job.ID, "status", job.Status)
	return true
}

func (m *Manager) failJob(job *db.Job, message string, progress JobProgress) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	progress.Stage = db.JobStatusFailed
	progress.Detail = message
	failed, err := m.store.UpdateJobStage(ctx, job.ID, db.JobStatusFailed, message, MarshalProgressJSON(progress), false)
	if err != nil {
		m.logger.Error("mark job failed error", "job_id", job.ID, "err", err)
		return
	}
	m.emitTransition(failed, true, true)
	m.dispatchNotification(func(ctx context.Context) {
		m.notifier.NotifyJobFailed(ctx, *failed)
	})
}

func (m *Manager) decryptSvilaCredentials(settings *db.UserSettings) (svila.Credentials, error) {
	email := strings.TrimSpace(settings.SvilaEmail)
	if email == "" || len(settings.SvilaPasswordEnc) == 0 {
		return svila.Credentials{}, ErrMissingSvilaCreds
	}
	if m.sealer == nil {
		return svila.Credentials{}, errors.New("encryption sealer unavailable")
	}
	pass, err := m.sealer.DecryptString(settings.SvilaPasswordEnc)
	if err != nil || pass == "" {
		return svila.Credentials{}, errors.New("could not decrypt saved Svila password; re-save it in Settings")
	}
	return svila.Credentials{Email: email, Password: pass}, nil
}
