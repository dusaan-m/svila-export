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

func TestVerifyMP4RejectsCorruptNonemptyFile(t *testing.T) {
	jobDir := t.TempDir()
	path := filepath.Join(jobDir, "match.mp4")
	if err := os.WriteFile(path, []byte("not an MP4"), 0o640); err != nil {
		t.Fatal(err)
	}

	if _, _, ok := verifyMP4With(jobDir, 12, func(string, float64) error {
		return errors.New("invalid media")
	}); ok {
		t.Fatal("expected corrupt nonempty MP4 to be rejected")
	}

	var gotDuration float64
	if _, size, ok := verifyMP4With(jobDir, 12, func(_ string, duration float64) error {
		gotDuration = duration
		return nil
	}); !ok || size == 0 || gotDuration != 12 {
		t.Fatalf("expected injected verifier to accept file with expected duration, size=%d ok=%v duration=%v", size, ok, gotDuration)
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

func TestAssemblyCleanupRequiresCommittedMP4AndRecovers(t *testing.T) {
	ctx := context.Background()
	h := newJobsHarness(t)
	settings, err := h.store.GetUserSettings(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	newAssemblyJob := func(t *testing.T, videoID string) (*db.Job, string, string) {
		t.Helper()
		job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
			UserID:       h.user.ID,
			SourceURL:    "https://app.svila.ai/videos/" + videoID,
			SvilaVideoID: videoID,
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.UpdateJobStage(ctx, job.ID, db.JobStatusAssembling, "assembling", "{}", false); err != nil {
			t.Fatal(err)
		}
		jobDir, err := SafeJobDir(h.jobsDir, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		segmentsDir := filepath.Join(jobDir, "segments")
		if err := os.MkdirAll(segmentsDir, 0o750); err != nil {
			t.Fatal(err)
		}
		segmentPath := filepath.Join(segmentsDir, "000000.ts")
		for path, content := range map[string]string{
			segmentPath:                         "segment",
			filepath.Join(jobDir, "local.m3u8"): "#EXTM3U\n#EXTINF:1,\nsegments/000000.ts\n#EXT-X-ENDLIST\n",
		} {
			if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
				t.Fatal(err)
			}
		}
		return job, jobDir, segmentPath
	}
	newManager := func(remuxer MediaRemuxer) *Manager {
		return NewManager(ManagerConfig{
			Store:   h.store,
			Sealer:  h.sealer,
			DataDir: h.dataDir,
			JobsDir: h.jobsDir,
			FreeSpace: func(string) (uint64, error) {
				return 50 << 30, nil
			},
			Remuxer:     remuxer,
			MP4Verifier: func(context.Context, string, float64) error { return nil },
		})
	}

	t.Run("cleanup_after_commit", func(t *testing.T) {
		job, jobDir, segmentPath := newAssemblyJob(t, "assemblycommit")
		mgr := newManager(&fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			duringRemux, err := h.store.GetJob(ctx, job.ID)
			if err != nil {
				return nil, err
			}
			if duringRemux.MP4State == db.ArtifactStateAvailable {
				return nil, errors.New("MP4 marked available before remux")
			}
			if _, err := os.Stat(segmentPath); err != nil {
				return nil, fmt.Errorf("source segment removed before MP4 commit: %w", err)
			}
			if err := os.WriteFile(opts.OutputPath, []byte("verified-mp4"), 0o640); err != nil {
				return nil, err
			}
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 12}, nil
		}})
		progress := ParseProgressJSON(job.ProgressJSON)
		completed, output, ok := mgr.runAssemblyStage(ctx, job, settings, jobDir, &progress)
		if !ok || output != filepath.Join(jobDir, "match.mp4") || completed.MP4State != db.ArtifactStateAvailable {
			t.Fatalf("unexpected assembly result: completed=%+v output=%q ok=%v", completed, output, ok)
		}
		finalJob, err := h.store.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if finalJob.SegmentsState != db.ArtifactStateDeleted {
			t.Fatalf("segments state = %q, want deleted", finalJob.SegmentsState)
		}
		if _, err := os.Stat(filepath.Dir(segmentPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("segments directory should be removed after commit, got %v", err)
		}
	})

	t.Run("failed_commit_preserves_segments", func(t *testing.T) {
		job, jobDir, segmentPath := newAssemblyJob(t, "assemblyfail")
		jobCtx, cancel := context.WithCancel(ctx)
		mgr := newManager(&fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			if err := os.WriteFile(opts.OutputPath, []byte("uncommitted-mp4"), 0o640); err != nil {
				return nil, err
			}
			cancel()
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 15}, nil
		}})
		progress := ParseProgressJSON(job.ProgressJSON)
		if _, _, ok := mgr.runAssemblyStage(jobCtx, job, settings, jobDir, &progress); ok {
			t.Fatal("expected cancelled SQLite commit to fail")
		}
		if _, err := os.Stat(segmentPath); err != nil {
			t.Fatalf("source segment must survive failed commit: %v", err)
		}
		after, err := h.store.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.MP4State == db.ArtifactStateAvailable {
			t.Fatal("MP4 unexpectedly marked available")
		}
	})

	t.Run("startup_recovery_retries_cleanup", func(t *testing.T) {
		job, jobDir, segmentPath := newAssemblyJob(t, "assemblyrecover")
		if err := os.WriteFile(filepath.Join(jobDir, "match.mp4"), []byte("committed-mp4"), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.UpdateJobAssemblyComplete(ctx, job.ID, 13, "{}"); err != nil {
			t.Fatal(err)
		}
		mgr := newManager(nil)
		if _, err := mgr.RecoverOnStartup(ctx); err != nil {
			t.Fatal(err)
		}
		requeued, err := h.store.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgr.processJob(ctx, requeued)
		recovered, err := h.store.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if recovered.Status != db.JobStatusCompleted || recovered.SegmentsState != db.ArtifactStateDeleted {
			t.Fatalf("recovered job state = %s/%s, want completed/deleted", recovered.Status, recovered.SegmentsState)
		}
		if _, err := os.Stat(filepath.Dir(segmentPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("startup recovery should clean committed-job segments, got %v", err)
		}
	})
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
		MP4Verifier: func(context.Context, string, float64) error {
			return nil
		},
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
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 9}, nil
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

	// 2. Keep the 5 GB reserve but not enough space for the estimated remux output.
	freeBytes.Store(5 << 30)
	if _, err := mgr.SkipMissing(ctx, h.user.ID, job.ID); err != nil {
		t.Fatalf("SkipMissing: %v", err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, job.ID)
		return g.Status == db.JobStatusFailed && strings.Contains(g.Message, "assembly needs about")
	}, "assembly space estimate failure before remux")
	if remuxCalls.Load() != 0 {
		t.Fatalf("expected FFmpeg not invoked when assembly estimate fails, got %d", remuxCalls.Load())
	}
	jobDir, _ := SafeJobDir(h.jobsDir, job.ID)
	if !hasAnyDownloadedSegments(filepath.Join(jobDir, "segments")) {
		t.Fatal("expected downloaded segments to remain available for retry")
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
	jobDir, _ = SafeJobDir(h.jobsDir, job.ID)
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
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 2}, nil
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
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 3}, nil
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

	jUpCorrupt := makeJob("rec_up_bad1", db.JobStatusUploading)
	jUpCorruptDir, _ := SafeJobDir(h.jobsDir, jUpCorrupt.ID)
	_ = os.MkdirAll(jUpCorruptDir, 0o750)
	_ = os.WriteFile(filepath.Join(jUpCorruptDir, "match.mp4"), []byte("corrupt-but-nonempty"), 0o640)

	jUpNoMP4 := makeJob("rec_up_no1", db.JobStatusUploading)
	jYT := makeJob("rec_yt_001", db.JobStatusYouTubeProcessing)

	var resumedYT []string
	mgrRec := NewManager(ManagerConfig{
		Store:   h.store,
		Sealer:  h.sealer,
		DataDir: h.dataDir,
		JobsDir: h.jobsDir,
		MP4Verifier: func(_ context.Context, path string, _ float64) error {
			if strings.Contains(path, jUpCorrupt.ID) {
				return errors.New("corrupt MP4")
			}
			return nil
		},
		OnResumeYouTubeWatch: func(j db.Job) {
			resumedYT = append(resumedYT, j.ID)
		},
	})
	summary, err := mgrRec.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	if summary.RequeuedCount != 1 || summary.ReadyCount != 1 || summary.FailedCount != 2 || summary.ResumedYouTubeCount != 1 {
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
	gotUpCorrupt, _ := h.store.GetJob(ctx, jUpCorrupt.ID)
	if gotUpCorrupt.Status != db.JobStatusFailed || gotUpCorrupt.MP4State != db.ArtifactStateDeleted {
		t.Fatalf("expected uploading job with corrupt MP4 to fail recovery, got %+v", gotUpCorrupt)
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

func TestAcceptedYouTubeUploadPersistsAfterCancellationBeforePlaylist(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	settings, err := h.store.GetUserSettings(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, []byte("sealed-token"), time.Now(), "test"); err != nil {
		t.Fatal(err)
	}

	job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:           h.user.ID,
		SourceURL:        "https://app.svila.ai/videos/cancel_after_upload",
		SvilaVideoID:     "cancel_after_upload",
		TargetPlaylistID: "PL_01",
		UploadEnabled:    true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}

	uploadCalls := atomic.Int32{}
	var cancelUpload context.CancelFunc
	mgr := NewManager(ManagerConfig{
		Store: h.store,
		Uploader: &fakeUploader{fn: func(context.Context, db.Job, db.UserSettings, string, func(UploadMetrics)) (*UploadResult, error) {
			uploadCalls.Add(1)
			cancelUpload()
			return &UploadResult{VideoID: "yt_accepted", VideoURL: "https://www.youtube.com/watch?v=yt_accepted"}, nil
		}},
		PlaylistAdder: &fakePlaylistAdder{fn: func(ctx context.Context, _, _, _ string) error {
			return ctx.Err()
		}},
	})
	jobCtx, cancel := context.WithCancel(ctx)
	cancelUpload = cancel
	mp4Path := filepath.Join(t.TempDir(), "match.mp4")
	if err := os.WriteFile(mp4Path, []byte("mp4"), 0o640); err != nil {
		t.Fatal(err)
	}

	mgr.finishOrUpload(jobCtx, job, settings, mp4Path, JobProgress{})

	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if uploadCalls.Load() != 1 || got.YouTubeVideoID != "yt_accepted" || got.Status != db.JobStatusYouTubeProcessing {
		t.Fatalf("accepted upload was not durably recorded after cancellation: calls=%d job=%+v", uploadCalls.Load(), got)
	}
	if got.PlaylistAdded || !strings.Contains(got.PlaylistError, context.Canceled.Error()) {
		t.Fatalf("expected canceled playlist insertion to be persisted for retry, got %+v", got)
	}
}

func TestRequeuedAcceptedYouTubeUploadDoesNotUploadAgain(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	job, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        h.user.ID,
		SourceURL:     "https://app.svila.ai/videos/retry_accepted",
		SvilaVideoID:  "retry_accepted",
		UploadEnabled: true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateJobUploadComplete(ctx, job.ID, "yt_accepted", "https://www.youtube.com/watch?v=yt_accepted", false, "", "Checking…", "{}", "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateJobYouTubeProcessing(ctx, job.ID, db.JobStatusCancelled, "Cancelled", "{}", false); err != nil {
		t.Fatal(err)
	}
	requeued, err := h.store.RequeueJob(ctx, h.user.ID, job.ID, db.RequeueJobOptions{
		AllowedStatuses: []string{db.JobStatusCancelled},
	})
	if err != nil {
		t.Fatal(err)
	}

	uploadCalls := atomic.Int32{}
	mgr := NewManager(ManagerConfig{
		Store: h.store,
		Uploader: &fakeUploader{fn: func(context.Context, db.Job, db.UserSettings, string, func(UploadMetrics)) (*UploadResult, error) {
			uploadCalls.Add(1)
			return nil, errors.New("must not upload an already accepted video")
		}},
	})
	settings, err := h.store.GetUserSettings(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	mgr.finishOrUpload(ctx, requeued, settings, "", JobProgress{})

	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if uploadCalls.Load() != 0 || got.Status != db.JobStatusYouTubeProcessing || got.YouTubeVideoID != "yt_accepted" {
		t.Fatalf("requeued accepted upload was uploaded again: calls=%d job=%+v", uploadCalls.Load(), got)
	}
}

func TestManagerNonBlockingYouTubeMonitorPlaylistRetryAndRetention(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	// Seed encrypted dummy YouTube token so finishOrUpload enters upload stage.
	st, err := h.store.GetUserSettings(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, []byte("sealed-token"), time.Now(), "test"); err != nil {
		t.Fatal(err)
	}
	st.MP4RetentionMode = "after_upload"
	if err := h.store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatal(err)
	}

	var currentClock atomic.Int64
	baseTime := time.Date(2026, 11, 23, 20, 0, 0, 0, time.UTC)
	currentClock.Store(baseTime.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, currentClock.Load()).UTC() }

	var playlistAttempt atomic.Int32
	var pollCount atomic.Int32
	allowHD := make(chan struct{})
	firstMonitoring := make(chan struct{})
	var firstMonOnce sync.Once
	secondStarted := make(chan struct{})

	mgr := NewManager(ManagerConfig{
		Store:                 h.store,
		Sealer:                h.sealer,
		DataDir:               h.dataDir,
		JobsDir:               h.jobsDir,
		YouTubePollInterval:   20 * time.Millisecond,
		YouTubeMonitorTimeout: 5 * time.Second,
		SweepInterval:         time.Hour,
		Now:                   nowFn,
		FreeSpace:             func(string) (uint64, error) { return 50 << 30, nil },
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			parsed, _ := svila.ParseVideoURL(inputURL)
			if parsed.VideoID == "yt_next_02" {
				select {
				case <-secondStarted:
				default:
					close(secondStarted)
				}
			}
			return &svila.ResolvedVideo{
				VideoID:      parsed.VideoID,
				CanonicalURL: parsed.CanonicalURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-23/" + parsed.VideoID + "/modified_playlist.m3u8",
				MatchDate:    "2026-11-23",
			}, nil
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			_ = os.MkdirAll(filepath.Join(opts.JobDir, "segments"), 0o750)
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
			_ = os.WriteFile(opts.OutputPath, []byte("mp4-bytes-12345"), 0o640)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 15}, nil
		}},
		Uploader: &fakeUploader{fn: func(ctx context.Context, job db.Job, settings db.UserSettings, mp4Path string, onProgress func(UploadMetrics)) (*UploadResult, error) {
			onProgress(UploadMetrics{Percent: 50, UploadedBytes: 7, TotalBytes: 15, Detail: "Uploading 50%"})
			if job.SvilaVideoID == "yt_first_01" {
				return &UploadResult{
					VideoID:  "ytv_001",
					VideoURL: "https://www.youtube.com/watch?v=ytv_001",
				}, nil
			}
			return &UploadResult{
				VideoID:  "ytv_002",
				VideoURL: "https://www.youtube.com/watch?v=ytv_002",
			}, nil
		}},
		PlaylistAdder: &fakePlaylistAdder{fn: func(ctx context.Context, userID, playlistID, videoID string) error {
			uploaded, err := h.store.ListJobsByUser(ctx, userID, 10)
			if err != nil {
				return fmt.Errorf("list jobs before playlist insertion: %w", err)
			}
			persisted := false
			for _, candidate := range uploaded {
				if candidate.YouTubeVideoID == videoID {
					persisted = true
					break
				}
			}
			if !persisted {
				return fmt.Errorf("playlist insertion started before video ID %q was persisted", videoID)
			}
			if playlistAttempt.Add(1) == 1 {
				return errors.New("temporary playlist api error")
			}
			return nil
		}},
		StatusChecker: &fakeStatusChecker{fn: func(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error) {
			if videoID == "ytv_001" {
				firstMonOnce.Do(func() { close(firstMonitoring) })
				n := pollCount.Add(1)
				select {
				case <-allowHD:
					return &YouTubeProcessing{
						Playable:         true,
						HDReady:          true,
						Definition:       "hd",
						SourceQuality:    "1080p",
						UploadStatus:     "processed",
						ProcessingStatus: "succeeded",
					}, nil
				default:
					if n == 1 {
						return &YouTubeProcessing{
							Playable:         false,
							HDReady:          false,
							UploadStatus:     "uploaded",
							ProcessingStatus: "processing",
						}, nil
					}
					return &YouTubeProcessing{
						Playable:         true,
						HDReady:          false,
						Definition:       "sd",
						SourceQuality:    "1080p",
						UploadStatus:     "processed",
						ProcessingStatus: "processing",
					}, nil
				}
			}
			return &YouTubeProcessing{
				Playable:         true,
				HDReady:          true,
				Definition:       "hd",
				SourceQuality:    "720p",
				UploadStatus:     "processed",
				ProcessingStatus: "succeeded",
			}, nil
		}},
	})

	mgr.Start(ctx)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	j1, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/yt_first_01",
		TargetPlaylistID: "PL_01",
		HasPlaylist:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Also submit a download-only job; after_upload retention must NEVER delete it.
	jDLOnly, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/dl_only_01",
		UploadEnabled:    false,
		HasUploadEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// And a second YouTube job that must run BEFORE j1 finishes HD processing (non-blocking monitor).
	j2, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/yt_next_02",
	})
	if err != nil {
		t.Fatal(err)
	}

	<-firstMonitoring
	// While j1 is still waiting for HD in youtube_processing, j2 must start and even complete!
	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("expected FIFO worker to move to j2 without blocking on j1 YouTube HD monitoring")
	}

	waitForCondition(t, 5*time.Second, func() bool {
		g2, _ := h.store.GetJob(ctx, j2.ID)
		gDL, _ := h.store.GetJob(ctx, jDLOnly.ID)
		return g2.Status == db.JobStatusCompleted && gDL.Status == db.JobStatusCompleted
	}, "j2 and download-only job completed while j1 still in youtube_processing")

	// Verify after_upload deleted match.mp4 for j1 & j2, while keeping jDLOnly's match.mp4!
	g1Mid, _ := h.store.GetJob(ctx, j1.ID)
	if g1Mid.Status != db.JobStatusYouTubeProcessing || g1Mid.MP4State != db.ArtifactStateDeleted || g1Mid.PlaylistAdded || g1Mid.PlaylistError == "" {
		t.Fatalf("unexpected j1 state during youtube_processing: %+v", g1Mid)
	}
	gDL, _ := h.store.GetJob(ctx, jDLOnly.ID)
	if gDL.MP4State != db.ArtifactStateAvailable {
		t.Fatalf("expected download-only job MP4 preserved under after_upload mode, got %s", gDL.MP4State)
	}

	// Retry the failed insertion and verify the result is persisted.
	g1AfterFail, _ := h.store.GetJob(ctx, j1.ID)
	if g1AfterFail.PlaylistAdded || !strings.Contains(g1AfterFail.PlaylistError, "temporary playlist api error") {
		t.Fatalf("expected updated playlist error, got %+v", g1AfterFail)
	}
	if _, err := mgr.RetryAddToPlaylist(ctx, h.user.ID, j1.ID); err != nil {
		t.Fatalf("expected second RetryAddToPlaylist to succeed, got %v", err)
	}
	g1AfterPL, _ := h.store.GetJob(ctx, j1.ID)
	if !g1AfterPL.PlaylistAdded || g1AfterPL.PlaylistError != "" {
		t.Fatalf("expected playlist added and error cleared, got %+v", g1AfterPL)
	}

	// Allow HD completion for j1.
	close(allowHD)
	waitForCondition(t, 5*time.Second, func() bool {
		g1, _ := h.store.GetJob(ctx, j1.ID)
		return g1.Status == db.JobStatusCompleted
	}, "j1 completed after HD ready")

	g1Done, _ := h.store.GetJob(ctx, j1.ID)
	proc := ParseYouTubeProcessing(g1Done.YTProcessingJSON)
	if proc == nil || !proc.Playable || !proc.HDReady || proc.SourceQuality != "1080p" {
		t.Fatalf("unexpected final yt_processing_json: %+v", proc)
	}

	// Verify "days" retention sweeper cleans jDLOnly once clock advances past MP4RetentionDays.
	st, _ = h.store.GetUserSettings(ctx, h.user.ID)
	st.MP4RetentionMode = "days"
	st.MP4RetentionDays = 7
	if err := h.store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatal(err)
	}
	retentionStart := baseTime
	if gDL.CompletedAt != nil && gDL.CompletedAt.After(retentionStart) {
		retentionStart = *gDL.CompletedAt
	}
	currentClock.Store(retentionStart.UnixNano())
	sweepRes, err := mgr.SweepRetention(ctx)
	if err != nil || sweepRes.SweptJobs != 0 {
		t.Fatalf("expected 0 swept before 7 days elapsed, got %+v err=%v", sweepRes, err)
	}
	currentClock.Store(retentionStart.Add(8 * 24 * time.Hour).UnixNano())
	sweepRes, err = mgr.SweepRetention(ctx)
	if err != nil || sweepRes.SweptJobs != 1 {
		t.Fatalf("expected 1 swept after 8 days elapsed, got %+v err=%v", sweepRes, err)
	}
	gDLAfterSweep, _ := h.store.GetJob(ctx, jDLOnly.ID)
	if gDLAfterSweep.MP4State != db.ArtifactStateDeleted || gDLAfterSweep.MP4DeletedAt == nil || gDLAfterSweep.Status != db.JobStatusCompleted {
		t.Fatalf("expected download-only job MP4 swept and history row kept, got %+v", gDLAfterSweep)
	}
}

