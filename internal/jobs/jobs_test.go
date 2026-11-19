package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/svila"
)

type fakeResolver struct {
	fn func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error)
}

func (f *fakeResolver) ResolveVideo(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
	return f.fn(ctx, creds, inputURL, opts)
}

type fakeDownloader struct {
	fn func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error)
}

func (f *fakeDownloader) Download(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
	return f.fn(ctx, opts)
}

type fakeRemuxer struct {
	fn func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error)
}

func (f *fakeRemuxer) Remux(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
	return f.fn(ctx, opts)
}

type jobsTestHarness struct {
	store   *db.Store
	sealer  *crypto.Sealer
	user    *db.User
	dataDir string
	jobsDir string
}

func newJobsHarness(t *testing.T) *jobsTestHarness {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	jobsDir := filepath.Join(dataDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x42}, 32)
	sealer, err := crypto.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := &config.Config{
		DataDir:       dataDir,
		EncryptionKey: key,
		OwnerUsername: "owner",
		OwnerPassword: "pw",
		SvilaEmail:    "player@svila.test",
		SvilaPassword: "svila-secret-password",
	}
	if _, err := auth.SeedOwnerIfEmpty(ctx, store, sealer, cfg); err != nil {
		t.Fatal(err)
	}
	user, err := store.GetUserByUsername(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	return &jobsTestHarness{
		store:   store,
		sealer:  sealer,
		user:    user,
		dataDir: dataDir,
		jobsDir: jobsDir,
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func generateTestTS(t *testing.T, count int) [][]byte {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg binary not found in PATH")
	}
	dir := t.TempDir()
	out := make([][]byte, 0, count)
	for i := range count {
		p := filepath.Join(dir, fmt.Sprintf("seg_%d.ts", i))
		cmd := exec.Command(
			bin, "-y", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc=duration=1:size=160x120:rate=15",
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=1", 440+i*110),
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "64k",
			"-f", "mpegts", p,
		)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate TS %d: %v (%s)", i, err, string(b))
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, data)
	}
	return out
}

func TestManagerStrictSingleTransferFIFOOrder(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	var currentActive atomic.Int32
	var maxActive atomic.Int32
	var orderMu sync.Mutex
	var executionOrder []string

	recordConcurrency := func(videoID string) func() {
		cur := currentActive.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		orderMu.Lock()
		executionOrder = append(executionOrder, videoID)
		orderMu.Unlock()
		return func() {
			currentActive.Add(-1)
		}
	}

	mgr := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		FreeSpace: func(string) (uint64, error) {
			return 50 << 30, nil
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			parsed, _ := svila.ParseVideoURL(inputURL)
			done := recordConcurrency(parsed.VideoID)
			defer done()
			time.Sleep(20 * time.Millisecond)
			return &svila.ResolvedVideo{
				VideoID:      parsed.VideoID,
				CanonicalURL: parsed.CanonicalURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-19/" + parsed.VideoID + "/modified_playlist.m3u8",
				MatchDate:    "2026-11-19",
				Title:        "padel 19.11.2026",
			}, nil
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			if err := os.MkdirAll(filepath.Join(opts.JobDir, "segments"), 0o750); err != nil {
				return nil, err
			}
			_ = os.WriteFile(filepath.Join(opts.JobDir, "local.m3u8"), []byte("#EXTM3U\n#EXTINF:1,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "segments", "000000.ts"), []byte("ts"), 0o640)
			return &hls.DownloadResult{
				LocalPlaylistPath: filepath.Join(opts.JobDir, "local.m3u8"),
				SegmentsDir:       filepath.Join(opts.JobDir, "segments"),
				DurationSeconds:   10,
				SegmentCount:      1,
			}, nil
		}},
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			if err := os.WriteFile(opts.OutputPath, []byte("mp4-bytes"), 0o640); err != nil {
				return nil, err
			}
			_ = os.RemoveAll(opts.CleanupSegmentsDir)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 9, SegmentsDeleted: true}, nil
		}},
	})

	j1, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/fifo_vid_01",
		HasUploadEnabled: true,
		UploadEnabled:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	j2, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/fifo_vid_02",
		HasUploadEnabled: true,
		UploadEnabled:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	j3, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/fifo_vid_03",
		HasUploadEnabled: true,
		UploadEnabled:    false,
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr.Start(ctx)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	waitForCondition(t, 5*time.Second, func() bool {
		g1, _ := h.store.GetJob(ctx, j1.ID)
		g2, _ := h.store.GetJob(ctx, j2.ID)
		g3, _ := h.store.GetJob(ctx, j3.ID)
		return g1.Status == db.JobStatusCompleted && g2.Status == db.JobStatusCompleted && g3.Status == db.JobStatusCompleted
	}, "all 3 FIFO jobs completed")

	if maxActive.Load() != 1 {
		t.Fatalf("strict single-transfer violated: max concurrent = %d", maxActive.Load())
	}
	wantOrder := []string{"fifo_vid_01", "fifo_vid_02", "fifo_vid_03"}
	orderMu.Lock()
	gotOrder := slices.Clone(executionOrder)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("FIFO execution order mismatch: got %v, want %v", gotOrder, wantOrder)
	}

	// QueueUpload on download-only job flips upload_enabled=1 and puts it through FIFO -> ready (since YT disconnected).
	queuedUp, err := mgr.QueueUpload(ctx, h.user.ID, j1.ID)
	if err != nil {
		t.Fatalf("QueueUpload: %v", err)
	}
	if !queuedUp.UploadEnabled || queuedUp.Status != db.JobStatusQueued {
		t.Fatalf("unexpected queued upload job: %+v", queuedUp)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, j1.ID)
		return g.Status == db.JobStatusReady
	}, "queued upload job transitioned to ready")
}

