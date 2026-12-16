package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/svila"
)

const (
	maxTitleLen       = 200
	maxDescriptionLen = 5000

	sseThrottleInterval = 250 * time.Millisecond
	dbThrottleInterval  = 1 * time.Second

	defaultYouTubePollInterval   = 15 * time.Second
	defaultYouTubeMonitorTimeout = 6 * time.Hour
	defaultSweepInterval         = 1 * time.Hour
)

var urlExtractPattern = regexp.MustCompile(`https?://[^\s<>"']+`)

type ManagerConfig struct {
	Store                 *db.Store
	Sealer                *crypto.Sealer
	DataDir               string
	JobsDir               string
	Resolver              VideoResolver
	Downloader            HLSDownloader
	Remuxer               MediaRemuxer
	MP4Verifier           func(context.Context, string, float64) error
	Uploader              YouTubeUploader
	PlaylistAdder         YouTubePlaylistAdder
	StatusChecker         YouTubeStatusChecker
	Notifier              JobNotifier
	YouTubePollInterval   time.Duration
	YouTubeMonitorTimeout time.Duration
	SvilaPollInterval     time.Duration
	SvilaWaitTimeout      time.Duration
	SweepInterval         time.Duration
	OnResumeYouTubeWatch  func(job db.Job)
	OnResumeSvilaWait     func(job db.Job)
	OnYouTubeProgress     func(job db.Job, prev *YouTubeProcessing, cur YouTubeProcessing)
	FreeSpace             func(path string) (uint64, error)
	Logger                *slog.Logger
	Now                   func() time.Time
	Location              *time.Location
}

type Manager struct {
	store                 *db.Store
	sealer                *crypto.Sealer
	dataDir               string
	jobsDir               string
	resolver              VideoResolver
	downloader            HLSDownloader
	remuxer               MediaRemuxer
	mp4Verifier           func(context.Context, string, float64) error
	uploader              YouTubeUploader
	playlistAdder         YouTubePlaylistAdder
	statusChecker         YouTubeStatusChecker
	notifier              JobNotifier
	youtubePollInterval   time.Duration
	youtubeMonitorTimeout time.Duration
	svilaPollInterval     time.Duration
	svilaWaitTimeout      time.Duration
	sweepInterval         time.Duration
	onResumeYouTubeWatch  func(job db.Job)
	onResumeSvilaWait     func(job db.Job)
	onYouTubeProgress     func(job db.Job, prev *YouTubeProcessing, cur YouTubeProcessing)
	freeSpace             func(path string) (uint64, error)
	logger                *slog.Logger
	now                   func() time.Time
	location              *time.Location

	queueSignal chan struct{}

	eventMu sync.RWMutex
	onEvent func(Event)

	mu                sync.Mutex
	started           bool
	runCtx            context.Context
	runCancel         context.CancelFunc
	workerDone        chan struct{}
	sweeperDone       chan struct{}
	pendingMonitors   []db.Job
	pendingSvilaWaits []db.Job
	activeJobID       string
	activeCancel      context.CancelFunc
	activeCancelled   bool
	activeDone        chan struct{}

	monitorMu sync.Mutex
	monitors  map[string]context.CancelFunc
	monitorWG sync.WaitGroup

	svilaMonitorMu sync.Mutex
	svilaMonitors  map[string]context.CancelFunc
	svilaMonitorWG sync.WaitGroup

	notifyWG sync.WaitGroup
}