func TestManagerYouTubeAuthExpiredDuringUploadAndRecoveryMonitor(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, []byte("sealed"), time.Now(), "test"); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerConfig{
		Store:                 h.store,
		Sealer:                h.sealer,
		DataDir:               h.dataDir,
		JobsDir:               h.jobsDir,
		YouTubePollInterval:   15 * time.Millisecond,
		YouTubeMonitorTimeout: 2 * time.Second,
		FreeSpace:             func(string) (uint64, error) { return 50 << 30, nil },
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			return &svila.ResolvedVideo{
				VideoID:      "auth_exp_01",
				CanonicalURL: inputURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-23/a/modified_playlist.m3u8",
				MatchDate:    "2026-11-23",
			}, nil
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			_ = os.MkdirAll(filepath.Join(opts.JobDir, "segments"), 0o750)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "local.m3u8"), []byte("#EXTM3U\n#EXTINF:1,\nsegments/0.ts\n#EXT-X-ENDLIST\n"), 0o640)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "segments", "0.ts"), []byte("ts"), 0o640)
			return &hls.DownloadResult{DurationSeconds: 1, SegmentCount: 1}, nil
		}},
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			_ = os.WriteFile(opts.OutputPath, []byte("mp4-data"), 0o640)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 8}, nil
		}},
		Uploader: &fakeUploader{fn: func(ctx context.Context, job db.Job, settings db.UserSettings, mp4Path string, onProgress func(UploadMetrics)) (*UploadResult, error) {
			return nil, fmt.Errorf("refresh failed: %w", ErrYouTubeAuthExpired)
		}},
	})
	mgr.Start(ctx)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	j, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/auth_exp_01",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, j.ID)
		return g.Status == db.JobStatusReady
	}, "auth expired transitions job to ready keeping MP4 intact")

	got, _ := h.store.GetJob(ctx, j.ID)
	if got.MP4State != db.ArtifactStateAvailable || !strings.Contains(got.Message, "authorization expired") {
		t.Fatalf("unexpected ready state after auth expiry: %+v", got)
	}

	// Test startup recovery automatically resumes monitoring a youtube_processing job (including non-HD 480p completion).
	jYT, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:           h.user.ID,
		SourceURL:        "https://app.svila.ai/videos/rec_yt_sd",
		SvilaVideoID:     "rec_yt_sd",
		TargetPlaylistID: "PL_RECOVER",
		UploadEnabled:    true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateJobUploadComplete(ctx, jYT.ID, "ytv_sd_480", "https://www.youtube.com/watch?v=ytv_sd_480", false, "", "Checking…", "{}", "{}"); err != nil {
		t.Fatal(err)
	}

	mgr2 := NewManager(ManagerConfig{
		Store:                 h.store,
		Sealer:                h.sealer,
		DataDir:               h.dataDir,
		JobsDir:               h.jobsDir,
		YouTubePollInterval:   15 * time.Millisecond,
		YouTubeMonitorTimeout: 2 * time.Second,
		PlaylistAdder: &fakePlaylistAdder{fn: func(ctx context.Context, userID, playlistID, videoID string) error {
			if playlistID != "PL_RECOVER" || videoID != "ytv_sd_480" {
				t.Fatalf("unexpected recovered playlist insertion: playlist=%q video=%q", playlistID, videoID)
			}
			return nil
		}},
		StatusChecker: &fakeStatusChecker{fn: func(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error) {
			return &YouTubeProcessing{
				Playable:         true,
				HDReady:          false,
				Definition:       "sd",
				SourceQuality:    "480p",
				UploadStatus:     "processed",
				ProcessingStatus: "succeeded",
			}, nil
		}},
	})
	summary, err := mgr2.RecoverOnStartup(ctx)
	if err != nil || summary.ResumedYouTubeCount != 1 {
		t.Fatalf("RecoverOnStartup summary=%+v err=%v", summary, err)
	}
	mgr2.Start(ctx)
	t.Cleanup(func() { _ = mgr2.Stop(context.Background()) })

	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, jYT.ID)
		return g.Status == db.JobStatusCompleted && g.PlaylistAdded
	}, "recovered 480p youtube_processing job completes")
}

