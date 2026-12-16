package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseMediaPlaylist(t *testing.T) {
	playlist := "\uFEFF#EXTM3U\r\n" +
		"#EXT-X-VERSION:3\r\n" +
		"#EXT-X-TARGETDURATION:4\r\n" +
		"#EXTINF:2.5,\r\n" +
		"a.ts\r\n" +
		"#EXT-X-DISCONTINUITY\r\n" +
		"#EXTINF:1.25,segment two\r\n" +
		"sub/b.ts?token=abc\r\n" +
		"#EXT-X-ENDLIST\r\n"

	parsed, err := ParseMediaPlaylist(playlist, "https://cdn.example.test/match/modified_playlist.m3u8")
	if err != nil {
		t.Fatalf("ParseMediaPlaylist failed: %v", err)
	}

	if parsed.DurationSeconds != 3.75 {
		t.Fatalf("got duration %v, want 3.75", parsed.DurationSeconds)
	}
	if len(parsed.Segments) != 2 {
		t.Fatalf("expected 2 segments, got %d", len(parsed.Segments))
	}
	wantSegs := []Segment{
		{Index: 0, Duration: 2.5, URL: "https://cdn.example.test/match/a.ts", Filename: "000000.ts"},
		{Index: 1, Duration: 1.25, URL: "https://cdn.example.test/match/sub/b.ts?token=abc", Filename: "000001.ts"},
	}
	if !reflect.DeepEqual(parsed.Segments, wantSegs) {
		t.Fatalf("got segments %+v, want %+v", parsed.Segments, wantSegs)
	}
	if !strings.Contains(parsed.LocalPlaylistText, "segments/000000.ts") ||
		!strings.Contains(parsed.LocalPlaylistText, "segments/000001.ts") ||
		!strings.Contains(parsed.LocalPlaylistText, "#EXT-X-DISCONTINUITY") ||
		!strings.Contains(parsed.LocalPlaylistText, "#EXT-X-ENDLIST") {
		t.Fatalf("unexpected local playlist text:\n%s", parsed.LocalPlaylistText)
	}
	if PlaylistDurationSeconds(parsed.LocalPlaylistText) != 3.75 || PlaylistSegmentCount(parsed.LocalPlaylistText) != 2 {
		t.Fatalf("duration/count helpers disagreed")
	}

	badCases := []struct {
		name string
		body string
		want error
	}{
		{name: "missing_extm3u", body: "#EXTINF:2.5,\na.ts\n", want: ErrInvalidPlaylist},
		{name: "empty_playlist", body: "#EXTM3U\n#EXT-X-ENDLIST\n", want: ErrEmptyPlaylist},
		{name: "ext_x_key", body: "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128\n#EXTINF:2,\na.ts\n", want: ErrUnsupportedPlaylist},
		{name: "ext_x_map", body: "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\na.ts\n", want: ErrUnsupportedPlaylist},
		{name: "ext_x_byterange", body: "#EXTM3U\n#EXT-X-BYTERANGE:100@0\n#EXTINF:2,\na.ts\n", want: ErrUnsupportedPlaylist},
		{name: "ext_x_stream_inf", body: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nhigh.m3u8\n", want: ErrUnsupportedPlaylist},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseMediaPlaylist(tc.body, "https://cdn.example.test/m.m3u8"); !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
		})
	}
}