func TestManagerRealFFmpegDownloadOnlyAndSkipMissingAndDiskGuard(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()
	tsSegs := generateTestTS(t, 3)

	var failSeg1 atomic.Bool
	failSeg1.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2026-11-19/match/modified_playlist.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\ns0.ts\n#EXTINF:1.0,\ns1.ts\n#EXTINF:1.0,\ns2.ts\n#EXT-X-ENDLIST\n"))
		case "/2026-11-19/match/s0.ts":
			_, _ = w.Write(tsSegs[0])
		case "/2026-11-19/match/s1.ts":
			if failSeg1.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(tsSegs[1])
		case "/2026-11-19/match/s2.ts":
			_, _ = w.Write(tsSegs[2])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var freeBytes atomic.Uint64
	freeBytes.Store(20 << 30)

	var remuxCalls atomic.Int32
	realFFmpeg := ffmpeg.NewRunner("")

	mgr := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		FreeSpace: func(string) (uint64, error) {
			return freeBytes.Load(), nil
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			parsed, _ := svila.ParseVideoURL(inputURL)
			return &svila.ResolvedVideo{
				VideoID:      parsed.VideoID,
				CanonicalURL: parsed.CanonicalURL,
				PlaylistURL:  srv.URL + "/2026-11-19/match/modified_playlist.m3u8",
				MatchDate:    "2026-11-19",
				Metadata: svila.MatchMetadata{
					ClubName:  "Club Sol",
					CourtName: "Court 4",
				},
			}, nil
		}},
		Downloader: hls.NewDownloader(srv.Client()),
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			remuxCalls.Add(1)
			return realFFmpeg.Remux(ctx, opts)
		}},
	})
	mgr.Start(ctx)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	// 1. Download-only job with 1 missing segment -> fails with missing_segments & segments_state=available.
	job, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/realpipe01",
		Title:            "padel {dd}.{mm} {club} - {court}",
		HasUploadEnabled: true,
		UploadEnabled:    false,
	})
	if err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, 10*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, job.ID)
		return g.Status == db.JobStatusFailed
	}, "job failed with missing segment")

	failedJob, _ := h.store.GetJob(ctx, job.ID)
	if failedJob.SegmentsState != db.ArtifactStateAvailable {
		t.Fatalf("expected segments_state=available, got %s", failedJob.SegmentsState)
	}
	if missing := ParseMissingSegments(failedJob.MissingSegments); len(missing) != 1 || missing[0].Filename != "000001.ts" {
		t.Fatalf("unexpected missing_segments: %q", failedJob.MissingSegments)
	}
	if failedJob.Title != "padel 19.11 Club Sol - Court 4" {
		t.Fatalf("expected templated title rendered, got %q", failedJob.Title)
	}

	// 2. Drop disk space below guard (5 GB) -> SkipMissing queues, hits Disk Guard #2 BEFORE remux, leaving segments intact!
	freeBytes.Store(1 << 30)
	if _, err := mgr.SkipMissing(ctx, h.user.ID, job.ID); err != nil {
		t.Fatalf("SkipMissing: %v", err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, job.ID)
		return g.Status == db.JobStatusFailed && strings.Contains(g.Message, "low disk space")
	}, "disk guard failure before remux")
	if remuxCalls.Load() != 0 {
		t.Fatalf("expected FFmpeg not invoked when disk guard fails before remux, got %d", remuxCalls.Load())
	}

	// 3. Free disk space -> Retry skips download (segments already on disk!), runs real FFmpeg, completes!
	freeBytes.Store(20 << 30)
	if _, err := mgr.Retry(ctx, h.user.ID, job.ID); err != nil {
		t.Fatalf("Retry after disk freed: %v", err)
	}
	waitForCondition(t, 10*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, job.ID)
		return g.Status == db.JobStatusCompleted
	}, "completed download-only MP4 after retry")

	doneJob, _ := h.store.GetJob(ctx, job.ID)
	if doneJob.MP4State != db.ArtifactStateAvailable || doneJob.SegmentsState != db.ArtifactStateDeleted {
		t.Fatalf("unexpected artifact states: mp4=%s seg=%s", doneJob.MP4State, doneJob.SegmentsState)
	}
	if doneJob.OutputBytes == nil || *doneJob.OutputBytes <= 0 {
		t.Fatalf("expected positive OutputBytes, got %v", doneJob.OutputBytes)
	}
	if skipped := ParseSkippedSegments(doneJob.SkippedSegments); !slices.Equal(skipped, []string{"000001.ts"}) {
		t.Fatalf("expected skipped_segments preserved, got %v", skipped)
	}
	jobDir, _ := SafeJobDir(h.jobsDir, job.ID)
	if _, _, ok := VerifyMP4(jobDir); !ok {
		t.Fatal("expected verified match.mp4 on disk")
	}
	if _, statErr := os.Stat(filepath.Join(jobDir, "segments")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected segments/ removed after assembly, got %v", statErr)
	}

	// DeleteMP4 deletes file while preserving history row.
	afterDelMP4, err := mgr.DeleteMP4(ctx, h.user.ID, job.ID)
	if err != nil {
		t.Fatalf("DeleteMP4: %v", err)
	}
	if afterDelMP4.MP4State != db.ArtifactStateDeleted || afterDelMP4.Status != db.JobStatusCompleted {
		t.Fatalf("unexpected state after DeleteMP4: %+v", afterDelMP4)
	}
	if _, _, ok := VerifyMP4(jobDir); ok {
		t.Fatal("expected match.mp4 deleted from disk")
	}
}

