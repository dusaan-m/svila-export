package hls

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	DefaultConcurrency    = 16
	MaxConcurrency        = 32
	DefaultSegmentTimeout = 30 * time.Second
	DefaultMaxAttempts    = 4
	DefaultRetryBaseDelay = 300 * time.Millisecond
	SvilaReferer          = "https://app.svila.ai/"
)

var ErrSegmentTimeout = errors.New("segment request timed out")

type MissingSegment struct {
	Index    int    `json:"index"`
	Filename string `json:"filename"`
	URL      string `json:"url"`
	Error    string `json:"error,omitempty"`
}

type MissingSegmentsError struct {
	Segments []MissingSegment
	FirstErr error
}

func (e *MissingSegmentsError) Error() string {
	if len(e.Segments) == 1 {
		if e.Segments[0].Error != "" {
			return e.Segments[0].Error
		}
		return fmt.Sprintf("segment %d failed to download", e.Segments[0].Index+1)
	}
	if e.FirstErr != nil {
		return fmt.Sprintf("%d segments could not be downloaded: %v", len(e.Segments), e.FirstErr)
	}
	return fmt.Sprintf("%d segments could not be downloaded", len(e.Segments))
}

func (e *MissingSegmentsError) Unwrap() error {
	return e.FirstErr
}

type DownloadProgress struct {
	Status             string   `json:"status,omitempty"`
	Detail             string   `json:"detail,omitempty"`
	Percent            float64  `json:"percent"`
	ProcessedSeconds   float64  `json:"processedSeconds"`
	DurationSeconds    float64  `json:"durationSeconds"`
	DownloadedBytes    int64    `json:"downloadedBytes"`
	BytesPerSecond     float64  `json:"bytesPerSecond"`
	ElapsedSeconds     float64  `json:"elapsedSeconds"`
	RemainingSeconds   *float64 `json:"remainingSeconds,omitempty"`
	ProcessedSegments  int      `json:"processedSegments"`
	SegmentCount       int      `json:"segmentCount"`
	SpeedMultiplier    float64  `json:"speedMultiplier"`
	Bitrate            string   `json:"bitrate,omitempty"`
	Concurrency        int      `json:"concurrency,omitempty"`
	BandwidthLimitMbps int      `json:"bandwidthLimitMbps,omitempty"`
}

type DownloadOptions struct {
	JobDir         string
	PlaylistURL    string
	Concurrency    int
	MaxMbps        int
	SegmentTimeout time.Duration
	MaxAttempts    int
	RetryBaseDelay time.Duration
	OnProgress     func(DownloadProgress)
}

type DownloadResult struct {
	SourcePlaylistPath string
	LocalPlaylistPath  string
	SegmentsDir        string
	DurationSeconds    float64
	SegmentCount       int
	DownloadedBytes    int64
}

type Downloader struct {
	httpClient *http.Client
	now        func() time.Time
}

func NewDownloader(httpClient *http.Client) *Downloader {
	if httpClient == nil {
		transport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		httpClient = &http.Client{Transport: transport}
	}
	return &Downloader{
		httpClient: httpClient,
		now:        time.Now,
	}
}

type speedSample struct {
	at    time.Time
	bytes int64
}