func NewManager(cfg ManagerConfig) *Manager {
	jobsDir := strings.TrimSpace(cfg.JobsDir)
	if jobsDir == "" && strings.TrimSpace(cfg.DataDir) != "" {
		jobsDir = filepath.Join(cfg.DataDir, "jobs")
	}
	resolver := cfg.Resolver
	if resolver == nil {
		resolver = svila.NewClient(svila.ClientOptions{})
	}
	downloader := cfg.Downloader
	if downloader == nil {
		downloader = hls.NewDownloader(nil)
	}
	remuxer := cfg.Remuxer
	if remuxer == nil {
		remuxer = ffmpeg.NewRunner("")
	}
	freeSpace := cfg.FreeSpace
	if freeSpace == nil {
		freeSpace = StatfsFreeBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	loc := cfg.Location
	if loc == nil {
		loc = time.Local
	}
	pollInterval := cfg.YouTubePollInterval
	if pollInterval <= 0 {
		pollInterval = defaultYouTubePollInterval
	}
	monitorTimeout := cfg.YouTubeMonitorTimeout
	if monitorTimeout <= 0 {
		monitorTimeout = defaultYouTubeMonitorTimeout
	}
	svilaPollInterval := cfg.SvilaPollInterval
	if svilaPollInterval <= 0 {
		svilaPollInterval = defaultSvilaPollInterval
	}
	svilaWaitTimeout := cfg.SvilaWaitTimeout
	if svilaWaitTimeout <= 0 {
		svilaWaitTimeout = defaultSvilaWaitTimeout
	}
	sweepInterval := cfg.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = defaultSweepInterval
	}

	return &Manager{
		store:                 cfg.Store,
		sealer:                cfg.Sealer,
		dataDir:               cfg.DataDir,
		jobsDir:               jobsDir,
		resolver:              resolver,
		downloader:            downloader,
		remuxer:               remuxer,
		mp4Verifier:           cfg.MP4Verifier,
		uploader:              cfg.Uploader,
		playlistAdder:         cfg.PlaylistAdder,
		statusChecker:         cfg.StatusChecker,
		notifier:              cfg.Notifier,
		youtubePollInterval:   pollInterval,
		youtubeMonitorTimeout: monitorTimeout,
		svilaPollInterval:     svilaPollInterval,
		svilaWaitTimeout:      svilaWaitTimeout,
		sweepInterval:         sweepInterval,
		onResumeYouTubeWatch:  cfg.OnResumeYouTubeWatch,
		onResumeSvilaWait:     cfg.OnResumeSvilaWait,
		onYouTubeProgress:     cfg.OnYouTubeProgress,
		freeSpace:             freeSpace,
		logger:                logger,
		now:                   nowFn,
		location:              loc,
		queueSignal:           make(chan struct{}, 1),
		monitors:              make(map[string]context.CancelFunc),
		svilaMonitors:         make(map[string]context.CancelFunc),
	}
}

func (m *Manager) SetEventHandler(fn func(Event)) {
	m.eventMu.Lock()
	m.onEvent = fn
	m.eventMu.Unlock()
}

