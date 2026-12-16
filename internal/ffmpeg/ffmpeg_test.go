package ffmpeg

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/hls"
)

func TestBuildProgressSnapshot(t *testing.T) {
	snap := BuildProgressSnapshot(map[string]string{
		"out_time_us": "30000000",
		"total_size":  "12000000",
		"fps":         "240",
		"speed":       " 6.0x",
		"bitrate":     "3200.0kbits/s",
		"progress":    "continue",
	}, 120, 5)

	if snap.Status != "assembling" {
		t.Fatalf("got status %q, want assembling", snap.Status)
	}
	if snap.Percent != 25 {
		t.Fatalf("got percent %v, want 25", snap.Percent)
	}
	if snap.ProcessedSeconds != 30 {
		t.Fatalf("got processed %v, want 30", snap.ProcessedSeconds)
	}
	if snap.OutputBytes != 12_000_000 {
		t.Fatalf("got outputBytes %d, want 12000000", snap.OutputBytes)
	}
	if snap.BytesPerSecond != 2_400_000 {
		t.Fatalf("got bytesPerSecond %v, want 2400000", snap.BytesPerSecond)
	}
	if snap.RemainingSeconds == nil || *snap.RemainingSeconds != 15 {
		t.Fatalf("got remaining %v, want 15", snap.RemainingSeconds)
	}
	if snap.SpeedMultiplier != 6 || snap.FPS != 240 || snap.Bitrate != "3200.0kbits/s" {
		t.Fatalf("unexpected fields: %+v", snap)
	}

	t.Run("end_and_na_and_negative_fallbacks", func(t *testing.T) {
		endSnap := BuildProgressSnapshot(map[string]string{
			"out_time_us": "-5000",
			"total_size":  "N/A",
			"bitrate":     "N/A",
			"speed":       "N/A",
			"progress":    "end",
		}, 60, 2)
		if endSnap.Status != "finalizing" || endSnap.Percent != 100 {
			t.Fatalf("expected finalizing 100%%, got %+v", endSnap)
		}
		if endSnap.ProcessedSeconds != 0 || endSnap.OutputBytes != 0 || endSnap.Bitrate != "" {
			t.Fatalf("unexpected fallback values: %+v", endSnap)
		}
	})

	t.Run("out_time_ms_and_out_time_fallback", func(t *testing.T) {
		msSnap := BuildProgressSnapshot(map[string]string{
			"out_time_ms": "15000000",
			"progress":    "continue",
		}, 30, 1)
		if msSnap.ProcessedSeconds != 15 || msSnap.Percent != 50 {
			t.Fatalf("unexpected out_time_ms parse: %+v", msSnap)
		}

		clockSnap := BuildProgressSnapshot(map[string]string{
			"out_time": "00:01:30.500000",
			"progress": "continue",
		}, 181, 3)
		if clockSnap.ProcessedSeconds != 90.5 || clockSnap.Percent != 50 {
			t.Fatalf("unexpected out_time parse: %+v", clockSnap)
		}
	})
}

func TestParseProgressStream(t *testing.T) {
	stream := strings.Join([]string{
		"frame=100\r",
		"fps=120.0\r",
		"total_size=4000000\r",
		"out_time_us=10000000\r",
		"speed=2.0x\r",
		"progress=continue\r",
		"frame=200",
		"total_size=8000000",
		"out_time_us=20000000",
		"speed=4.0x",
		"progress=end",
	}, "\n")

	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	tick := 0
	var got []Progress
	err := ParseProgressStream(strings.NewReader(stream), 20, base, func() time.Time {
		tick++
		return base.Add(time.Duration(tick) * time.Second)
	}, func(p Progress) {
		got = append(got, p)
	})
	if err != nil {
		t.Fatalf("ParseProgressStream failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 progress snapshots, got %d", len(got))
	}
	if got[0].Percent != 50 || got[0].Status != "assembling" {
		t.Fatalf("unexpected first snapshot: %+v", got[0])
	}
	if got[1].Percent != 100 || got[1].Status != "finalizing" {
		t.Fatalf("unexpected second snapshot: %+v", got[1])
	}
}

