package db

import "time"

type User struct {
	ID           string
	Username     string
	PasswordHash string
	IsOwner      bool
	CreatedAt    time.Time
}

type Session struct {
	ID        string
	UserID    string
	UserAgent string
	CreatedAt time.Time
	ExpiresAt time.Time
}

type UserSettings struct {
	UserID                 string
	SvilaEmail             string
	SvilaPasswordEnc       []byte
	YouTubeTokensEnc       []byte
	YouTubeConnectedAt     *time.Time
	YouTubeScopes          string
	YouTubeAuthError       string
	YouTubeTestingModeWarn bool
	YouTubeExpiryWarnedFor string
	DefaultTitleTemplate   string
	DefaultDescription     string
	DefaultPrivacy         string
	DefaultPlaylistID      string
	DefaultUploadEnabled   bool
	PushYouTubeMode        string
	MP4RetentionMode       string
	MP4RetentionDays       int
	MinFreeDiskGB          int
	DownloadConcurrency    int
	DownloadMaxMbps        int
	UpdatedAt              time.Time
}

// Job status constants matching the SQLite jobs state machine.
const (
	JobStatusWaitingSvila      = "waiting_svila"
	JobStatusQueued            = "queued"
	JobStatusResolving         = "resolving"
	JobStatusDownloading       = "downloading"
	JobStatusAssembling        = "assembling"
	JobStatusReady             = "ready"
	JobStatusUploading         = "uploading"
	JobStatusYouTubeProcessing = "youtube_processing"
	JobStatusCompleted         = "completed"
	JobStatusFailed            = "failed"
	JobStatusCancelled         = "cancelled"
)

// Artifact state constants for HLS segments and local match.mp4 files.
const (
	ArtifactStatePending   = "pending"
	ArtifactStateAvailable = "available"
	ArtifactStateDeleted   = "deleted"
)

type Job struct {
	ID               string
	UserID           string
	SourceURL        string
	SvilaVideoID     string
	PlaylistURL      string
	MatchDate        string
	SvilaMetaJSON    string
	Title            string
	Description      string
	PrivacyStatus    string
	TargetPlaylistID string
	UploadEnabled    bool
	Status           string
	QueuePosition    *int
	Message          string
	ProgressJSON     string
	MissingSegments  string
	SkippedSegments  string
	DurationSeconds  *float64
	SegmentCount     *int
	OutputBytes      *int64
	SegmentsState    string
	MP4State         string
	MP4DeletedAt     *time.Time
	YouTubeVideoID   string
	YouTubeURL       string
	PlaylistAdded    bool
	PlaylistError    string
	YTProcessingJSON string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	CompletedAt      *time.Time
}

func (j Job) IsActive() bool {
	switch j.Status {
	case JobStatusWaitingSvila, JobStatusQueued, JobStatusResolving, JobStatusDownloading,
		JobStatusAssembling, JobStatusUploading, JobStatusYouTubeProcessing:
		return true
	default:
		return false
	}
}

func (j Job) IsRunningTransfer() bool {
	switch j.Status {
	case JobStatusResolving, JobStatusDownloading, JobStatusAssembling, JobStatusUploading:
		return true
	default:
		return false
	}
}

func (j Job) IsInFlightTransfer() bool {
	return j.Status == JobStatusWaitingSvila || j.Status == JobStatusQueued || j.IsRunningTransfer()
}

func (j Job) IsSoftDuplicateStatus() bool {
	switch j.Status {
	case JobStatusCompleted, JobStatusReady, JobStatusYouTubeProcessing:
		return true
	default:
		return false
	}
}

func (j Job) IsEditable() bool {
	switch j.Status {
	case JobStatusWaitingSvila, JobStatusQueued, JobStatusResolving, JobStatusDownloading, JobStatusAssembling, JobStatusReady:
		return true
	default:
		return false
	}
}

func (j Job) IsCancellable() bool {
	return j.IsInFlightTransfer()
}

type AppSecret struct {
	Key   string
	Value []byte
}

type PushSubscription struct {
	ID        string
	UserID    string
	Endpoint  string
	P256dh    string
	Auth      string
	CreatedAt time.Time
}