func (m *Manager) emit(ev Event) {
	m.eventMu.RLock()
	fn := m.onEvent
	m.eventMu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

func (m *Manager) verifyMP4(ctx context.Context, jobDir string, expectedDurationSeconds *float64) (string, int64, bool) {
	expectedDuration := 0.0
	if expectedDurationSeconds != nil {
		expectedDuration = *expectedDurationSeconds
	}
	verifier := m.mp4Verifier
	if verifier == nil {
		verifier = ffmpeg.VerifyMP4File
	}
	return verifyMP4With(jobDir, expectedDuration, func(path string, duration float64) error {
		return verifier(ctx, path, duration)
	})
}

func (m *Manager) emitCardUpdate(job *db.Job) {
	m.emit(Event{Kind: EventCardUpdate, UserID: job.UserID, JobID: job.ID, Job: job})
}

func (m *Manager) emitProgress(job *db.Job) {
	m.emit(Event{Kind: EventProgress, UserID: job.UserID, JobID: job.ID, Job: job})
}

func (m *Manager) emitTransition(job *db.Job, activeChanged, historyChanged bool) {
	m.emit(Event{
		Kind:           EventTransition,
		UserID:         job.UserID,
		JobID:          job.ID,
		Job:            job,
		ActiveChanged:  activeChanged,
		HistoryChanged: historyChanged,
	})
}

func waitGroup(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) dispatchNotification(fn func(ctx context.Context)) {
	if m.notifier == nil {
		return
	}
	m.notifyWG.Add(1)
	go func() {
		defer m.notifyWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		fn(ctx)
	}()
}

func (m *Manager) notifyQueue() {
	select {
	case m.queueSignal <- struct{}{}:
	default:
	}
}

func (m *Manager) RecoverOnStartup(ctx context.Context) (RecoverySummary, error) {
	res, err := m.store.RecoverInProgressJobs(
		ctx,
		func(job db.Job) (int64, bool) {
			jobDir, dirErr := SafeJobDir(m.jobsDir, job.ID)
			if dirErr != nil {
				return 0, false
			}
			_, size, ok := m.verifyMP4(ctx, jobDir, job.DurationSeconds)
			return size, ok
		},
		func(jobID string) {
			jobDir, dirErr := SafeJobDir(m.jobsDir, jobID)
			if dirErr != nil {
				return
			}
			_ = os.Remove(filepath.Join(jobDir, "match.mp4"))
		},
	)
	if err != nil {
		return RecoverySummary{}, err
	}

	if m.onResumeYouTubeWatch != nil {
		for _, j := range res.ResumeYouTubeJobs {
			m.onResumeYouTubeWatch(j)
		}
	}
	if m.onResumeSvilaWait != nil {
		for _, j := range res.ResumeWaitingSvilaJobs {
			m.onResumeSvilaWait(j)
		}
	}

	if len(res.ResumeYouTubeJobs) > 0 || len(res.ResumeWaitingSvilaJobs) > 0 {
		m.mu.Lock()
		alreadyStarted := m.started
		if !alreadyStarted {
			m.pendingMonitors = append(m.pendingMonitors, res.ResumeYouTubeJobs...)
			m.pendingSvilaWaits = append(m.pendingSvilaWaits, res.ResumeWaitingSvilaJobs...)
		}
		m.mu.Unlock()
		if alreadyStarted {
			for _, j := range res.ResumeYouTubeJobs {
				m.launchYouTubeMonitor(j)
			}
			for _, j := range res.ResumeWaitingSvilaJobs {
				m.launchSvilaMonitor(j)
			}
		}
	}

	if res.RequeuedCount > 0 {
		m.notifyQueue()
	}

	return RecoverySummary{
		RequeuedCount:            res.RequeuedCount,
		ReadyCount:               res.ReadyCount,
		FailedCount:              res.FailedCount,
		ResumedYouTubeCount:      len(res.ResumeYouTubeJobs),
		ResumedWaitingSvilaCount: len(res.ResumeWaitingSvilaJobs),
	}, nil
}

func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	sweeperDone := make(chan struct{})
	m.started = true
	m.runCtx = runCtx
	m.runCancel = cancel
	m.workerDone = done
	m.sweeperDone = sweeperDone
	pending := m.pendingMonitors
	m.pendingMonitors = nil
	pendingSvila := m.pendingSvilaWaits
	m.pendingSvilaWaits = nil
	m.mu.Unlock()

	go func() {
		defer close(done)
		m.workerLoop(runCtx)
	}()

	go func() {
		defer close(sweeperDone)
		m.sweeperLoop(runCtx)
	}()

	for _, j := range pending {
		m.launchYouTubeMonitor(j)
	}
	for _, j := range pendingSvila {
		m.launchSvilaMonitor(j)
	}

	// Trigger an immediate queue pass in case queued rows already exist at startup.
	m.notifyQueue()
}

