package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/svila"
)

func installMonitorUpdateFailure(t *testing.T, store *db.Store, trigger, condition string) {
	t.Helper()
	_, err := store.DB().Exec(`
		CREATE TRIGGER ` + trigger + ` BEFORE UPDATE OF status ON jobs
		WHEN ` + condition + `
		BEGIN SELECT RAISE(ABORT, 'temporary database error'); END
	`)
	if err != nil {
		t.Fatal(err)
	}
}

func removeMonitorUpdateFailure(t *testing.T, store *db.Store, trigger string) {
	t.Helper()
	if _, err := store.DB().Exec(`DROP TRIGGER ` + trigger); err != nil {
		t.Fatal(err)
	}
}

func TestSvilaMonitorRetriesFailedTransition(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()
	job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:       h.user.ID,
		SourceURL:    "https://app.svila.ai/videos/monitor-transition",
		SvilaVideoID: "monitor-transition",
		WaitForSvila: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerConfig{
		Store:  h.store,
		Sealer: h.sealer,
		Resolver: &fakeResolver{fn: func(context.Context, svila.Credentials, string, svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			return &svila.ResolvedVideo{
				PlaylistURL: "https://cdn.smartcourt.ai/playlist.m3u8",
				MatchDate:   "2026-12-16",
			}, nil
		}},
	})
	const trigger = "fail_svila_monitor_transition"
	installMonitorUpdateFailure(t, h.store, trigger, "OLD.status = 'waiting_svila' AND NEW.status = 'queued'")

	if done := mgr.pollSvilaOnce(ctx, job.ID, time.Now().Add(time.Hour)); done {
		t.Fatal("monitor stopped after transient transition failure")
	}
	removeMonitorUpdateFailure(t, h.store, trigger)

	if done := mgr.pollSvilaOnce(ctx, job.ID, time.Now().Add(time.Hour)); !done {
		t.Fatal("monitor did not stop after successful transition")
	}
	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil || got.Status != db.JobStatusQueued {
		t.Fatalf("expected queued job after retry, got job=%+v err=%v", got, err)
	}
}

func TestSvilaMonitorRetriesFailedTimeoutSave(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()
	job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:       h.user.ID,
		SourceURL:    "https://app.svila.ai/videos/monitor-timeout",
		SvilaVideoID: "monitor-timeout",
		WaitForSvila: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerConfig{
		Store:  h.store,
		Sealer: h.sealer,
		Resolver: &fakeResolver{fn: func(context.Context, svila.Credentials, string, svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			return nil, svila.ErrPlaylistNotReady
		}},
	})
	const trigger = "fail_svila_monitor_timeout"
	installMonitorUpdateFailure(t, h.store, trigger, "OLD.status = 'waiting_svila' AND NEW.status = 'failed'")
	deadline := time.Now().Add(-time.Second)

	if done := mgr.pollSvilaOnce(ctx, job.ID, deadline); done {
		t.Fatal("monitor stopped after transient timeout-save failure")
	}
	removeMonitorUpdateFailure(t, h.store, trigger)

	if done := mgr.pollSvilaOnce(ctx, job.ID, deadline); !done {
		t.Fatal("monitor did not stop after successful timeout save")
	}
	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil || got.Status != db.JobStatusFailed {
		t.Fatalf("expected failed job after retry, got job=%+v err=%v", got, err)
	}
}

func seedYouTubeMonitorJob(t *testing.T, h *jobsTestHarness, videoID string) db.Job {
	t.Helper()
	ctx := context.Background()
	job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        h.user.ID,
		SourceURL:     "https://app.svila.ai/videos/" + videoID,
		SvilaVideoID:  videoID,
		UploadEnabled: true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	job, err = h.store.UpdateJobUploadComplete(ctx, job.ID, videoID, "https://www.youtube.com/watch?v="+videoID, false, "", "Checking…", "{}", "{}")
	if err != nil {
		t.Fatal(err)
	}
	return *job
}

func TestYouTubeMonitorRetriesFailedTransition(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()
	job := seedYouTubeMonitorJob(t, h, "monitor-transition")
	mgr := NewManager(ManagerConfig{
		Store: h.store,
		StatusChecker: &fakeStatusChecker{fn: func(context.Context, string, string) (*YouTubeProcessing, error) {
			return &YouTubeProcessing{HDReady: true, Playable: true}, nil
		}},
	})
	const trigger = "fail_youtube_monitor_transition"
	installMonitorUpdateFailure(t, h.store, trigger, "OLD.status = 'youtube_processing' AND NEW.status = 'completed'")
	notFoundCount := 0

	if done := mgr.pollYouTubeOnce(ctx, job.ID, time.Now().Add(time.Hour), &notFoundCount); done {
		t.Fatal("monitor stopped after transient transition failure")
	}
	removeMonitorUpdateFailure(t, h.store, trigger)

	if done := mgr.pollYouTubeOnce(ctx, job.ID, time.Now().Add(time.Hour), &notFoundCount); !done {
		t.Fatal("monitor did not stop after successful transition")
	}
	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil || got.Status != db.JobStatusCompleted {
		t.Fatalf("expected completed job after retry, got job=%+v err=%v", got, err)
	}
}

