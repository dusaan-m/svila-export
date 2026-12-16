package ffmpeg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxStderrTailBytes = 8192

type Runner struct {
	FFmpegPath   string
	VerifyOutput func(context.Context, string, float64) error
	Now          func() time.Time
}

func NewRunner(ffmpegPath string) *Runner {
	bin := strings.TrimSpace(ffmpegPath)
	if bin == "" {
		bin = "ffmpeg"
	}
	return &Runner{
		FFmpegPath:   bin,
		VerifyOutput: VerifyMP4File,
		Now:          time.Now,
	}
}

type RemuxOptions struct {
	PlaylistPath    string
	OutputPath      string
	DurationSeconds float64
	OnProgress      func(Progress)
}

type RemuxResult struct {
	OutputPath     string
	OutputBytes    int64
	ElapsedSeconds float64
}

func (r *Runner) Remux(ctx context.Context, opts RemuxOptions) (*RemuxResult, error) {
	if strings.TrimSpace(opts.PlaylistPath) == "" {
		return nil, errors.New("playlist path is required")
	}
	if strings.TrimSpace(opts.OutputPath) == "" {
		return nil, errors.New("output path is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(opts.OutputPath), 0o750); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	bin := strings.TrimSpace(r.FFmpegPath)
	if bin == "" {
		bin = "ffmpeg"
	}

	args := []string{
		"-y",
		"-hide_banner",
		"-loglevel", "warning",
		"-nostats",
		"-progress", "pipe:1",
		"-i", opts.PlaylistPath,
		"-map", "0",
		"-c", "copy",
		"-bsf:a", "aac_adtstoasc",
		"-movflags", "+faststart",
		opts.OutputPath,
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return cmd.Process.Signal(syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open ffmpeg stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("open ffmpeg stderr pipe: %w", err)
	}

	if opts.OnProgress != nil {
		opts.OnProgress(Progress{
			Status:          "starting",
			Detail:          "Starting FFmpeg in stream-copy mode (no re-encoding)…",
			Percent:         0,
			DurationSeconds: opts.DurationSeconds,
		})
	}

	startedAt := nowFn()
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("ffmpeg executable %q not found: %w", bin, err)
		}
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}

	var (
		wg     sync.WaitGroup
		stderr tailBuffer
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&stderr, stderrPipe)
	}()

	progressErr := ParseProgressStream(stdoutPipe, opts.DurationSeconds, startedAt, nowFn, opts.OnProgress)

	wg.Wait()
	waitErr := cmd.Wait()

	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = os.Remove(opts.OutputPath)
		return nil, ctxErr
	}
	if waitErr != nil {
		_ = os.Remove(opts.OutputPath)
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("ffmpeg remux failed (%w): %s", waitErr, msg)
		}
		return nil, fmt.Errorf("ffmpeg remux failed: %w", waitErr)
	}
	if progressErr != nil {
		_ = os.Remove(opts.OutputPath)
		return nil, fmt.Errorf("parse ffmpeg progress: %w", progressErr)
	}

	info, err := os.Stat(opts.OutputPath)
	if err != nil {
		_ = os.Remove(opts.OutputPath)
		return nil, fmt.Errorf("verify output MP4: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		_ = os.Remove(opts.OutputPath)
		return nil, errors.New("ffmpeg produced an empty or invalid MP4 output")
	}
	verifyOutput := r.VerifyOutput
	if verifyOutput == nil {
		verifyOutput = VerifyMP4File
	}
	if err := verifyOutput(ctx, opts.OutputPath, opts.DurationSeconds); err != nil {
		_ = os.Remove(opts.OutputPath)
		return nil, fmt.Errorf("verify output MP4 with ffprobe: %w", err)
	}

	elapsed := nowFn().Sub(startedAt).Seconds()
	if elapsed < 0.001 {
		elapsed = 0.001
	}

	if opts.OnProgress != nil {
		zero := 0.0
		opts.OnProgress(Progress{
			Status:           "complete",
			Detail:           "Final MP4 verified and ready for upload.",
			Percent:          100,
			ProcessedSeconds: opts.DurationSeconds,
			DurationSeconds:  opts.DurationSeconds,
			OutputBytes:      info.Size(),
			BytesPerSecond:   float64(info.Size()) / elapsed,
			ElapsedSeconds:   elapsed,
			RemainingSeconds: &zero,
			SpeedMultiplier:  opts.DurationSeconds / elapsed,
			Bitrate:          formatEstimatedBitrate(info.Size(), opts.DurationSeconds),
		})
	}

	return &RemuxResult{
		OutputPath:     opts.OutputPath,
		OutputBytes:    info.Size(),
		ElapsedSeconds: elapsed,
	}, nil
}

type tailBuffer struct {
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > maxStderrTailBytes {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-maxStderrTailBytes:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	return string(t.buf)
}