func TestManagerYouTubeMonitorTimeoutAndNotFoundLimit(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	var clockNs atomic.Int64
	base := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	clockNs.Store(base.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clockNs.Load()).UTC() }

	jTimeout, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        h.user.ID,
		SourceURL:     "https://app.svila.ai/videos/yt_timeout",
		SvilaVideoID:  "yt_timeout",
		UploadEnabled: true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateJobUploadComplete(ctx, jTimeout.ID, "ytv_to", "https://www.youtube.com/watch?v=ytv_to", false, "", "Checking…", "{}", "{}"); err != nil {
		t.Fatal(err)
	}

	jNotFound, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        h.user.ID,
		SourceURL:     "https://app.svila.ai/videos/yt_notfound",
		SvilaVideoID:  "yt_notfound",
		UploadEnabled: true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateJobUploadComplete(ctx, jNotFound.ID, "ytv_nf", "https://www.youtube.com/watch?v=ytv_nf", false, "", "Checking…", "{}", "{}"); err != nil {
		t.Fatal(err)
	}

	var toPolls atomic.Int32
	var nfPolls atomic.Int32
	mgr := NewManager(ManagerConfig{
		Store:                 h.store,
		Sealer:                h.sealer,
		DataDir:               h.dataDir,
		JobsDir:               h.jobsDir,
		YouTubePollInterval:   15 * time.Millisecond,
		YouTubeMonitorTimeout: 100 * time.Millisecond,
		Now:                   nowFn,
		StatusChecker: &fakeStatusChecker{fn: func(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error) {
			if videoID == "ytv_to" {
				if nfPolls.Load() >= 5 && toPolls.Add(1) >= 2 {
					clockNs.Store(base.Add(200 * time.Millisecond).UnixNano())
				}
				return &YouTubeProcessing{
					Playable:         true,
					HDReady:          false,
					Definition:       "sd",
					ProcessingStatus: "processing",
				}, nil
			}
			nfPolls.Add(1)
			return nil, ErrYouTubeVideoNotFound
		}},
	})
	if _, err := mgr.RecoverOnStartup(ctx); err != nil {
		t.Fatal(err)
	}
	mgr.Start(ctx)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	waitForCondition(t, 5*time.Second, func() bool {
		g1, _ := h.store.GetJob(ctx, jTimeout.ID)
		g2, _ := h.store.GetJob(ctx, jNotFound.ID)
		return g1.Status == db.JobStatusCompleted && g2.Status == db.JobStatusFailed
	}, "monitor timeout and not-found failure")

	g1, _ := h.store.GetJob(ctx, jTimeout.ID)
	proc := ParseYouTubeProcessing(g1.YTProcessingJSON)
	if proc == nil || !proc.TimedOut || !proc.Playable {
		t.Fatalf("expected TimedOut=true and Playable=true, got %+v", proc)
	}
	g2, _ := h.store.GetJob(ctx, jNotFound.ID)
	if !strings.Contains(g2.Message, "not found") {
		t.Fatalf("expected not found failure message, got %q", g2.Message)
	}
}

