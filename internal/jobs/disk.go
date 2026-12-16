package jobs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
)

func StatfsFreeBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, errors.New("invalid filesystem block size")
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

func MeasureDiskUsage(dataDir, jobsDir string) DiskUsage {
	du := DiskUsage{DataDir: dataDir}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dataDir, &stat); err != nil {
		du.ErrorMessage = err.Error()
		return du
	}
	if stat.Bsize <= 0 {
		du.ErrorMessage = "invalid filesystem block size"
		return du
	}
	bsize := uint64(stat.Bsize)
	du.FreeBytes = stat.Bavail * bsize
	du.TotalBytes = stat.Blocks * bsize
	du.Available = true

	if strings.TrimSpace(jobsDir) == "" {
		return du
	}
	_ = filepath.WalkDir(jobsDir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		du.JobsBytes += uint64(info.Size())
		if d.Name() == "match.mp4" && info.Size() > 0 {
			du.LocalMP4Count++
		}
		return nil
	})
	return du
}

func CheckMinFreeDisk(freeFn func(string) (uint64, error), dataDir string, minGB int) error {
	return CheckRequiredFreeDisk(freeFn, dataDir, minGB, 0)
}

func CheckRequiredFreeDisk(freeFn func(string) (uint64, error), dataDir string, minGB int, assemblyBytes uint64) error {
	if minGB <= 0 && assemblyBytes == 0 {
		return nil
	}
	if freeFn == nil {
		freeFn = StatfsFreeBytes
	}
	freeBytes, err := freeFn(dataDir)
	if err != nil {
		return err
	}
	required := assemblyBytes
	if minGB > 0 {
		reserve := uint64(minGB) << 30
		if math.MaxUint64-required < reserve {
			required = math.MaxUint64
		} else {
			required += reserve
		}
	}
	if freeBytes < required {
		return &LowDiskSpaceError{
			FreeBytes:     freeBytes,
			RequiredBytes: required,
			AssemblyBytes: assemblyBytes,
			MinGB:         max(minGB, 0),
			DataDir:       dataDir,
		}
	}
	return nil
}

func estimateAssemblyBytes(jobDir string) (uint64, error) {
	segmentsDir := filepath.Join(jobDir, "segments")
	entries, err := os.ReadDir(segmentsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read segments for assembly estimate: %w", err)
	}
	var total uint64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ts") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, fmt.Errorf("inspect segment %s for assembly estimate: %w", entry.Name(), err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		size := uint64(info.Size())
		if math.MaxUint64-total < size {
			return 0, errors.New("segment sizes overflow assembly estimate")
		}
		total += size
	}
	return total, nil
}

func SafeJobDir(jobsDir, jobID string) (string, error) {
	id := strings.TrimSpace(jobID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return "", errors.New("invalid job ID")
	}
	cleanBase := filepath.Clean(jobsDir)
	joined := filepath.Join(cleanBase, id)
	rel, err := filepath.Rel(cleanBase, joined)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return "", errors.New("unsafe job directory path")
	}
	return joined, nil
}

func VerifyMP4(jobDir string) (string, int64, bool) {
	return verifyMP4With(jobDir, 0, func(path string, duration float64) error {
		return ffmpeg.VerifyMP4File(context.Background(), path, duration)
	})
}

func verifyMP4With(jobDir string, expectedDurationSeconds float64, verify func(path string, duration float64) error) (string, int64, bool) {
	mp4Path, size, ok := statMP4(jobDir)
	if !ok || verify == nil || verify(mp4Path, expectedDurationSeconds) != nil {
		return mp4Path, 0, false
	}
	return mp4Path, size, true
}

func statMP4(jobDir string) (string, int64, bool) {
	if strings.TrimSpace(jobDir) == "" {
		return "", 0, false
	}
	mp4Path := filepath.Join(jobDir, "match.mp4")
	info, err := os.Stat(mp4Path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return mp4Path, 0, false
	}
	return mp4Path, info.Size(), true
}

func AllLocalSegmentsPresent(jobDir string) bool {
	if strings.TrimSpace(jobDir) == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(jobDir, "local.m3u8"))
	if err != nil {
		return false
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n"), "\n")
	count := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(trimmed, "segments/") {
			return false
		}
		segName := strings.TrimPrefix(trimmed, "segments/")
		if segName == "" || strings.ContainsAny(segName, `/\`) || strings.Contains(segName, "..") {
			return false
		}
		info, statErr := os.Stat(filepath.Join(jobDir, "segments", segName))
		if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return false
		}
		count++
	}
	return count > 0 && hls.PlaylistSegmentCount(string(raw)) == count
}

func hasAnyDownloadedSegments(segmentsDir string) bool {
	entries, err := os.ReadDir(segmentsDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ts") {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return true
		}
	}
	return false
}