// Stop halts the worker, retention sweeper, and active YouTube monitors gracefully without
// failing or cancelling active jobs so startup recovery can resume them on the next boot.
func (m *Manager) Stop(ctx context.Context) error {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return nil
	}
	cancel := m.runCancel
	done := m.workerDone
	sweeperDone := m.sweeperDone
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	for _, ch := range []chan struct{}{done, sweeperDone} {
		if ch == nil {
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := waitGroup(ctx, &m.monitorWG); err != nil {
		return err
	}
	if err := waitGroup(ctx, &m.svilaMonitorWG); err != nil {
		return err
	}

	// All producers (worker, sweeper, monitors) have stopped, so no new notifications can start.
	if err := waitGroup(ctx, &m.notifyWG); err != nil {
		return err
	}

	m.mu.Lock()
	m.started = false
	m.runCtx = nil
	m.mu.Unlock()
	return nil
}

func (m *Manager) Submit(ctx context.Context, userID string, input CreateJobInput) (*db.Job, error) {
	candidateURL := extractCandidateURL(input.URL)
	parsedURL, err := svila.ParseVideoURL(candidateURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}

	settings, err := m.store.GetUserSettings(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("load user settings: %w", err)
	}

	title := strings.TrimSpace(input.Title)
	if len(title) > maxTitleLen {
		return nil, ErrInvalidTitle
	}

	description := input.Description
	if !input.HasDescription {
		description = settings.DefaultDescription
	}
	if len(description) > maxDescriptionLen {
		return nil, ErrInvalidDescription
	}

	privacy := strings.TrimSpace(input.PrivacyStatus)
	if !input.HasPrivacy || privacy == "" {
		privacy = settings.DefaultPrivacy
	}
	if !isValidPrivacy(privacy) {
		return nil, ErrInvalidPrivacy
	}

	playlistID := strings.TrimSpace(input.TargetPlaylistID)
	if !input.HasPlaylist {
		playlistID = settings.DefaultPlaylistID
	}

	uploadEnabled := settings.DefaultUploadEnabled
	if input.HasUploadEnabled {
		uploadEnabled = input.UploadEnabled
	}

	initialMessage := "Waiting in transfer queue…"
	if input.WaitForSvila {
		initialMessage = "Waiting for Svila to finish processing…"
	}

	created, err := m.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:           userID,
		SourceURL:        parsedURL.CanonicalURL,
		SvilaVideoID:     parsedURL.VideoID,
		Title:            title,
		Description:      description,
		PrivacyStatus:    privacy,
		TargetPlaylistID: playlistID,
		UploadEnabled:    uploadEnabled,
		WaitForSvila:     input.WaitForSvila,
		Message:          initialMessage,
	}, input.Force)
	if err != nil {
		var dup *db.DuplicateJobError
		if errors.As(err, &dup) {
			return nil, &DuplicateError{Active: dup.Active, Existing: dup.Existing}
		}
		return nil, err
	}

	m.emitTransition(created, true, false)
	if created.Status == db.JobStatusWaitingSvila {
		m.launchSvilaMonitor(*created)
	} else {
		m.notifyQueue()
	}
	return created, nil
}

func (m *Manager) EditDetails(ctx context.Context, userID, jobID string, input EditJobInput) (*db.Job, error) {
	title := strings.TrimSpace(input.Title)
	if len(title) > maxTitleLen {
		return nil, ErrInvalidTitle
	}
	description := input.Description
	if len(description) > maxDescriptionLen {
		return nil, ErrInvalidDescription
	}
	privacy := strings.TrimSpace(input.PrivacyStatus)
	if !isValidPrivacy(privacy) {
		return nil, ErrInvalidPrivacy
	}
	playlistID := strings.TrimSpace(input.TargetPlaylistID)

	current, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}
	if !current.IsEditable() {
		return nil, ErrNotEditable
	}
	// Require a non-empty title once Svila metadata has already been resolved.
	if title == "" && current.PlaylistURL != "" {
		return nil, ErrInvalidTitle
	}

	updated, err := m.store.UpdateJobMetadata(ctx, userID, jobID, title, description, privacy, playlistID)
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			return nil, ErrNotEditable
		}
		return nil, err
	}

	m.emitCardUpdate(updated)
	return updated, nil
}

func (m *Manager) Cancel(ctx context.Context, userID, jobID string) (*db.Job, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}
	if !job.IsCancellable() {
		return nil, ErrInvalidTransition
	}

	if job.Status == db.JobStatusWaitingSvila {
		m.cancelSvilaMonitor(jobID)
		cancelled, cancelErr := m.store.CancelWaitingSvilaJob(ctx, userID, jobID, "Cancelled by user.")
		if cancelErr == nil {
			m.emitTransition(cancelled, true, true)
			return cancelled, nil
		}
		if !errors.Is(cancelErr, db.ErrInvalidJobState) {
			return nil, cancelErr
		}
		// Monitor may have just transitioned it to queued/running; fall through.
	}

	if cancelled, handled, cancelErr := m.tryCancelActive(ctx, userID, jobID); handled {
		return cancelled, cancelErr
	}

	cancelled, err := m.store.CancelQueuedJob(ctx, userID, jobID, "Cancelled by user.")
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			// Handle the brief race where the worker claimed the job between GetJob and CancelQueuedJob.
			if activeCancelled, handled, cancelErr := m.tryCancelActive(ctx, userID, jobID); handled {
				return activeCancelled, cancelErr
			}
			return nil, ErrInvalidTransition
		}
		return nil, err
	}

	m.emitTransition(cancelled, true, true)
	return cancelled, nil
}