type fakeJobNotifier struct {
	mu            sync.Mutex
	downloadReady []db.Job
	jobFailed     []db.Job
	ytProgress    []ytNotifyCall
}

type ytNotifyCall struct {
	Job  db.Job
	Prev *YouTubeProcessing
	Cur  YouTubeProcessing
}

func (n *fakeJobNotifier) NotifyDownloadReady(_ context.Context, job db.Job) {
	n.mu.Lock()
	n.downloadReady = append(n.downloadReady, job)
	n.mu.Unlock()
}

func (n *fakeJobNotifier) NotifyJobFailed(_ context.Context, job db.Job) {
	n.mu.Lock()
	n.jobFailed = append(n.jobFailed, job)
	n.mu.Unlock()
}

func (n *fakeJobNotifier) NotifyYouTubeProgress(_ context.Context, job db.Job, prev *YouTubeProcessing, cur YouTubeProcessing) {
	n.mu.Lock()
	n.ytProgress = append(n.ytProgress, ytNotifyCall{Job: job, Prev: prev, Cur: cur})
	n.mu.Unlock()
}

func TestManagerJobNotifierHooks(t *testing.T) {
	h := newJobsHarness(t)
	ctx := context.Background()

	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, []byte("sealed"), time.Now(), "test"); err != nil {
		t.Fatal(err)
	}

	notifier := &fakeJobNotifier{}
	var freeBytes atomic.Uint64
	freeBytes.Store(50 << 30)

	mgr := NewManager(ManagerConfig{
		Store:                 h.store,
		Sealer:                h.sealer,
		DataDir:               h.dataDir,
		JobsDir:               h.jobsDir,
		Notifier:              notifier,
		YouTubePollInterval:   15 * time.Millisecond,
		YouTubeMonitorTimeout: 2 * time.Second,
		FreeSpace: func(string) (uint64, error) {
			return freeBytes.Load(), nil
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			parsed, _ := svila.ParseVideoURL(inputURL)
			return &svila.ResolvedVideo{
				VideoID:      parsed.VideoID,
				CanonicalURL: parsed.CanonicalURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-25/" + parsed.VideoID + "/modified_playlist.m3u8",
				MatchDate:    "2026-11-25",
			}, nil
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			if strings.Contains(opts.PlaylistURL, "missing_01") {
				return nil, &hls.MissingSegmentsError{
					Segments: []hls.MissingSegment{{Index: 1, Filename: "000001.ts", URL: "https://cdn/000001.ts", Error: "404"}},
				}
			}
			_ = os.MkdirAll(filepath.Join(opts.JobDir, "segments"), 0o750)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "local.m3u8"), []byte("#EXTM3U\n#EXTINF:1,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "segments", "000000.ts"), []byte("ts"), 0o640)
			return &hls.DownloadResult{DurationSeconds: 5, SegmentCount: 1}, nil
		}},
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			_ = os.WriteFile(opts.OutputPath, []byte("mp4-data"), 0o640)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 8}, nil
		}},
		Uploader: &fakeUploader{fn: func(ctx context.Context, job db.Job, settings db.UserSettings, mp4Path string, onProgress func(UploadMetrics)) (*UploadResult, error) {
			return &UploadResult{VideoID: "yt_" + job.SvilaVideoID, VideoURL: "https://www.youtube.com/watch?v=yt_" + job.SvilaVideoID}, nil
		}},
		StatusChecker: &fakeStatusChecker{fn: func(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error) {
			if strings.Contains(videoID, "yt_fail") {
				return &YouTubeProcessing{ProcessingStatus: "failed", FailureReason: "codec error"}, nil
			}
			return &YouTubeProcessing{Playable: true, HDReady: true, SourceQuality: "1080p", ProcessingStatus: "succeeded"}, nil
		}},
	})
	mgr.Start(ctx)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	// 1. Download-only job triggers NotifyDownloadReady.
	jDL, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/dl_notify_01",
		UploadEnabled:    false,
		HasUploadEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, jDL.ID)
		return g.Status == db.JobStatusCompleted
	}, "dl job completes")

	// 2. Missing segments failure triggers NotifyJobFailed.
	jMiss, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/missing_01",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, jMiss.ID)
		return g.Status == db.JobStatusFailed
	}, "missing job fails")

	// 3. Low disk failure triggers NotifyJobFailed.
	freeBytes.Store(1 << 30)
	jDisk, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/lowdisk_01",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g, _ := h.store.GetJob(ctx, jDisk.ID)
		return g.Status == db.JobStatusFailed
	}, "low disk job fails")
	freeBytes.Store(50 << 30)

	// 4. YouTube success triggers NotifyYouTubeProgress and YouTube failure triggers NotifyJobFailed only.
	jYT, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/yt_ok_01",
	})
	if err != nil {
		t.Fatal(err)
	}
	jYTFail, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL: "https://app.svila.ai/videos/yt_fail_01",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		g1, _ := h.store.GetJob(ctx, jYT.ID)
		g2, _ := h.store.GetJob(ctx, jYTFail.ID)
		return g1.Status == db.JobStatusCompleted && g2.Status == db.JobStatusFailed
	}, "yt jobs settle")

	// Stop drains notifyWG so all async notifications are guaranteed delivered before assertions.
	if err := mgr.Stop(ctx); err != nil {
		t.Fatalf("mgr.Stop: %v", err)
	}

	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	if len(notifier.downloadReady) != 1 || notifier.downloadReady[0].ID != jDL.ID {
		t.Fatalf("expected 1 NotifyDownloadReady for %s, got %+v", jDL.ID, notifier.downloadReady)
	}
	if len(notifier.jobFailed) != 3 {
		var ids []string
		for _, fj := range notifier.jobFailed {
			ids = append(ids, fj.SvilaVideoID+":"+fj.Status+":"+fj.Message)
		}
		t.Fatalf("expected 3 NotifyJobFailed calls (missing, lowdisk, yt_fail), got %d: %v", len(notifier.jobFailed), ids)
	}
	if len(notifier.ytProgress) != 1 || notifier.ytProgress[0].Job.ID != jYT.ID {
		t.Fatalf("expected 1 NotifyYouTubeProgress call for %s only, got %+v", jYT.ID, notifier.ytProgress)
	}
}

