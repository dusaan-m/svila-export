package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/svila"
)

var (
	ErrInvalidURL           = errors.New("invalid Svila video URL")
	ErrInvalidPrivacy       = errors.New("privacy must be private, unlisted, or public")
	ErrInvalidTitle         = errors.New("title is required and must be 200 characters or fewer")
	ErrInvalidDescription   = errors.New("description must be 5000 characters or fewer")
	ErrNotEditable          = errors.New("job details can no longer be edited after upload begins")
	ErrInvalidTransition    = errors.New("job cannot perform this action in its current state")
	ErrJobActive            = errors.New("cannot delete an active transfer; cancel it first")
	ErrMP4NotAvailable      = errors.New("local MP4 file is not available on disk")
	ErrNothingToSkip        = errors.New("all playlist segments are already downloaded; retry instead")
	ErrNoAvailableSegments  = errors.New("no downloaded segments are available to assemble")
	ErrMissingSvilaCreds    = errors.New("svila credentials are not configured; add your Svila email and password in Settings")
	ErrYouTubeNotConnected  = errors.New("YouTube account is not connected; connect YouTube in Settings")
	ErrYouTubeAuthExpired   = errors.New("YouTube authorization expired or was revoked; reconnect YouTube in Settings")
	ErrYouTubeVideoNotFound = errors.New("video was not found on YouTube")
)

type LowDiskSpaceError struct {
	FreeBytes     uint64
	RequiredBytes uint64
	AssemblyBytes uint64
	MinGB         int
	DataDir       string
}

func (e *LowDiskSpaceError) Error() string {
	freeGiB := float64(e.FreeBytes) / float64(1<<30)
	if e.AssemblyBytes > 0 {
		assemblyGiB := float64(e.AssemblyBytes) / float64(1<<30)
		return fmt.Sprintf("low disk space on %s: %.2f GiB free, but assembly needs about %.2f GiB plus the %d GiB reserve — free space or lower the guard in Settings",
			e.DataDir, freeGiB, assemblyGiB, e.MinGB)
	}
	return fmt.Sprintf("low disk space on %s: %.2f GiB free, but minimum guard requires %d GiB — free space or lower the guard in Settings",
		e.DataDir, freeGiB, e.MinGB)
}

type DuplicateError struct {
	Active   bool
	Existing db.Job
}

func (e *DuplicateError) Error() string {
	if e.Active {
		return fmt.Sprintf("video %s already has an active transfer", e.Existing.SvilaVideoID)
	}
	return fmt.Sprintf("video %s has already been transferred", e.Existing.SvilaVideoID)
}

type VideoResolver interface {
	ResolveVideo(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error)
}

type HLSDownloader interface {
	Download(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error)
}

type MediaRemuxer interface {
	Remux(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error)
}

type UploadResult struct {
	VideoID       string
	VideoURL      string
	PlaylistAdded bool
	PlaylistError string
}

type YouTubeUploader interface {
	Upload(ctx context.Context, job db.Job, settings db.UserSettings, mp4Path string, onProgress func(UploadMetrics)) (*UploadResult, error)
}

type YouTubePlaylistAdder interface {
	AddVideoToPlaylist(ctx context.Context, userID, playlistID, videoID string) error
}

type YouTubeStatusChecker interface {
	CheckVideoProcessing(ctx context.Context, userID, videoID string) (*YouTubeProcessing, error)
}

type JobNotifier interface {
	NotifyDownloadReady(ctx context.Context, job db.Job)
	NotifyJobFailed(ctx context.Context, job db.Job)
	NotifyYouTubeProgress(ctx context.Context, job db.Job, prev *YouTubeProcessing, cur YouTubeProcessing)
}

type YouTubeProcessing struct {
	Playable                 bool       `json:"playable"`
	HDReady                  bool       `json:"hdReady"`
	Definition               string     `json:"definition,omitempty"`
	SourceQuality            string     `json:"sourceQuality,omitempty"`
	UploadStatus             string     `json:"uploadStatus,omitempty"`
	ProcessingStatus         string     `json:"processingStatus,omitempty"`
	FailureReason            string     `json:"failureReason,omitempty"`
	ProcessingPartsTotal     uint64     `json:"processingPartsTotal,omitempty"`
	ProcessingPartsProcessed uint64     `json:"processingPartsProcessed,omitempty"`
	TimeLeftMs               uint64     `json:"timeLeftMs,omitempty"`
	CheckedAt                *time.Time `json:"checkedAt,omitempty"`
	PlayableAt               *time.Time `json:"playableAt,omitempty"`
	HDReadyAt                *time.Time `json:"hdReadyAt,omitempty"`
	TimedOut                 bool       `json:"timedOut,omitempty"`
}