func (m *Manager) tryCancelActive(ctx context.Context, userID, jobID string) (*db.Job, bool, error) {
	m.mu.Lock()
	if m.activeJobID != jobID {
		m.mu.Unlock()
		return nil, false, nil
	}
	m.activeCancelled = true
	cancel := m.activeCancel
	done := m.activeDone
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
	}

	updated, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, true, err
	}
	return updated, true, nil
}

func (m *Manager) Retry(ctx context.Context, userID, jobID string) (*db.Job, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}

	switch job.Status {
	case db.JobStatusFailed, db.JobStatusCancelled, db.JobStatusReady:
	default:
		return nil, ErrInvalidTransition
	}

	clearMP4 := false
	if job.MP4State == db.ArtifactStateAvailable {
		jobDir, dirErr := SafeJobDir(m.jobsDir, jobID)
		if dirErr != nil {
			clearMP4 = true
		} else if _, _, ok := m.verifyMP4(ctx, jobDir, job.DurationSeconds); !ok {
			clearMP4 = true
		}
	}

	updated, err := m.store.RequeueJob(ctx, userID, jobID, db.RequeueJobOptions{
		AllowedStatuses: []string{db.JobStatusFailed, db.JobStatusCancelled, db.JobStatusReady},
		Message:         "Re-queued for transfer…",
		ClearMissing:    true,
		ClearMP4:        clearMP4,
		ClearYouTube:    job.Status == db.JobStatusFailed,
	})
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			return nil, ErrInvalidTransition
		}
		return nil, err
	}

	m.emitTransition(updated, true, true)
	m.notifyQueue()
	return updated, nil
}

func (m *Manager) SkipMissing(ctx context.Context, userID, jobID string) (*db.Job, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}
	if job.Status != db.JobStatusFailed || strings.TrimSpace(job.MissingSegments) == "" {
		return nil, ErrInvalidTransition
	}

	jobDir, err := SafeJobDir(m.jobsDir, jobID)
	if err != nil {
		return nil, err
	}

	res, err := hls.SkipMissingOnDisk(jobDir)
	if err != nil {
		if errors.Is(err, hls.ErrNothingToSkip) {
			return nil, ErrNothingToSkip
		}
		if errors.Is(err, hls.ErrNoAvailableSegments) {
			return nil, ErrNoAvailableSegments
		}
		return nil, err
	}

	mergedSkipped := mergeSkippedSegments(ParseSkippedSegments(job.SkippedSegments), res.SkippedSegments)
	skippedBytes, err := json.Marshal(mergedSkipped)
	if err != nil {
		return nil, fmt.Errorf("encode skipped segments: %w", err)
	}

	remainingSegs := res.RemainingSegments
	remainingDur := res.RemainingDurationSeconds
	updated, err := m.store.RequeueJob(ctx, userID, jobID, db.RequeueJobOptions{
		AllowedStatuses: []string{db.JobStatusFailed},
		Message:         fmt.Sprintf("Skipping %d missing segment(s) — queued to assemble MP4…", len(mergedSkipped)),
		ClearMissing:    true,
		SetSkipped:      true,
		SkippedSegments: string(skippedBytes),
		SegmentCount:    &remainingSegs,
		DurationSeconds: &remainingDur,
	})
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			return nil, ErrInvalidTransition
		}
		return nil, err
	}

	m.emitTransition(updated, true, true)
	m.notifyQueue()
	return updated, nil
}