func TestWaitingSvilaMonitorAutoStartsCancelAndTimeout(t *testing.T) {
	ctx := context.Background()
	h := newJobsHarness(t)

	var resolveAttempts atomic.Int32
	var curNowMu sync.Mutex
	curNow := time.Now().UTC()
	nowFn := func() time.Time {
		curNowMu.Lock()
		defer curNowMu.Unlock()
		return curNow
	}

	notifier := &fakeJobNotifier{}
	var resumedIDs []string

	mgr := NewManager(ManagerConfig{
		Store:             h.store,
		Sealer:            h.sealer,
		DataDir:           h.dataDir,
		JobsDir:           h.jobsDir,
		SvilaPollInterval: 15 * time.Millisecond,
		SvilaWaitTimeout:  5 * time.Minute,
		Now:               nowFn,
		Notifier:          notifier,
		OnResumeSvilaWait: func(job db.Job) {
			resumedIDs = append(resumedIDs, job.ID)
		},
		Resolver: &fakeResolver{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			if strings.Contains(inputURL, "vid_wait_ok") {
				n := resolveAttempts.Add(1)
				if n == 1 {
					return nil, svila.ErrRecordingActive
				}
				if n == 2 {
					return nil, svila.ErrPlaylistNotReady
				}
				return &svila.ResolvedVideo{
					VideoID:      "vid_wait_ok",
					CanonicalURL: "https://app.svila.ai/videos/vid_wait_ok",
					PlaylistURL:  "https://cdn2.smartcourt.ai/club/2026-12-02/vid_wait_ok/modified_playlist.m3u8",
					MatchDate:    "2026-12-02",
					Metadata:     svila.MatchMetadata{VideoID: "vid_wait_ok", ClubName: "Padel Club", CourtName: "Court 1"},
				}, nil
			}
			return nil, svila.ErrPlaylistNotReady
		}},
		Downloader: &fakeDownloader{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			return &hls.DownloadResult{SegmentCount: 1, DurationSeconds: 60}, nil
		}},
		Remuxer: &fakeRemuxer{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			if err := os.WriteFile(opts.OutputPath, []byte("fake-mp4-data"), 0o640); err != nil {
				return nil, err
			}
			return &ffmpeg.RemuxResult{OutputBytes: 13}, nil
		}},
	})

	// Seed a waiting_svila job before startup to verify RecoverOnStartup resumes watching it.
	preWait, err := h.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        h.user.ID,
		SourceURL:     "https://app.svila.ai/videos/vid_wait_ok",
		SvilaVideoID:  "vid_wait_ok",
		UploadEnabled: false,
		WaitForSvila:  true,
	}, false)
	if err != nil {
		t.Fatalf("seed waiting job: %v", err)
	}

	recov, err := mgr.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	if recov.ResumedWaitingSvilaCount != 1 || len(resumedIDs) != 1 || resumedIDs[0] != preWait.ID {
		t.Fatalf("expected 1 resumed waiting_svila job, got %+v / %v", recov, resumedIDs)
	}

	mgr.Start(ctx)
	defer func() { _ = mgr.Stop(context.Background()) }()

	// Wait for the resumed job to poll (ACTIVE -> PlaylistNotReady -> Ready), transition to queued, download, and complete.
	waitForCondition(t, 5*time.Second, func() bool {
		g, err := h.store.GetJob(ctx, preWait.ID)
		return err == nil && g.Status == db.JobStatusCompleted
	}, "waiting_svila auto-transfer completes")

	if resolveAttempts.Load() < 3 {
		t.Fatalf("expected at least 3 Svila polls before readiness, got %d", resolveAttempts.Load())
	}

	// Cancel a waiting_svila job while polling.
	cancelJob, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/vid_wait_cancel",
		HasUploadEnabled: true,
		UploadEnabled:    false,
		WaitForSvila:     true,
	})
	if err != nil {
		t.Fatalf("Submit cancelJob: %v", err)
	}
	if cancelJob.Status != db.JobStatusWaitingSvila {
		t.Fatalf("expected waiting_svila, got %s", cancelJob.Status)
	}
	cancelled, err := mgr.Cancel(ctx, h.user.ID, cancelJob.ID)
	if err != nil || cancelled.Status != db.JobStatusCancelled {
		t.Fatalf("Cancel waiting_svila failed: job=%+v err=%v", cancelled, err)
	}

	// Timeout a waiting_svila job by advancing clock past SvilaWaitTimeout.
	timeoutJob, err := mgr.Submit(ctx, h.user.ID, CreateJobInput{
		URL:              "https://app.svila.ai/videos/vid_wait_timeout",
		HasUploadEnabled: true,
		UploadEnabled:    false,
		WaitForSvila:     true,
	})
	if err != nil {
		t.Fatalf("Submit timeoutJob: %v", err)
	}
	curNowMu.Lock()
	curNow = timeoutJob.CreatedAt.Add(10 * time.Minute)
	curNowMu.Unlock()

	waitForCondition(t, 5*time.Second, func() bool {
		g, err := h.store.GetJob(ctx, timeoutJob.ID)
		return err == nil && g.Status == db.JobStatusFailed
	}, "waiting_svila timeout fails")

	if err := mgr.Stop(ctx); err != nil {
		t.Fatalf("mgr.Stop: %v", err)
	}
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	if len(notifier.jobFailed) != 1 || notifier.jobFailed[0].ID != timeoutJob.ID {
		t.Fatalf("expected NotifyJobFailed for timed-out waiting job, got %+v", notifier.jobFailed)
	}
}