func TestYouTubeMonitorRetriesFailedProgressSave(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()
	job := seedYouTubeMonitorJob(t, h, "monitor-progress")
	mgr := NewManager(ManagerConfig{
		Store: h.store,
		StatusChecker: &fakeStatusChecker{fn: func(context.Context, string, string) (*YouTubeProcessing, error) {
			return &YouTubeProcessing{ProcessingStatus: "processing"}, nil
		}},
	})
	const trigger = "fail_youtube_monitor_progress"
	_, err := h.store.DB().Exec(`
		CREATE TRIGGER ` + trigger + ` BEFORE UPDATE OF yt_processing_json ON jobs
		WHEN OLD.status = 'youtube_processing'
		BEGIN SELECT RAISE(ABORT, 'temporary database error'); END
	`)
	if err != nil {
		t.Fatal(err)
	}
	notFoundCount := 0

	if done := mgr.pollYouTubeOnce(ctx, job.ID, time.Now().Add(time.Hour), &notFoundCount); done {
		t.Fatal("monitor stopped after transient progress-save failure")
	}
	if _, err := h.store.DB().Exec(`DROP TRIGGER ` + trigger); err != nil {
		t.Fatal(err)
	}
	if done := mgr.pollYouTubeOnce(ctx, job.ID, time.Now().Add(time.Hour), &notFoundCount); done {
		t.Fatal("monitor stopped after successful progress save")
	}
	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if proc := ParseYouTubeProcessing(got.YTProcessingJSON); proc == nil || proc.ProcessingStatus != "processing" {
		t.Fatalf("expected processing state to be saved after retry, got %+v", proc)
	}
}

func TestYouTubeMonitorRetriesFailedTimeoutSave(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()
	job := seedYouTubeMonitorJob(t, h, "monitor-timeout")
	mgr := NewManager(ManagerConfig{
		Store: h.store,
		StatusChecker: &fakeStatusChecker{fn: func(context.Context, string, string) (*YouTubeProcessing, error) {
			return &YouTubeProcessing{ProcessingStatus: "processing"}, nil
		}},
	})
	const trigger = "fail_youtube_monitor_timeout"
	installMonitorUpdateFailure(t, h.store, trigger, "OLD.status = 'youtube_processing' AND NEW.status = 'completed'")
	notFoundCount := 0
	deadline := time.Now().Add(-time.Second)

	if done := mgr.pollYouTubeOnce(ctx, job.ID, deadline, &notFoundCount); done {
		t.Fatal("monitor stopped after transient timeout-save failure")
	}
	removeMonitorUpdateFailure(t, h.store, trigger)

	if done := mgr.pollYouTubeOnce(ctx, job.ID, deadline, &notFoundCount); !done {
		t.Fatal("monitor did not stop after successful timeout save")
	}
	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil || got.Status != db.JobStatusCompleted {
		t.Fatalf("expected completed job after retry, got job=%+v err=%v", got, err)
	}
	proc := ParseYouTubeProcessing(got.YTProcessingJSON)
	if proc == nil || !proc.TimedOut {
		t.Fatalf("expected timed-out processing result after retry, got %+v", proc)
	}
}

func TestMonitorStopsForMissingOrChangedJob(t *testing.T) {
	h := newJobsHarness(t)
	mgr := NewManager(ManagerConfig{Store: h.store})
	ctx := context.Background()
	notFoundCount := 0

	if !mgr.pollYouTubeOnce(ctx, "missing", time.Now().Add(time.Hour), &notFoundCount) {
		t.Fatal("YouTube monitor should stop for a missing job")
	}
	if !mgr.pollSvilaOnce(ctx, "missing", time.Now().Add(time.Hour)) {
		t.Fatal("Svila monitor should stop for a missing job")
	}
	job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:       h.user.ID,
		SourceURL:    "https://app.svila.ai/videos/changed",
		SvilaVideoID: "changed",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !mgr.pollYouTubeOnce(ctx, job.ID, time.Now().Add(time.Hour), &notFoundCount) {
		t.Fatal("YouTube monitor should stop when the job status changes")
	}
	if !mgr.pollSvilaOnce(ctx, job.ID, time.Now().Add(time.Hour)) {
		t.Fatal("Svila monitor should stop when the job status changes")
	}
}