func TestManagerCancelActiveVsGracefulStopAndConcurrentEdit(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	resolvingStarted := make(chan struct{})
	releaseResolve := make(chan struct{})

	mgr := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		FreeSpace: func(string) (uint64, error) {
			return 50 << 30, nil
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			select {
			case <-resolvingStarted:
			default:
				close(resolvingStarted)
			}
			select {
			case <-releaseResolve:
				return &svila.ResolvedVideo{
					VideoID:      "editcancel1",
					CanonicalURL: inputURL,
					PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-19/x/modified_playlist.m3u8",
					MatchDate:    "2026-11-19",
				}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			return &hls.DownloadResult{DurationSeconds: 5, SegmentCount: 1}, nil
		}},
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			_ = os.WriteFile(opts.OutputPath, []byte("ok"), 0o640)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 2, SegmentsDeleted: true}, nil
		}},
	})
	mgr.Start(ctx)

	// Job A: test concurrent inline EditDetails during resolving + user Cancel.
	jA, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/editcancel1",
		HasUploadEnabled: true,
		UploadEnabled:    false,
	})
	if err != nil {
		t.Fatal(err)
	}

	<-resolvingStarted
	edited, err := mgr.EditDetails(ctx, h.user.ID, jA.ID, EditJobInput{
		Title:         "Live Edited {dd}.{mm}",
		Description:   "Edited desc",
		PrivacyStatus: "unlisted",
	})
	if err != nil || edited.Title != "Live Edited {dd}.{mm}" {
		t.Fatalf("EditDetails while resolving failed: edited=%+v err=%v", edited, err)
	}

	// Cannot delete running job A.
	if _, err := mgr.DeleteJob(ctx, h.user.ID, jA.ID); !errors.Is(err, ErrJobActive) {
		t.Fatalf("expected ErrJobActive deleting active job, got %v", err)
	}

	cancelledA, err := mgr.Cancel(ctx, h.user.ID, jA.ID)
	if err != nil {
		t.Fatalf("Cancel active job: %v", err)
	}
	if cancelledA.Status != db.JobStatusCancelled {
		t.Fatalf("expected cancelled status, got %s", cancelledA.Status)
	}

	// Job B: test graceful Manager.Stop preserves resolving status (does not fail/cancel).
	resolvingStarted = make(chan struct{})
	jB, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/graceful01",
	})
	if err != nil {
		t.Fatal(err)
	}
	<-resolvingStarted

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopCancel()
	if err := mgr.Stop(stopCtx); err != nil {
		t.Fatalf("Manager.Stop: %v", err)
	}

	gotB, _ := h.store.GetJob(ctx, jB.ID)
	if gotB.Status != db.JobStatusResolving {
		t.Fatalf("expected graceful stop to preserve resolving status for startup recovery, got %s", gotB.Status)
	}

	// New manager instance recovers job B cleanly and preserves its inline-edited title!
	close(releaseResolve)
	var resumedYT []string
	mgr2 := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		FreeSpace: func(string) (uint64, error) {
			return 50 << 30, nil
		},
		OnResumeYouTubeWatch: func(j db.Job) {
			resumedYT = append(resumedYT, j.ID)
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			return &svila.ResolvedVideo{
				VideoID:      "graceful01",
				CanonicalURL: inputURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-19/g/modified_playlist.m3u8",
				MatchDate:    "2026-11-19",
			}, nil
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			return &hls.DownloadResult{DurationSeconds: 5, SegmentCount: 1}, nil
		}},
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			_ = os.WriteFile(opts.OutputPath, []byte("mp4"), 0o640)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 3, SegmentsDeleted: true}, nil
		}},
	})
	summary, err := mgr2.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	if summary.RequeuedCount != 1 {
		t.Fatalf("expected 1 requeued job on recovery, got %+v", summary)
	}
	mgr2.Start(ctx)
	t.Cleanup(func() { _ = mgr2.Stop(context.Background()) })

	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, jB.ID)
		return g.Status == db.JobStatusReady
	}, "recovered job finished assembly and entered ready")

	// Ready job is editable, while completed job is not editable.
	if _, err := mgr2.EditDetails(ctx, h.user.ID, jB.ID, EditJobInput{
		Title:         "Edited While Ready",
		PrivacyStatus: "public",
	}); err != nil {
		t.Fatalf("EditDetails while ready failed: %v", err)
	}
	if _, err := mgr2.EditDetails(ctx, h.user.ID, jA.ID, EditJobInput{
		Title:         "Edited While Cancelled",
		PrivacyStatus: "public",
	}); !errors.Is(err, ErrNotEditable) {
		t.Fatalf("expected ErrNotEditable on cancelled job, got %v", err)
	}

	// DeleteJob removes DB row and directory.
	jobDirA, _ := SafeJobDir(h.jobsDir, jA.ID)
	_ = os.MkdirAll(jobDirA, 0o750)
	_ = os.WriteFile(filepath.Join(jobDirA, "junk"), []byte("x"), 0o640)
	if _, err := mgr2.DeleteJob(ctx, h.user.ID, jA.ID); err != nil {
		t.Fatalf("DeleteJob A: %v", err)
	}
	if _, statErr := os.Stat(jobDirA); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected jobDirA removed, got %v", statErr)
	}
}