func TestFilterAndSkipMissingOnDisk(t *testing.T) {
	localM3U8 := "#EXTM3U\n#EXTINF:2.5,\nsegments/000000.ts\n#EXTINF:1.4,\nsegments/000001.ts\n#EXTINF:3.0,\nsegments/000002.ts\n#EXT-X-ENDLIST\n"

	filtered, skipped := FilterPlaylistForAvailableSegments(localM3U8, []string{"000000.ts", "000002.ts"})
	if !reflect.DeepEqual(skipped, []string{"000001.ts"}) {
		t.Fatalf("got skipped=%v, want [000001.ts]", skipped)
	}
	if strings.Contains(filtered, "000001.ts") || strings.Contains(filtered, "#EXTINF:1.4") {
		t.Fatalf("filtered playlist still contains skipped segment/extinf:\n%s", filtered)
	}
	if PlaylistDurationSeconds(filtered) != 5.5 || PlaylistSegmentCount(filtered) != 2 {
		t.Fatalf("unexpected remaining duration/count in:\n%s", filtered)
	}

	t.Run("skip_missing_on_disk_ignores_part_and_empty", func(t *testing.T) {
		jobDir := t.TempDir()
		segDir := filepath.Join(jobDir, "segments")
		if err := os.MkdirAll(segDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobDir, "local.m3u8"), []byte(localM3U8), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(segDir, "000000.ts"), []byte("ok"), 0o640); err != nil {
			t.Fatal(err)
		}
		// 000001.ts is 0-byte, 000002.ts is only a .part file: both must be treated as unavailable.
		if err := os.WriteFile(filepath.Join(segDir, "000001.ts"), nil, 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(segDir, "000002.ts.part"), []byte("partial"), 0o640); err != nil {
			t.Fatal(err)
		}

		res, err := SkipMissingOnDisk(jobDir)
		if err != nil {
			t.Fatalf("SkipMissingOnDisk failed: %v", err)
		}
		if !reflect.DeepEqual(res.SkippedSegments, []string{"000001.ts", "000002.ts"}) {
			t.Fatalf("unexpected skipped: %v", res.SkippedSegments)
		}
		if res.RemainingSegments != 1 || res.RemainingDurationSeconds != 2.5 {
			t.Fatalf("unexpected remaining stats: %+v", res)
		}

		// Second call now sees all remaining segments present -> ErrNothingToSkip.
		if _, err := SkipMissingOnDisk(jobDir); !errors.Is(err, ErrNothingToSkip) {
			t.Fatalf("expected ErrNothingToSkip, got %v", err)
		}
	})

	t.Run("no_available_segments_error", func(t *testing.T) {
		jobDir := t.TempDir()
		segDir := filepath.Join(jobDir, "segments")
		if err := os.MkdirAll(segDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobDir, "local.m3u8"), []byte(localM3U8), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := SkipMissingOnDisk(jobDir); !errors.Is(err, ErrNoAvailableSegments) {
			t.Fatalf("expected ErrNoAvailableSegments, got %v", err)
		}
	})
}

func TestBandwidthLimiter(t *testing.T) {
	// Unlimited works immediately
	if err := NewBandwidthLimiter(0).Consume(context.Background(), 1_000_000); err != nil {
		t.Fatalf("unlimited Consume failed: %v", err)
	}

	// Chunk larger than burst (burst = 25% of 40_000 = 10_000 bytes) must succeed and pace.
	limiter := NewBandwidthLimiterBytesPerSec(40_000)
	start := time.Now()
	// Consume 10_000 (from initial burst) + 12_000 (needs ~300ms at 40_000 B/s)
	if err := limiter.Consume(context.Background(), 22_000); err != nil {
		t.Fatalf("chunked Consume failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 200*time.Millisecond {
		t.Fatalf("expected limiter to throttle >=200ms, took %v", elapsed)
	}

	// Context cancellation aborts wait promptly.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := limiter.Consume(ctx, 100_000); err == nil {
		t.Fatalf("expected context deadline error from Consume")
	}
}