func (d *Downloader) Download(ctx context.Context, opts DownloadOptions) (*DownloadResult, error) {
	if strings.TrimSpace(opts.JobDir) == "" {
		return nil, errors.New("job directory is required")
	}
	if strings.TrimSpace(opts.PlaylistURL) == "" {
		return nil, errors.New("playlist URL is required")
	}

	timeout := opts.SegmentTimeout
	if timeout <= 0 {
		timeout = DefaultSegmentTimeout
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	retryBase := opts.RetryBaseDelay
	if retryBase <= 0 {
		retryBase = DefaultRetryBaseDelay
	}

	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	if concurrency > MaxConcurrency {
		concurrency = MaxConcurrency
	}

	segmentsDir := filepath.Join(opts.JobDir, "segments")
	if err := os.MkdirAll(segmentsDir, 0o750); err != nil {
		return nil, fmt.Errorf("create segments dir: %w", err)
	}

	emitSimple := func(status, detail string) {
		if opts.OnProgress == nil {
			return
		}
		opts.OnProgress(DownloadProgress{
			Status:             status,
			Detail:             detail,
			Concurrency:        concurrency,
			BandwidthLimitMbps: opts.MaxMbps,
		})
	}
	emitSimple("preparing", "Creating the local workspace and fetching the HLS playlist…")

	playlistText, err := d.fetchPlaylistText(ctx, opts.PlaylistURL, timeout)
	if err != nil {
		return nil, err
	}

	parsed, err := ParseMediaPlaylist(playlistText, opts.PlaylistURL)
	if err != nil {
		return nil, err
	}

	sourcePlaylistPath := filepath.Join(opts.JobDir, "source.m3u8")
	localPlaylistPath := filepath.Join(opts.JobDir, "local.m3u8")
	if err := prepareSegmentCache(opts.JobDir, segmentsDir, opts.PlaylistURL, playlistText); err != nil {
		return nil, fmt.Errorf("prepare segment cache: %w", err)
	}
	if err := atomicWriteFile(sourcePlaylistPath, []byte(playlistText), 0o640); err != nil {
		return nil, fmt.Errorf("write source.m3u8: %w", err)
	}
	if err := atomicWriteFile(localPlaylistPath, []byte(parsed.LocalPlaylistText), 0o640); err != nil {
		return nil, fmt.Errorf("write local.m3u8: %w", err)
	}

	segmentCount := len(parsed.Segments)
	if concurrency > segmentCount {
		concurrency = segmentCount
	}
	limiter := NewBandwidthLimiter(opts.MaxMbps)
	startedAt := d.now()

	var (
		stateMu           sync.Mutex
		emitMu            sync.Mutex
		downloadedBytes   int64
		completedSegments int
		completedDuration float64
		recentSamples     []speedSample
		lastEmitAt        time.Time
		missing           []MissingSegment
		firstSegErr       error
	)

	emitProgress := func(force bool, status string) {
		if opts.OnProgress == nil {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()

		now := d.now()
		stateMu.Lock()
		if !force && !lastEmitAt.IsZero() && now.Sub(lastEmitAt) < 250*time.Millisecond {
			stateMu.Unlock()
			return
		}
		lastEmitAt = now
		dlBytes := downloadedBytes
		compSegs := completedSegments
		compDur := completedDuration

		recentSamples = append(recentSamples, speedSample{at: now, bytes: dlBytes})
		for len(recentSamples) > 2 && now.Sub(recentSamples[0].at) > 5*time.Second {
			recentSamples = recentSamples[1:]
		}
		oldest := recentSamples[0]
		stateMu.Unlock()

		elapsedSec := now.Sub(startedAt).Seconds()
		if elapsedSec < 0.001 {
			elapsedSec = 0.001
		}
		sampleSec := now.Sub(oldest.at).Seconds()
		if sampleSec < 0.001 {
			sampleSec = 0.001
		}
		bytesPerSec := float64(dlBytes-oldest.bytes) / sampleSec
		if bytesPerSec < 0 {
			bytesPerSec = 0
		}

		var percent float64
		if parsed.DurationSeconds > 0 {
			percent = math.Min(100, math.Round((compDur/parsed.DurationSeconds)*1000)/10)
		} else if segmentCount > 0 {
			percent = math.Round((float64(compSegs)/float64(segmentCount))*1000) / 10
		}

		var remPtr *float64
		if status == "complete" {
			z := 0.0
			remPtr = &z
			percent = 100
		} else if compDur > 0 && parsed.DurationSeconds > compDur {
			rem := math.Max(0, elapsedSec*(parsed.DurationSeconds/compDur-1))
			remPtr = &rem
		}

		var bitrate string
		if compDur > 0 {
			bitrate = fmt.Sprintf("%dkbits/s", int(math.Round(float64(dlBytes)*8/compDur/1000)))
		}

		detail := fmt.Sprintf("Downloading HLS segments in parallel (%d of %d complete)…", compSegs, segmentCount)
		if status == "complete" {
			detail = fmt.Sprintf("All %d segments are safely stored on disk.", segmentCount)
		}

		opts.OnProgress(DownloadProgress{
			Status:             status,
			Detail:             detail,
			Percent:            percent,
			ProcessedSeconds:   compDur,
			DurationSeconds:    parsed.DurationSeconds,
			DownloadedBytes:    dlBytes,
			BytesPerSecond:     bytesPerSec,
			ElapsedSeconds:     elapsedSec,
			RemainingSeconds:   remPtr,
			ProcessedSegments:  compSegs,
			SegmentCount:       segmentCount,
			SpeedMultiplier:    compDur / elapsedSec,
			Bitrate:            bitrate,
			Concurrency:        concurrency,
			BandwidthLimitMbps: opts.MaxMbps,
		})
	}

	emitProgress(true, "downloading")

	// Intentionally use a bare errgroup.Group (not errgroup.WithContext) so a failing
	// segment does not cancel sibling downloads; all available segments finish first.
	var eg errgroup.Group
	eg.SetLimit(concurrency)

	for _, seg := range parsed.Segments {
		if ctx.Err() != nil {
			break
		}
		eg.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			err := d.downloadSegment(
				ctx,
				seg,
				segmentsDir,
				limiter,
				timeout,
				maxAttempts,
				retryBase,
				func(delta int64) {
					stateMu.Lock()
					downloadedBytes += delta
					if downloadedBytes < 0 {
						downloadedBytes = 0
					}
					stateMu.Unlock()
					emitProgress(false, "downloading")
				},
			)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				stateMu.Lock()
				if firstSegErr == nil {
					firstSegErr = err
				}
				missing = append(missing, MissingSegment{
					Index:    seg.Index,
					Filename: seg.Filename,
					URL:      seg.URL,
					Error:    err.Error(),
				})
				stateMu.Unlock()
				return nil
			}

			stateMu.Lock()
			completedSegments++
			completedDuration += seg.Duration
			stateMu.Unlock()
			emitProgress(true, "downloading")
			return nil
		})
	}

	_ = eg.Wait()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if len(missing) > 0 {
		sort.Slice(missing, func(i, j int) bool {
			return missing[i].Index < missing[j].Index
		})
		return nil, &MissingSegmentsError{
			Segments: missing,
			FirstErr: firstSegErr,
		}
	}

	emitProgress(true, "complete")

	stateMu.Lock()
	totalBytes := downloadedBytes
	stateMu.Unlock()

	return &DownloadResult{
		SourcePlaylistPath: sourcePlaylistPath,
		LocalPlaylistPath:  localPlaylistPath,
		SegmentsDir:        segmentsDir,
		DurationSeconds:    parsed.DurationSeconds,
		SegmentCount:       segmentCount,
		DownloadedBytes:    totalBytes,
	}, nil
}