func TestValidateProbeOutput(t *testing.T) {
	tests := []struct {
		name     string
		probe    string
		expected float64
		wantErr  bool
	}{
		{
			name:     "valid video and duration within tolerance",
			probe:    `{"streams":[{"codec_type":"video"},{"codec_type":"audio"}],"format":{"duration":"101.5"}}`,
			expected: 100,
		},
		{
			name:     "reject audio only",
			probe:    `{"streams":[{"codec_type":"audio"}],"format":{"duration":"100"}}`,
			expected: 100,
			wantErr:  true,
		},
		{
			name:     "reject missing duration",
			probe:    `{"streams":[{"codec_type":"video"}],"format":{"duration":"N/A"}}`,
			expected: 100,
			wantErr:  true,
		},
		{
			name:     "reject implausible duration",
			probe:    `{"streams":[{"codec_type":"video"}],"format":{"duration":"80"}}`,
			expected: 100,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProbeOutput([]byte(tt.probe), tt.expected)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateProbeOutput() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func requireFFmpeg(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg binary not found in PATH")
	}
	return bin
}

func generateRealTSSegments(t *testing.T, dir string, count int) [][]byte {
	t.Helper()
	bin := requireFFmpeg(t)
	segments := make([][]byte, 0, count)
	for i := range count {
		outPath := filepath.Join(dir, fmt.Sprintf("gen_%d.ts", i))
		cmd := exec.Command(
			bin,
			"-y",
			"-hide_banner",
			"-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc=duration=1:size=160x120:rate=15",
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=1", 440+i*110),
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "64k",
			"-f", "mpegts",
			outPath,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("generate test TS segment %d failed (%v): %s", i, err, string(out))
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read generated segment %d: %v", i, err)
		}
		segments = append(segments, data)
	}
	return segments
}

func assertValidMP4File(t *testing.T, mp4Path string) {
	t.Helper()
	data, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatalf("read MP4 %q: %v", mp4Path, err)
	}
	if len(data) < 32 || !bytes.Contains(data[:64], []byte("ftyp")) {
		t.Fatalf("output %q does not contain MP4 ftyp header (size=%d)", mp4Path, len(data))
	}
	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		cmd := exec.Command(ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", mp4Path)
		out, probeErr := cmd.CombinedOutput()
		if probeErr != nil {
			t.Fatalf("ffprobe validation failed (%v): %s", probeErr, string(out))
		}
	}
}

func TestRunnerRemuxRealFFmpeg(t *testing.T) {
	ffmpegBin := requireFFmpeg(t)

	jobDir := t.TempDir()
	segDir := filepath.Join(jobDir, "segments")
	if err := os.MkdirAll(segDir, 0o750); err != nil {
		t.Fatal(err)
	}

	genDir := t.TempDir()
	tsData := generateRealTSSegments(t, genDir, 2)
	for i, b := range tsData {
		if err := os.WriteFile(filepath.Join(segDir, fmt.Sprintf("%06d.ts", i)), b, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	localM3U8 := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nsegments/000000.ts\n#EXTINF:1.0,\nsegments/000001.ts\n#EXT-X-ENDLIST\n"
	playlistPath := filepath.Join(jobDir, "local.m3u8")
	if err := os.WriteFile(playlistPath, []byte(localM3U8), 0o640); err != nil {
		t.Fatal(err)
	}

	outputPath := filepath.Join(jobDir, "match.mp4")
	var mu sync.Mutex
	var events []Progress

	runner := NewRunner(ffmpegBin)
	res, err := runner.Remux(context.Background(), RemuxOptions{
		PlaylistPath:    playlistPath,
		OutputPath:      outputPath,
		DurationSeconds: 2.0,
		OnProgress: func(p Progress) {
			mu.Lock()
			events = append(events, p)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Remux failed: %v", err)
	}
	if res.OutputBytes <= 0 {
		t.Fatalf("unexpected RemuxResult: %+v", res)
	}
	assertValidMP4File(t, outputPath)
	if _, err := os.Stat(segDir); err != nil {
		t.Fatalf("segments dir %q must be preserved for the worker to clean up: %v", segDir, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 || events[0].Status != "starting" || events[len(events)-1].Status != "complete" || events[len(events)-1].Percent != 100 {
		t.Fatalf("unexpected progress lifecycle: %+v", events)
	}
}

func TestRunnerErrorsAndCancellation(t *testing.T) {
	ffmpegBin := requireFFmpeg(t)

	t.Run("output_verification_failure_preserves_segments", func(t *testing.T) {
		jobDir := t.TempDir()
		genDir := t.TempDir()
		tsData := generateRealTSSegments(t, genDir, 1)
		segDir := filepath.Join(jobDir, "segments")
		if err := os.MkdirAll(segDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(segDir, "000000.ts"), tsData[0], 0o640); err != nil {
			t.Fatal(err)
		}
		playlistPath := filepath.Join(jobDir, "local.m3u8")
		if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640); err != nil {
			t.Fatal(err)
		}

		verifyErr := errors.New("invalid output")
		runner := NewRunner(ffmpegBin)
		runner.VerifyOutput = func(_ context.Context, _ string, duration float64) error {
			if duration != 1 {
				t.Fatalf("verifier received expected duration %v, want 1", duration)
			}
			return verifyErr
		}
		outputPath := filepath.Join(jobDir, "match.mp4")
		_, err := runner.Remux(context.Background(), RemuxOptions{
			PlaylistPath:    playlistPath,
			OutputPath:      outputPath,
			DurationSeconds: 1,
		})
		if !errors.Is(err, verifyErr) {
			t.Fatalf("expected verification error, got %v", err)
		}
		if _, statErr := os.Stat(outputPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("invalid output should be removed, got %v", statErr)
		}
		if _, statErr := os.Stat(segDir); statErr != nil {
			t.Fatalf("segments should remain after verification failure: %v", statErr)
		}
	})

	t.Run("missing_binary_path", func(t *testing.T) {
		runner := NewRunner("/nonexistent/ffmpeg-missing-bin")
		_, err := runner.Remux(context.Background(), RemuxOptions{
			PlaylistPath: filepath.Join(t.TempDir(), "local.m3u8"),
			OutputPath:   filepath.Join(t.TempDir(), "match.mp4"),
		})
		if err == nil || !strings.Contains(err.Error(), "not found") || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected binary not found error, got %v", err)
		}
	})

	t.Run("missing_binary_in_path", func(t *testing.T) {
		runner := NewRunner("definitely-missing-ffmpeg-binary-xyz")
		_, err := runner.Remux(context.Background(), RemuxOptions{
			PlaylistPath: filepath.Join(t.TempDir(), "local.m3u8"),
			OutputPath:   filepath.Join(t.TempDir(), "match.mp4"),
		})
		if err == nil || !strings.Contains(err.Error(), "not found") || !errors.Is(err, exec.ErrNotFound) {
			t.Fatalf("expected exec.ErrNotFound error, got %v", err)
		}
	})

	t.Run("bad_playlist_preserves_segments_and_cleans_partial_mp4", func(t *testing.T) {
		jobDir := t.TempDir()
		segDir := filepath.Join(jobDir, "segments")
		if err := os.MkdirAll(segDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(segDir, "000000.ts"), []byte("not-a-valid-mpegts"), 0o640); err != nil {
			t.Fatal(err)
		}
		playlistPath := filepath.Join(jobDir, "local.m3u8")
		if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:1.0,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		outputPath := filepath.Join(jobDir, "match.mp4")

		runner := NewRunner(ffmpegBin)
		_, err := runner.Remux(context.Background(), RemuxOptions{
			PlaylistPath: playlistPath,
			OutputPath:   outputPath,
		})
		if err == nil {
			t.Fatalf("expected error on corrupt input")
		}
		if _, statErr := os.Stat(segDir); statErr != nil {
			t.Fatalf("segments dir must NOT be deleted on FFmpeg failure: %v", statErr)
		}
		if _, statErr := os.Stat(outputPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("partial MP4 should be cleaned up on failure, got %v", statErr)
		}
	})

	t.Run("context_cancellation", func(t *testing.T) {
		jobDir := t.TempDir()
		genDir := t.TempDir()
		tsData := generateRealTSSegments(t, genDir, 1)
		segDir := filepath.Join(jobDir, "segments")
		if err := os.MkdirAll(segDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(segDir, "000000.ts"), tsData[0], 0o640); err != nil {
			t.Fatal(err)
		}
		playlistPath := filepath.Join(jobDir, "local.m3u8")
		if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:1.0,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		runner := NewRunner(ffmpegBin)
		_, err := runner.Remux(ctx, RemuxOptions{
			PlaylistPath: playlistPath,
			OutputPath:   filepath.Join(jobDir, "match.mp4"),
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestEndToEndMediaPipelineWithSkipMissing(t *testing.T) {
	ffmpegBin := requireFFmpeg(t)

	genDir := t.TempDir()
	tsSegs := generateRealTSSegments(t, genDir, 3)

	playlistBody := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n" +
		"#EXTINF:1.0,\nseg0.ts\n" +
		"#EXTINF:1.0,\nseg1.ts\n" +
		"#EXTINF:1.0,\nseg2.ts\n" +
		"#EXT-X-ENDLIST\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/match/modified_playlist.m3u8":
			_, _ = w.Write([]byte(playlistBody))
		case "/match/seg0.ts":
			_, _ = w.Write(tsSegs[0])
		case "/match/seg1.ts":
			w.WriteHeader(http.StatusNotFound) // Simulate 1 missing segment
		case "/match/seg2.ts":
			_, _ = w.Write(tsSegs[2])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	jobDir := t.TempDir()
	dl := hls.NewDownloader(srv.Client())
	_, err := dl.Download(context.Background(), hls.DownloadOptions{
		JobDir:         jobDir,
		PlaylistURL:    srv.URL + "/match/modified_playlist.m3u8",
		Concurrency:    2,
		RetryBaseDelay: 5 * time.Millisecond,
	})
	var missingErr *hls.MissingSegmentsError
	if !errors.As(err, &missingErr) {
		t.Fatalf("expected *hls.MissingSegmentsError, got %v", err)
	}
	if len(missingErr.Segments) != 1 || missingErr.Segments[0].Filename != "000001.ts" {
		t.Fatalf("unexpected missing segments: %+v", missingErr.Segments)
	}

	skipRes, err := hls.SkipMissingOnDisk(jobDir)
	if err != nil {
		t.Fatalf("SkipMissingOnDisk failed: %v", err)
	}
	if skipRes.RemainingSegments != 2 || skipRes.RemainingDurationSeconds != 2.0 {
		t.Fatalf("unexpected skip result: %+v", skipRes)
	}

	outputPath := filepath.Join(jobDir, "match.mp4")
	segDir := filepath.Join(jobDir, "segments")
	remuxRes, err := NewRunner(ffmpegBin).Remux(context.Background(), RemuxOptions{
		PlaylistPath:    skipRes.LocalPlaylistPath,
		OutputPath:      outputPath,
		DurationSeconds: skipRes.RemainingDurationSeconds,
	})
	if err != nil {
		t.Fatalf("Remux after skip-missing failed: %v", err)
	}
	if remuxRes.OutputBytes <= 0 {
		t.Fatalf("unexpected RemuxResult: %+v", remuxRes)
	}
	assertValidMP4File(t, outputPath)
	if _, statErr := os.Stat(segDir); statErr != nil {
		t.Fatalf("expected segments dir preserved for worker cleanup, got %v", statErr)
	}
}