func TestManagerDiskGuardBeforeDownloadAndStartupRecovery(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	var downloadCalls atomic.Int32
	mgr := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		FreeSpace: func(string) (uint64, error) {
			return 1 << 30, nil // 1 GiB free < default 5 GB guard
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			return &svila.ResolvedVideo{
				VideoID:      "diskguarddl",
				CanonicalURL: inputURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-19/d/modified_playlist.m3u8",
				MatchDate:    "2026-11-19",
			}, nil
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			downloadCalls.Add(1)
			return &hls.DownloadResult{}, nil
		}},
	})
	mgr.Start(ctx)

	jDL, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/diskguarddl",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, jDL.ID)
		return g.Status == db.JobStatusFailed
	}, "disk guard failure before download")
	if downloadCalls.Load() != 0 {
		t.Fatalf("expected Downloader not called on low disk space, got %d", downloadCalls.Load())
	}
	failedDL, _ := h.store.GetJob(ctx, jDL.ID)
	if !strings.Contains(failedDL.Message, "low disk space") {
		t.Fatalf("expected actionable low disk space message, got %q", failedDL.Message)
	}
	if err := mgr.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Test Manager.RecoverOnStartup with uploading (with/without MP4), assembling partial MP4, and youtube_processing.
	makeJob := func(vid, status string) *db.Job {
		j, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
			UserID:        h.user.ID,
			SourceURL:     "https://app.svila.ai/videos/" + vid,
			SvilaVideoID:  vid,
			UploadEnabled: true,
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.UpdateJobStage(ctx, j.ID, status, "in "+status, "{}", false); err != nil {
			t.Fatal(err)
		}
		return j
	}

	jAsm := makeJob("rec_asm_01", db.JobStatusAssembling)
	jAsmDir, _ := SafeJobDir(h.jobsDir, jAsm.ID)
	_ = os.MkdirAll(jAsmDir, 0o750)
	_ = os.WriteFile(filepath.Join(jAsmDir, "match.mp4"), []byte("partial"), 0o640)

	jUpWithMP4 := makeJob("rec_up_ok1", db.JobStatusUploading)
	jUpDir, _ := SafeJobDir(h.jobsDir, jUpWithMP4.ID)
	_ = os.MkdirAll(jUpDir, 0o750)
	_ = os.WriteFile(filepath.Join(jUpDir, "match.mp4"), []byte("complete-mp4-data"), 0o640)

	jUpNoMP4 := makeJob("rec_up_no1", db.JobStatusUploading)
	jYT := makeJob("rec_yt_001", db.JobStatusYouTubeProcessing)

	var resumedYT []string
	mgrRec := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		OnResumeYouTubeWatch: func(j db.Job) {
			resumedYT = append(resumedYT, j.ID)
		},
	})
	summary, err := mgrRec.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	if summary.RequeuedCount != 1 || summary.ReadyCount != 1 || summary.FailedCount != 1 || summary.ResumedYouTubeCount != 1 {
		t.Fatalf("unexpected recovery summary: %+v", summary)
	}
	if !slices.Equal(resumedYT, []string{jYT.ID}) {
		t.Fatalf("expected OnResumeYouTubeWatch for %s, got %v", jYT.ID, resumedYT)
	}
	if _, statErr := os.Stat(filepath.Join(jAsmDir, "match.mp4")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected partial match.mp4 cleaned during recovery, got %v", statErr)
	}

	gotUpOK, _ := h.store.GetJob(ctx, jUpWithMP4.ID)
	if gotUpOK.Status != db.JobStatusReady || gotUpOK.Message != "Upload interrupted by server restart — tap Retry upload if it didn't finish on YouTube" {
		t.Fatalf("unexpected recovered uploading-with-MP4 job: %+v", gotUpOK)
	}
	gotUpNo, _ := h.store.GetJob(ctx, jUpNoMP4.ID)
	if gotUpNo.Status != db.JobStatusFailed {
		t.Fatalf("expected uploading-without-MP4 job failed, got %s", gotUpNo.Status)
	}
}

type fakeUploader struct {
	fn func(ctx context.Context, job db.Job, settings db.UserSettings, mp4Path string, onProgress func(UploadMetrics)) (*UploadResult, error)
}

func (f *fakeUploader) Upload(ctx context.Context, job db.Job, settings db.UserSettings, mp4Path string, onProgress func(UploadMetrics)) (*UploadResult, error) {
	return f.fn(ctx, job, settings, mp4Path, onProgress)
}

type fakePlaylistAdder struct {
	fn func(ctx context.Context, userID, playlistID, videoID string) error
}

func (f *fakePlaylistAdder) AddVideoToPlaylist(ctx context.Context, userID, playlistID, videoID string) error {
	return f.fn(ctx, userID, playlistID, videoID)
}

type fakeStatusChecker struct {
	fn func(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error)
}

func (f *fakeStatusChecker) CheckVideoProcessing(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error) {
	return f.fn(ctx, userID, videoID)
}