func TestEstimateAssemblyBytesUsesDownloadedSegments(t *testing.T) {
	jobDir := t.TempDir()
	segmentsDir := filepath.Join(jobDir, "segments")
	if err := os.MkdirAll(filepath.Join(segmentsDir, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"000000.ts": "first",
		"000001.ts": "second",
		"notes.txt": "ignored",
	} {
		if err := os.WriteFile(filepath.Join(segmentsDir, name), []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(segmentsDir, "nested", "000002.ts"), []byte("nested"), 0o640); err != nil {
		t.Fatal(err)
	}

	got, err := estimateAssemblyBytes(jobDir)
	if err != nil {
		t.Fatal(err)
	}
	if got != uint64(len("first")+len("second")) {
		t.Fatalf("estimateAssemblyBytes() = %d, want %d", got, len("first")+len("second"))
	}
	if _, err := os.Stat(filepath.Join(segmentsDir, "000000.ts")); err != nil {
		t.Fatalf("estimation removed a downloaded segment: %v", err)
	}
}

func TestCheckRequiredFreeDiskIncludesAssemblyEstimate(t *testing.T) {
	const segmentBytes = uint64(128 << 20)
	freeBytes := uint64(1<<30) + segmentBytes - 1
	err := CheckRequiredFreeDisk(func(string) (uint64, error) {
		return freeBytes, nil
	}, "/data", 1, segmentBytes)
	var lowDisk *LowDiskSpaceError
	if !errors.As(err, &lowDisk) {
		t.Fatalf("expected LowDiskSpaceError, got %v", err)
	}
	if lowDisk.RequiredBytes != (1<<30)+segmentBytes || lowDisk.AssemblyBytes != segmentBytes {
		t.Fatalf("unexpected required space: %+v", lowDisk)
	}
	if !strings.Contains(err.Error(), "assembly needs about") || !strings.Contains(err.Error(), "1 GiB reserve") {
		t.Fatalf("error should explain assembly estimate and reserve: %v", err)
	}

	freeBytes++
	if err := CheckRequiredFreeDisk(func(string) (uint64, error) {
		return freeBytes, nil
	}, "/data", 1, segmentBytes); err != nil {
		t.Fatalf("expected enough space at threshold, got %v", err)
	}
}

func TestDiskMonitorCancelsOnLowSpace(t *testing.T) {
	ctx, cancel, done := monitorFreeDisk(context.Background(), func(string) (uint64, error) {
		return 0, nil
	}, "/data", 1, time.Millisecond)
	defer func() {
		cancel(nil)
		<-done
	}()

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("disk monitor did not cancel its context")
	}
	var lowDisk *LowDiskSpaceError
	if !errors.As(context.Cause(ctx), &lowDisk) {
		t.Fatalf("expected low disk cancellation cause, got %v", context.Cause(ctx))
	}
}