func prepareSegmentCache(jobDir, segmentsDir, playlistURL, playlistText string) error {
	identityPath := filepath.Join(jobDir, "source.sha256")
	identity := sourceIdentity(playlistURL, playlistText)

	previousIdentity, err := os.ReadFile(identityPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read source identity: %w", err)
	}
	if err != nil || strings.TrimSpace(string(previousIdentity)) != identity {
		if err := os.RemoveAll(segmentsDir); err != nil {
			return fmt.Errorf("remove stale segments: %w", err)
		}
		if err := os.MkdirAll(segmentsDir, 0o750); err != nil {
			return fmt.Errorf("recreate segments dir: %w", err)
		}
	}
	if err := atomicWriteFile(identityPath, []byte(identity+"\n"), 0o640); err != nil {
		return fmt.Errorf("write source identity: %w", err)
	}
	return nil
}

func sourceIdentity(playlistURL, playlistText string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(playlistURL+"\x00"+playlistText)))
}

func CleanupSegments(segmentDir string) error {
	if strings.TrimSpace(segmentDir) == "" {
		return nil
	}
	return os.RemoveAll(segmentDir)
}

func (d *Downloader) fetchPlaylistText(ctx context.Context, playlistURL string, timeout time.Duration) (string, error) {
	reqCtx, cancel := context.WithTimeoutCause(ctx, timeout, ErrSegmentTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, playlistURL, nil)
	if err != nil {
		return "", fmt.Errorf("build playlist request: %w", err)
	}
	req.Header.Set("Referer", SvilaReferer)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(context.Cause(reqCtx), ErrSegmentTimeout) {
			return "", fmt.Errorf("playlist fetch timed out: %w", ErrSegmentTimeout)
		}
		return "", fmt.Errorf("playlist download failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("playlist download failed (HTTP %d)", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(context.Cause(reqCtx), ErrSegmentTimeout) {
			return "", fmt.Errorf("playlist read timed out: %w", ErrSegmentTimeout)
		}
		return "", fmt.Errorf("read playlist body: %w", err)
	}
	return string(body), nil
}