func ParseYouTubeProcessing(raw string) *YouTubeProcessing {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var p YouTubeProcessing
	if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
		return nil
	}
	return &p
}

func MarshalYouTubeProcessing(p YouTubeProcessing) string {
	b, err := json.Marshal(p)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func IsNonHDSource(sourceQuality string) bool {
	s := strings.TrimSpace(strings.ToLower(sourceQuality))
	if s == "" || s == "4k" || s == "uhd" || s == "hd" {
		return false
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "p"), "i")
	height, err := strconv.Atoi(s)
	if err != nil || height <= 0 {
		return false
	}
	return height < 720
}

type SweepResult struct {
	SweptJobs  int
	FreedBytes int64
	Errors     int
}

type DownloadMetrics = hls.DownloadProgress

type AssemblyMetrics = ffmpeg.Progress

type UploadMetrics struct {
	Status           string   `json:"status,omitempty"`
	Detail           string   `json:"detail,omitempty"`
	Percent          float64  `json:"percent"`
	UploadedBytes    int64    `json:"uploadedBytes"`
	TotalBytes       int64    `json:"totalBytes"`
	BytesPerSecond   float64  `json:"bytesPerSecond"`
	ElapsedSeconds   float64  `json:"elapsedSeconds"`
	RemainingSeconds *float64 `json:"remainingSeconds,omitempty"`
}

type JobProgress struct {
	Stage    string           `json:"stage,omitempty"`
	Detail   string           `json:"detail,omitempty"`
	Download *DownloadMetrics `json:"download,omitempty"`
	Assembly *AssemblyMetrics `json:"assembly,omitempty"`
	Upload   *UploadMetrics   `json:"upload,omitempty"`
}

func ParseProgressJSON(raw string) JobProgress {
	if raw == "" || raw == "{}" {
		return JobProgress{}
	}
	var p JobProgress
	_ = json.Unmarshal([]byte(raw), &p)
	return p
}

func MarshalProgressJSON(p JobProgress) string {
	b, err := json.Marshal(p)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func ParseMissingSegments(raw string) []hls.MissingSegment {
	if raw == "" {
		return nil
	}
	var out []hls.MissingSegment
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func ParseSkippedSegments(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func ParseSvilaMeta(raw string) *svila.MatchMetadata {
	if raw == "" {
		return nil
	}
	var meta svila.MatchMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		return nil
	}
	return &meta
}

type CreateJobInput struct {
	URL              string
	Title            string
	Description      string
	PrivacyStatus    string
	TargetPlaylistID string
	HasDescription   bool
	HasPrivacy       bool
	HasPlaylist      bool
	HasUploadEnabled bool
	UploadEnabled    bool
	WaitForSvila     bool
	Force            bool
}

type EditJobInput struct {
	Title            string
	Description      string
	PrivacyStatus    string
	TargetPlaylistID string
}

type EventKind string

const (
	EventProgress   EventKind = "progress"
	EventCardUpdate EventKind = "card_update"
	EventTransition EventKind = "transition"
)

type Event struct {
	Kind           EventKind
	UserID         string
	JobID          string
	Job            *db.Job
	ActiveChanged  bool
	HistoryChanged bool
}

type RecoverySummary struct {
	RequeuedCount            int
	ReadyCount               int
	FailedCount              int
	ResumedYouTubeCount      int
	ResumedWaitingSvilaCount int
}

type DiskUsage struct {
	Available     bool
	DataDir       string
	JobsBytes     uint64
	FreeBytes     uint64
	TotalBytes    uint64
	LocalMP4Count int
	ErrorMessage  string
}

func durationPtrIfPos(d float64) *float64 {
	if d <= 0 {
		return nil
	}
	v := d
	return &v
}

func intPtrIfPos(n int) *int {
	if n <= 0 {
		return nil
	}
	v := n
	return &v
}