func (m *Manager) QueueUpload(ctx context.Context, userID, jobID string) (*db.Job, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}
	eligible := (job.Status == db.JobStatusCompleted && job.YouTubeVideoID == "") || job.Status == db.JobStatusReady
	if !eligible {
		return nil, ErrInvalidTransition
	}

	jobDir, err := SafeJobDir(m.jobsDir, jobID)
	if err != nil {
		return nil, err
	}
	if _, _, ok := m.verifyMP4(ctx, jobDir, job.DurationSeconds); !ok {
		_, _ = m.store.MarkJobMP4Deleted(ctx, userID, jobID, m.now())
		return nil, ErrMP4NotAvailable
	}

	uploadTrue := true
	updated, err := m.store.RequeueJob(ctx, userID, jobID, db.RequeueJobOptions{
		AllowedStatuses:  []string{db.JobStatusCompleted, db.JobStatusReady},
		Message:          "Queued for YouTube upload…",
		SetUploadEnabled: &uploadTrue,
		ClearCompletedAt: true,
	})
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			return nil, ErrInvalidTransition
		}
		return nil, err
	}

	m.emitTransition(updated, true, true)
	m.notifyQueue()
	return updated, nil
}

func (m *Manager) RetryAddToPlaylist(ctx context.Context, userID, jobID string) (*db.Job, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(job.YouTubeVideoID) == "" || strings.TrimSpace(job.TargetPlaylistID) == "" || job.PlaylistAdded {
		return nil, ErrInvalidTransition
	}

	settings, err := m.store.GetUserSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	if m.playlistAdder == nil || len(settings.YouTubeTokensEnc) == 0 {
		return nil, ErrYouTubeNotConnected
	}

	return m.addVideoToPlaylistAndPersist(ctx, job)
}

func (m *Manager) DeleteMP4(ctx context.Context, userID, jobID string) (*db.Job, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, err
	}
	if job.IsInFlightTransfer() {
		return nil, ErrJobActive
	}

	jobDir, err := SafeJobDir(m.jobsDir, jobID)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(filepath.Join(jobDir, "match.mp4")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove match.mp4: %w", err)
	}

	updated, err := m.store.MarkJobMP4Deleted(ctx, userID, jobID, m.now())
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			return nil, ErrJobActive
		}
		return nil, err
	}

	activeChanged := job.IsActive() != updated.IsActive()
	if activeChanged {
		m.emitTransition(updated, true, true)
	} else {
		m.emitCardUpdate(updated)
	}
	return updated, nil
}

func (m *Manager) DeleteJob(ctx context.Context, userID, jobID string) (*db.Job, error) {
	deleted, err := m.store.DeleteJob(ctx, userID, jobID)
	if err != nil {
		if errors.Is(err, db.ErrInvalidJobState) {
			return nil, ErrJobActive
		}
		return nil, err
	}

	m.cancelYouTubeMonitor(jobID)
	m.cancelSvilaMonitor(jobID)

	if jobDir, dirErr := SafeJobDir(m.jobsDir, jobID); dirErr == nil {
		if rmErr := os.RemoveAll(jobDir); rmErr != nil {
			m.logger.Warn("remove job dir after delete failed", "job_id", jobID, "err", rmErr)
		}
	}

	m.emitTransition(deleted, deleted.IsActive(), !deleted.IsActive())
	return deleted, nil
}

func (m *Manager) MP4FilePath(ctx context.Context, userID, jobID string) (*db.Job, string, error) {
	job, err := m.store.GetJobForUser(ctx, userID, jobID)
	if err != nil {
		return nil, "", err
	}
	if job.MP4State != db.ArtifactStateAvailable {
		return nil, "", ErrMP4NotAvailable
	}
	jobDir, err := SafeJobDir(m.jobsDir, jobID)
	if err != nil {
		return nil, "", ErrMP4NotAvailable
	}
	// Assembly and upload validate the media. Avoid spawning ffprobe on every range request.
	mp4Path, _, ok := statMP4(jobDir)
	if !ok {
		return nil, "", ErrMP4NotAvailable
	}
	return job, mp4Path, nil
}

func extractCandidateURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if match := urlExtractPattern.FindString(trimmed); match != "" {
		return strings.TrimRight(match, ".,);]!?")
	}
	return trimmed
}

func isValidPrivacy(p string) bool {
	switch p {
	case "private", "unlisted", "public":
		return true
	default:
		return false
	}
}

func mergeSkippedSegments(existing, added []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(added))
	for _, s := range existing {
		if s != "" {
			seen[s] = struct{}{}
		}
	}
	for _, s := range added {
		if s != "" {
			seen[s] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}