func TestDownloaderHappyPathConcurrencyAndResume(t *testing.T) {
	const totalSegs = 20
	segData := make([][]byte, totalSegs)
	var playlistBuf bytes.Buffer
	playlistBuf.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
	for i := range totalSegs {
		segData[i] = bytes.Repeat([]byte{byte('A' + (i % 26))}, 1024+i*13)
		fmt.Fprintf(&playlistBuf, "#EXTINF:2.0,\nseg_%d.ts\n", i)
	}
	playlistBuf.WriteString("#EXT-X-ENDLIST\n")

	var active atomic.Int32
	var maxActive atomic.Int32
	var seg0Hits atomic.Int32
	var seg1Hits atomic.Int32
	var badReferer atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != SvilaReferer {
			badReferer.Store(true)
		}
		if r.URL.Path == "/match/modified_playlist.m3u8" {
			_, _ = w.Write(playlistBuf.Bytes())
			return
		}
		var idx int
		if _, err := fmt.Sscanf(r.URL.Path, "/match/seg_%d.ts", &idx); err == nil && idx >= 0 && idx < totalSegs {
			if idx == 0 {
				seg0Hits.Add(1)
			}
			if idx == 1 {
				seg1Hits.Add(1)
			}
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			_, _ = w.Write(segData[idx])
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	jobDir := t.TempDir()
	segDir := filepath.Join(jobDir, "segments")
	if err := os.MkdirAll(segDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "source.sha256"), []byte(sourceIdentity(srv.URL+"/match/modified_playlist.m3u8", playlistBuf.String())+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	// Pre-populate 000000.ts (non-empty -> resume skips fetch) and 000001.ts (0 bytes -> must fetch).
	if err := os.WriteFile(filepath.Join(segDir, "000000.ts"), segData[0], 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "000001.ts"), nil, 0o640); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var progressEvents []DownloadProgress
	dl := NewDownloader(srv.Client())
	res, err := dl.Download(context.Background(), DownloadOptions{
		JobDir:      jobDir,
		PlaylistURL: srv.URL + "/match/modified_playlist.m3u8",
		Concurrency: 5,
		MaxMbps:     0,
		OnProgress: func(p DownloadProgress) {
			mu.Lock()
			progressEvents = append(progressEvents, p)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	if badReferer.Load() {
		t.Fatalf("expected Referer %q on all requests", SvilaReferer)
	}
	if maxActive.Load() > 5 {
		t.Fatalf("concurrency exceeded cap 5: maxActive=%d", maxActive.Load())
	}
	if seg0Hits.Load() != 0 {
		t.Fatalf("expected non-empty existing 000000.ts to be skipped, got %d requests", seg0Hits.Load())
	}
	if seg1Hits.Load() != 1 {
		t.Fatalf("expected empty existing 000001.ts to be re-fetched once, got %d requests", seg1Hits.Load())
	}

	var expectedBytes int64
	for i := range totalSegs {
		expectedBytes += int64(len(segData[i]))
		got, readErr := os.ReadFile(filepath.Join(segDir, fmt.Sprintf("%06d.ts", i)))
		if readErr != nil {
			t.Fatalf("read segment %d: %v", i, readErr)
		}
		if !bytes.Equal(got, segData[i]) {
			t.Fatalf("segment %d content mismatch", i)
		}
	}
	if res.DownloadedBytes != expectedBytes || res.SegmentCount != totalSegs || res.DurationSeconds != 40 {
		t.Fatalf("unexpected DownloadResult: %+v (want bytes=%d)", res, expectedBytes)
	}
	if _, err := os.Stat(res.SourcePlaylistPath); err != nil {
		t.Fatalf("missing source.m3u8: %v", err)
	}
	if _, err := os.Stat(res.LocalPlaylistPath); err != nil {
		t.Fatalf("missing local.m3u8: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(progressEvents) == 0 || progressEvents[len(progressEvents)-1].Status != "complete" || progressEvents[len(progressEvents)-1].Percent != 100 {
		t.Fatalf("expected final complete 100%% progress snapshot, got %+v", progressEvents)
	}

	if err := CleanupSegments(res.SegmentsDir); err != nil {
		t.Fatalf("CleanupSegments failed: %v", err)
	}
	if _, err := os.Stat(res.SegmentsDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected segments dir removed, got err=%v", err)
	}
}

func TestDownloaderRetryChangedPlaylistDoesNotReuseSegments(t *testing.T) {
	oldPlaylist := "#EXTM3U\n#EXTINF:2,\nold.ts\n#EXTINF:2,\nmissing.ts\n#EXT-X-ENDLIST\n"
	newPlaylist := "#EXTM3U\n#EXTINF:2,\nnew.ts\n#EXTINF:2,\ncomplete.ts\n#EXT-X-ENDLIST\n"
	oldSegment := []byte("old segment")
	newSegment := []byte("new segment")
	completeSegment := []byte("completed segment")
	var useNewPlaylist atomic.Bool
	var oldHits atomic.Int32
	var newHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/m.m3u8":
			playlist := oldPlaylist
			if useNewPlaylist.Load() {
				playlist = newPlaylist
			}
			_, _ = w.Write([]byte(playlist))
		case "/old.ts":
			oldHits.Add(1)
			_, _ = w.Write(oldSegment)
		case "/missing.ts":
			w.WriteHeader(http.StatusNotFound)
		case "/new.ts":
			newHits.Add(1)
			_, _ = w.Write(newSegment)
		case "/complete.ts":
			_, _ = w.Write(completeSegment)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	jobDir := t.TempDir()
	dl := NewDownloader(srv.Client())
	opts := DownloadOptions{
		JobDir:         jobDir,
		PlaylistURL:    srv.URL + "/m.m3u8",
		Concurrency:    1,
		MaxAttempts:    1,
		RetryBaseDelay: time.Millisecond,
	}
	if _, err := dl.Download(context.Background(), opts); err == nil {
		t.Fatal("expected first download to report missing segment")
	}
	oldPath := filepath.Join(jobDir, "segments", "000000.ts")
	if got, err := os.ReadFile(oldPath); err != nil || !bytes.Equal(got, oldSegment) {
		t.Fatalf("expected partial segment to remain for safe resume, got %q, err=%v", got, err)
	}

	// Simulate an interrupted manifest update: source.m3u8 changed, local.m3u8 did not.
	if err := os.WriteFile(filepath.Join(jobDir, "source.m3u8"), []byte(newPlaylist), 0o640); err != nil {
		t.Fatal(err)
	}
	useNewPlaylist.Store(true)
	res, err := dl.Download(context.Background(), opts)
	if err != nil {
		t.Fatalf("retry with changed playlist failed: %v", err)
	}
	if oldHits.Load() != 1 || newHits.Load() != 1 {
		t.Fatalf("expected old/new segment requests once each, got old=%d new=%d", oldHits.Load(), newHits.Load())
	}
	for name, want := range map[string][]byte{
		"000000.ts": newSegment,
		"000001.ts": completeSegment,
	} {
		got, err := os.ReadFile(filepath.Join(res.SegmentsDir, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s contents = %q, err=%v; want %q", name, got, err, want)
		}
	}
}

func TestDownloaderRetryByteRollbackAndMissingSegments(t *testing.T) {
	segBytes := [][]byte{
		bytes.Repeat([]byte("0"), 2000),
		bytes.Repeat([]byte("1"), 2000), // transient 503 then truncated body then success
		bytes.Repeat([]byte("2"), 2000), // permanent 404
		bytes.Repeat([]byte("3"), 2000), // succeeds even though seg 2 fails
		bytes.Repeat([]byte("4"), 2000), // permanent 404
	}
	playlist := "#EXTM3U\n#EXTINF:2,\n0.ts\n#EXTINF:2,\n1.ts\n#EXTINF:2,\n2.ts\n#EXTINF:2,\n3.ts\n#EXTINF:2,\n4.ts\n#EXT-X-ENDLIST\n"

	var seg1Attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/m.m3u8":
			_, _ = w.Write([]byte(playlist))
		case "/0.ts":
			_, _ = w.Write(segBytes[0])
		case "/1.ts":
			n := seg1Attempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if n == 2 {
				// Lie about Content-Length and return short body so byte counter must roll back partial bytes.
				w.Header().Set("Content-Length", "2000")
				_, _ = w.Write(segBytes[1][:500])
				return
			}
			_, _ = w.Write(segBytes[1])
		case "/2.ts", "/4.ts":
			w.WriteHeader(http.StatusNotFound)
		case "/3.ts":
			time.Sleep(30 * time.Millisecond)
			_, _ = w.Write(segBytes[3])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	jobDir := t.TempDir()
	dl := NewDownloader(srv.Client())
	_, err := dl.Download(context.Background(), DownloadOptions{
		JobDir:         jobDir,
		PlaylistURL:    srv.URL + "/m.m3u8",
		Concurrency:    2,
		RetryBaseDelay: 5 * time.Millisecond,
	})
	var missingErr *MissingSegmentsError
	if !errors.As(err, &missingErr) {
		t.Fatalf("expected *MissingSegmentsError, got %v", err)
	}
	if len(missingErr.Segments) != 2 || missingErr.Segments[0].Index != 2 || missingErr.Segments[1].Index != 4 {
		t.Fatalf("expected sorted missing indices [2, 4], got %+v", missingErr.Segments)
	}
	// Verify remaining segments 0, 1, 3 are all completely downloaded on disk.
	for _, idx := range []int{0, 1, 3} {
		got, readErr := os.ReadFile(filepath.Join(jobDir, "segments", fmt.Sprintf("%06d.ts", idx)))
		if readErr != nil {
			t.Fatalf("expected segment %d on disk despite missing siblings: %v", idx, readErr)
		}
		if !bytes.Equal(got, segBytes[idx]) {
			t.Fatalf("segment %d bytes mismatch", idx)
		}
	}

	// Verify SkipMissingOnDisk recovers cleanly.
	skipRes, skipErr := SkipMissingOnDisk(jobDir)
	if skipErr != nil {
		t.Fatalf("SkipMissingOnDisk failed: %v", skipErr)
	}
	if !reflect.DeepEqual(skipRes.SkippedSegments, []string{"000002.ts", "000004.ts"}) || skipRes.RemainingSegments != 3 {
		t.Fatalf("unexpected SkipMissingOnDisk result: %+v", skipRes)
	}
}

func TestDownloaderRetryByteCountExact(t *testing.T) {
	segBody := bytes.Repeat([]byte("X"), 4096)
	playlist := "#EXTM3U\n#EXTINF:2,\n0.ts\n#EXT-X-ENDLIST\n"

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/m.m3u8" {
			_, _ = w.Write([]byte(playlist))
			return
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(len(segBody)))
			_, _ = w.Write(segBody[:1500])
			return
		}
		_, _ = w.Write(segBody)
	}))
	defer srv.Close()

	dl := NewDownloader(srv.Client())
	res, err := dl.Download(context.Background(), DownloadOptions{
		JobDir:         t.TempDir(),
		PlaylistURL:    srv.URL + "/m.m3u8",
		Concurrency:    1,
		RetryBaseDelay: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if res.DownloadedBytes != int64(len(segBody)) {
		t.Fatalf("got DownloadedBytes=%d, want %d (rollback failed)", res.DownloadedBytes, len(segBody))
	}
}

func TestDownloaderSegmentTimeoutAndTrickling(t *testing.T) {
	t.Run("stalled_headers_timeout", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/m.m3u8" {
				_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2,\nhang.ts\n#EXT-X-ENDLIST\n"))
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		dl := NewDownloader(srv.Client())
		_, err := dl.Download(context.Background(), DownloadOptions{
			JobDir:         t.TempDir(),
			PlaylistURL:    srv.URL + "/m.m3u8",
			SegmentTimeout: 90 * time.Millisecond,
			MaxAttempts:    1,
		})
		if !errors.Is(err, ErrSegmentTimeout) {
			t.Fatalf("expected ErrSegmentTimeout on stalled headers, got %v", err)
		}
	})

	t.Run("stalled_mid_body_timeout", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/m.m3u8" {
				_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2,\nstall.ts\n#EXT-X-ENDLIST\n"))
				return
			}
			w.Header().Set("Content-Length", "1024")
			_, _ = w.Write([]byte("partial-chunk"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		dl := NewDownloader(srv.Client())
		_, err := dl.Download(context.Background(), DownloadOptions{
			JobDir:         t.TempDir(),
			PlaylistURL:    srv.URL + "/m.m3u8",
			SegmentTimeout: 90 * time.Millisecond,
			MaxAttempts:    1,
		})
		if !errors.Is(err, ErrSegmentTimeout) {
			t.Fatalf("expected ErrSegmentTimeout on mid-body stall, got %v", err)
		}
	})

	t.Run("slow_healthy_trickling_stream_completes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/m.m3u8" {
				_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2,\ntrickle.ts\n#EXT-X-ENDLIST\n"))
				return
			}
			// Send 8 chunks spaced 35ms apart (~280ms total > 120ms SegmentTimeout).
			for i := range 8 {
				_, _ = fmt.Fprintf(w, "chunk-%d-", i)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(35 * time.Millisecond)
			}
		}))
		defer srv.Close()

		dl := NewDownloader(srv.Client())
		res, err := dl.Download(context.Background(), DownloadOptions{
			JobDir:         t.TempDir(),
			PlaylistURL:    srv.URL + "/m.m3u8",
			SegmentTimeout: 120 * time.Millisecond,
			MaxAttempts:    1,
		})
		if err != nil {
			t.Fatalf("slow healthy stream should complete without timeout, got err: %v", err)
		}
		if res.DownloadedBytes != 64 {
			t.Fatalf("unexpected downloaded bytes: %d", res.DownloadedBytes)
		}
	})
}

func TestDownloaderContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var started atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/m.m3u8" {
			var b strings.Builder
			b.WriteString("#EXTM3U\n")
			for i := range 20 {
				fmt.Fprintf(&b, "#EXTINF:1,\n%d.ts\n", i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
			return
		}
		if started.Add(1) == 2 {
			cancel()
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	dl := NewDownloader(srv.Client())
	_, err := dl.Download(ctx, DownloadOptions{
		JobDir:      t.TempDir(),
		PlaylistURL: srv.URL + "/m.m3u8",
		Concurrency: 2,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if started.Load() > 6 {
		t.Fatalf("expected cancellation to stop queuing remaining segments, started=%d", started.Load())
	}
}