func (d *Downloader) downloadSegment(
	ctx context.Context,
	seg Segment,
	segmentsDir string,
	limiter *BandwidthLimiter,
	timeout time.Duration,
	maxAttempts int,
	retryBase time.Duration,
	onDeltaBytes func(int64),
) error {
	destPath := filepath.Join(segmentsDir, seg.Filename)
	if info, err := os.Stat(destPath); err == nil {
		if info.Mode().IsRegular() && info.Size() > 0 {
			onDeltaBytes(info.Size())
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmpPath := destPath + ".part"
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = os.Remove(tmpPath)

		attemptBytes, err := d.downloadSegmentAttempt(ctx, seg, destPath, tmpPath, limiter, timeout, onDeltaBytes)
		if err == nil {
			return nil
		}
		lastErr = err
		if attemptBytes > 0 {
			onDeltaBytes(-attemptBytes)
		}
		_ = os.Remove(tmpPath)

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt < maxAttempts {
			backoff := time.Duration(float64(retryBase) * math.Pow(2, float64(attempt-1)))
			jitter := time.Duration(rand.Float64() * float64(retryBase) * 0.8)
			timer := time.NewTimer(backoff + jitter)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("segment %d failed to download", seg.Index+1)
	}
	return lastErr
}

func (d *Downloader) downloadSegmentAttempt(
	ctx context.Context,
	seg Segment,
	destPath string,
	tmpPath string,
	limiter *BandwidthLimiter,
	timeout time.Duration,
	onDeltaBytes func(int64),
) (int64, error) {
	attemptCtx, attemptCancel := context.WithCancelCause(ctx)
	defer attemptCancel(nil)

	watchdog := time.AfterFunc(timeout, func() {
		attemptCancel(ErrSegmentTimeout)
	})
	defer watchdog.Stop()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, seg.URL, nil)
	if err != nil {
		return 0, fmt.Errorf("build segment %d request: %w", seg.Index+1, err)
	}
	req.Header.Set("Referer", SvilaReferer)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if errors.Is(context.Cause(attemptCtx), ErrSegmentTimeout) {
			return 0, fmt.Errorf("segment %d headers timed out: %w", seg.Index+1, ErrSegmentTimeout)
		}
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("segment %d returned HTTP %d", seg.Index+1, resp.StatusCode)
	}

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return 0, fmt.Errorf("open temp segment %d: %w", seg.Index+1, err)
	}
	fileClosed := false
	defer func() {
		if !fileClosed {
			_ = f.Close()
		}
	}()

	buf := make([]byte, 32*1024)
	var attemptBytes int64

	for {
		watchdog.Reset(timeout)
		n, readErr := resp.Body.Read(buf)
		watchdog.Stop()

		if n > 0 {
			if cause := context.Cause(attemptCtx); cause != nil {
				if ctx.Err() != nil {
					return attemptBytes, ctx.Err()
				}
				if errors.Is(cause, ErrSegmentTimeout) {
					return attemptBytes, fmt.Errorf("segment %d read timed out: %w", seg.Index+1, ErrSegmentTimeout)
				}
				return attemptBytes, cause
			}

			if err := writeAll(f, buf[:n]); err != nil {
				return attemptBytes, fmt.Errorf("write segment %d: %w", seg.Index+1, err)
			}
			attemptBytes += int64(n)
			onDeltaBytes(int64(n))

			if err := limiter.Consume(ctx, n); err != nil {
				return attemptBytes, err
			}
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return attemptBytes, ctx.Err()
			}
			if errors.Is(context.Cause(attemptCtx), ErrSegmentTimeout) {
				return attemptBytes, fmt.Errorf("segment %d read timed out: %w", seg.Index+1, ErrSegmentTimeout)
			}
			return attemptBytes, fmt.Errorf("read segment %d: %w", seg.Index+1, readErr)
		}
	}

	if attemptBytes == 0 {
		return 0, fmt.Errorf("segment %d returned empty body", seg.Index+1)
	}
	if resp.ContentLength > 0 && attemptBytes != resp.ContentLength {
		return attemptBytes, fmt.Errorf("segment %d was incomplete (%d of %d bytes)", seg.Index+1, attemptBytes, resp.ContentLength)
	}

	if err := f.Sync(); err != nil {
		return attemptBytes, fmt.Errorf("sync segment %d: %w", seg.Index+1, err)
	}
	if err := f.Close(); err != nil {
		fileClosed = true
		return attemptBytes, fmt.Errorf("close segment %d: %w", seg.Index+1, err)
	}
	fileClosed = true

	if err := os.Rename(tmpPath, destPath); err != nil {
		return attemptBytes, fmt.Errorf("rename segment %d: %w", seg.Index+1, err)
	}
	return attemptBytes, nil
}

func writeAll(f *os.File, p []byte) error {
	for len(p) > 0 {
		n, err := f.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
