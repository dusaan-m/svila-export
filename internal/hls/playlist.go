package hls

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

var (
	ErrInvalidPlaylist = errors.New("not a valid HLS playlist")
	ErrUnsupportedPlaylist = errors.New("playlist uses an unsupported encrypted, byte-range, or variant format")
	ErrEmptyPlaylist = errors.New("HLS playlist does not contain any segments")
	ErrNothingToSkip = errors.New("all playlist segments are already available; retry the transfer instead")
	ErrNoAvailableSegments = errors.New("no downloaded segments are available on disk")
)

type Segment struct {
	Index    int
	Duration float64
	URL      string
	Filename string
}

type ParsedPlaylist struct {
	Segments          []Segment
	LocalPlaylistText string
	DurationSeconds   float64
}

type SkipMissingResult struct {
	LocalPlaylistPath        string
	SkippedSegments          []string
	RemainingSegments        int
	RemainingDurationSeconds float64
}

func ParseMediaPlaylist(playlistText, playlistURL string) (*ParsedPlaylist, error) {
	cleaned := strings.TrimPrefix(playlistText, "\uFEFF")
	lines := splitLines(cleaned)
	if len(lines) == 0 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "#EXTM3U") {
		return nil, ErrInvalidPlaylist
	}

	baseURL, err := url.Parse(strings.TrimSpace(playlistURL))
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return nil, fmt.Errorf("%w: invalid playlist URL", ErrInvalidPlaylist)
	}

	segments := make([]Segment, 0, len(lines)/2)
	localLines := make([]string, 0, len(lines))
	var pendingDuration float64
	var totalDuration float64

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if isUnsupportedDirective(trimmed) {
			return nil, ErrUnsupportedPlaylist
		}
		if strings.HasPrefix(trimmed, "#EXTINF:") {
			pendingDuration = parseExtInfDuration(trimmed)
			localLines = append(localLines, rawLine)
			continue
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			ref, parseErr := url.Parse(trimmed)
			if parseErr != nil {
				return nil, fmt.Errorf("%w: invalid segment URI %q: %v", ErrInvalidPlaylist, trimmed, parseErr)
			}
			resolved := baseURL.ResolveReference(ref).String()
			idx := len(segments)
			filename := fmt.Sprintf("%06d.ts", idx)
			segments = append(segments, Segment{
				Index:    idx,
				Duration: pendingDuration,
				URL:      resolved,
				Filename: filename,
			})
			localLines = append(localLines, "segments/"+filename)
			totalDuration += pendingDuration
			pendingDuration = 0
			continue
		}
		localLines = append(localLines, rawLine)
	}

	if len(segments) == 0 {
		return nil, ErrEmptyPlaylist
	}

	return &ParsedPlaylist{
		Segments:          segments,
		LocalPlaylistText: strings.Join(localLines, "\n"),
		DurationSeconds:   totalDuration,
	}, nil
}

func PlaylistDurationSeconds(playlistText string) float64 {
	var total float64
	for _, rawLine := range splitLines(strings.TrimPrefix(playlistText, "\uFEFF")) {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "#EXTINF:") {
			total += parseExtInfDuration(trimmed)
		}
	}
	return total
}

func PlaylistSegmentCount(playlistText string) int {
	count := 0
	for _, rawLine := range splitLines(strings.TrimPrefix(playlistText, "\uFEFF")) {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			count++
		}
	}
	return count
}

func FilterPlaylistForAvailableSegments(playlistText string, availableFiles []string) (string, []string) {
	available := make(map[string]struct{}, len(availableFiles))
	for _, name := range availableFiles {
		base := path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
		if base != "" && base != "." && base != "/" {
			available[base] = struct{}{}
		}
	}

	lines := splitLines(strings.TrimPrefix(playlistText, "\uFEFF"))
	filtered := make([]string, 0, len(lines))
	var skipped []string

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && strings.HasPrefix(trimmed, "segments/") {
			filename := path.Base(trimmed)
			if _, ok := available[filename]; !ok {
				skipped = append(skipped, filename)
				// Walk backward only up to the previous segment URI so an earlier #EXTINF is never removed.
				for i := len(filtered) - 1; i >= 0; i-- {
					cand := strings.TrimSpace(filtered[i])
					if strings.HasPrefix(cand, "#EXTINF:") {
						filtered = append(filtered[:i], filtered[i+1:]...)
						break
					}
					if cand != "" && !strings.HasPrefix(cand, "#") {
						break
					}
				}
				continue
			}
		}
		filtered = append(filtered, rawLine)
	}

	return strings.Join(filtered, "\n"), skipped
}

func SkipMissingOnDisk(jobDir string) (*SkipMissingResult, error) {
	localPlaylistPath := filepath.Join(jobDir, "local.m3u8")
	rawBytes, err := os.ReadFile(localPlaylistPath)
	if err != nil {
		return nil, fmt.Errorf("read local playlist %q: %w", localPlaylistPath, err)
	}

	segmentsDir := filepath.Join(jobDir, "segments")
	entries, err := os.ReadDir(segmentsDir)
	if err != nil {
		return nil, fmt.Errorf("read segments dir %q: %w", segmentsDir, err)
	}

	available := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ts") {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		available = append(available, entry.Name())
	}

	filteredText, skipped := FilterPlaylistForAvailableSegments(string(rawBytes), available)
	if len(skipped) == 0 {
		return nil, ErrNothingToSkip
	}

	remainingCount := PlaylistSegmentCount(filteredText)
	if remainingCount == 0 {
		return nil, ErrNoAvailableSegments
	}

	if err := atomicWriteFile(localPlaylistPath, []byte(filteredText), 0o640); err != nil {
		return nil, fmt.Errorf("write filtered local playlist: %w", err)
	}

	return &SkipMissingResult{
		LocalPlaylistPath:        localPlaylistPath,
		SkippedSegments:          skipped,
		RemainingSegments:        remainingCount,
		RemainingDurationSeconds: PlaylistDurationSeconds(filteredText),
	}, nil
}

func splitLines(s string) []string {
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return strings.Split(normalized, "\n")
}

func isUnsupportedDirective(trimmedLine string) bool {
	return strings.HasPrefix(trimmedLine, "#EXT-X-KEY:") ||
		strings.HasPrefix(trimmedLine, "#EXT-X-MAP:") ||
		strings.HasPrefix(trimmedLine, "#EXT-X-BYTERANGE:") ||
		strings.HasPrefix(trimmedLine, "#EXT-X-STREAM-INF:")
}

func parseExtInfDuration(trimmedLine string) float64 {
	rest := strings.TrimPrefix(trimmedLine, "#EXTINF:")
	if comma := strings.IndexByte(rest, ','); comma >= 0 {
		rest = rest[:comma]
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func atomicWriteFile(destPath string, data []byte, perm os.FileMode) error {
	tmpPath := destPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
