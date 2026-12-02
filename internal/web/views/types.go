package views

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/svila"
)

var AssetVersion string

func assetURL(path string) string {
	if AssetVersion == "" {
		return path
	}
	return path + "?v=" + AssetVersion
}

type PageMeta struct {
	Title              string
	ActiveTab          string // "transfers" | "library" | "settings"
	Username           string
	YouTubeConnected   bool
	YouTubeAuthExpired bool
	YouTubeWarning     string
	YouTubeWarningTone string // "" | "amber" | "red"
}

type PlaylistOption struct {
	ID            string
	Title         string
	PrivacyStatus string
}

type YouTubeStatusView struct {
	Configured     bool
	Connected      bool
	AuthExpired    bool
	ExpiringSoon   bool
	WarningMessage string
	WarningTone    string
	ConnectedAt    *time.Time
	AgeDays        int
	DaysRemaining  int
	Scopes         string
	RedirectURL    string
}

type LoginData struct {
	Username    string
	Next        string
	ErrorMsg    string
	RateLimited bool
}

type DashboardData struct {
	Meta            PageMeta
	InitialURL      string
	SvilaConfigured bool
	Settings        db.UserSettings
	Playlists       []PlaylistOption
	PlaylistError   string
	ActiveJobs      []JobViewModel
	HistoryJobs     []JobViewModel
}

type RecommendationItemViewModel struct {
	Item              svila.LibraryItem
	DisplayTitle      string
	SummaryLine       string
	RelativeTime      string
	ThumbnailURL      string
	IsActiveRecording bool
	StatusLabel       string
	StatusClass       string
	StatusPulse       bool
}

type RecommendationsData struct {
	Items                []RecommendationItemViewModel
	DefaultUploadEnabled bool
}

type LibraryItemViewModel struct {
	Item          svila.LibraryItem
	DisplayTitle  string
	SummaryLine   string
	ThumbnailURL  string
	StatusKind    string // "waiting_svila" | "in_queue" | "on_youtube" | "downloaded" | "cold_archive" | "unavailable" | "new"
	BadgeLabel    string
	BadgeClass    string
	BadgePulse    bool
	StatusDetail  string
	ExistingJobID string
	YouTubeURL    string
	CanQueue      bool
	CanWait       bool
	ColdArchived  bool
}

type LibraryData struct {
	Meta                 PageMeta
	SvilaConfigured      bool
	SvilaEmail           string
	Items                []LibraryItemViewModel
	Warnings             []string
	LoadError            string
	AuthFailed           bool
	DefaultUploadEnabled bool
	FetchedAt            *time.Time
}

type PushSettingsView struct {
	Ready             bool
	VAPIDPublicKey    string
	SubscriptionCount int
}

type DiskUsage struct {
	Available     bool
	DataDir       string
	JobsBytes     uint64
	FreeBytes     uint64
	TotalBytes    uint64
	LocalMP4Count int
	MinGuardGB    int
	BelowGuard    bool
	ErrorMessage  string
}

type SettingsData struct {
	Meta             PageMeta
	User             db.User
	Settings         db.UserSettings
	HasSvilaPass     bool
	Disk             DiskUsage
	SavedBanner      bool
	ErrorMsg         string
	YouTube          YouTubeStatusView
	YouTubeFlashTone string
	YouTubeFlashMsg  string
	Playlists        []PlaylistOption
	PlaylistError    string
	Push             PushSettingsView
}

type TimelineStep struct {
	Label string
	State string // "done" | "active" | "warning" | "error" | "pending"
}

type JobViewModel struct {
	Job              db.Job
	DisplayTitle     string
	BadgeLabel       string
	BadgeClass       string
	BadgePulse       bool
	Progress         jobs.JobProgress
	YTProcessing     *jobs.YouTubeProcessing
	MissingSegments  []hls.MissingSegment
	SkippedSegments  []string
	Meta             *svila.MatchMetadata
	Steps            []TimelineStep
	SummaryLine      string
	HasMP4           bool
	IsDownloadOnly   bool
	CanPreview       bool
	CanEdit          bool
	CanCancel        bool
	CanRetry         bool
	CanSkipMissing   bool
	CanQueueUpload   bool
	CanRetryPlaylist bool
	CanDeleteMP4     bool
	CanDelete        bool
	Playlists        []PlaylistOption
	PlaylistTitle    string
}

func BuildJobViewModels(list []db.Job, playlists []PlaylistOption) []JobViewModel {
	out := make([]JobViewModel, 0, len(list))
	for _, j := range list {
		out = append(out, BuildJobViewModel(j, playlists))
	}
	return out
}

func BuildJobViewModel(j db.Job, playlists []PlaylistOption) JobViewModel {
	progress := jobs.ParseProgressJSON(j.ProgressJSON)
	ytProc := jobs.ParseYouTubeProcessing(j.YTProcessingJSON)
	missing := jobs.ParseMissingSegments(j.MissingSegments)
	skipped := jobs.ParseSkippedSegments(j.SkippedSegments)
	meta := jobs.ParseSvilaMeta(j.SvilaMetaJSON)

	isDownloadOnly := !j.UploadEnabled && j.YouTubeVideoID == ""
	hasMP4 := j.MP4State == db.ArtifactStateAvailable
	isRunning := j.IsRunningTransfer()

	displayTitle := strings.TrimSpace(j.Title)
	if displayTitle == "" {
		if j.Status == db.JobStatusResolving {
			displayTitle = "Resolving match " + j.SvilaVideoID
		} else {
			displayTitle = "Svila match " + j.SvilaVideoID
		}
	}

	badgeLabel, badgeClass, badgePulse := badgeForJob(j, isDownloadOnly)

	return JobViewModel{
		Job:              j,
		DisplayTitle:     displayTitle,
		BadgeLabel:       badgeLabel,
		BadgeClass:       badgeClass,
		BadgePulse:       badgePulse,
		Progress:         progress,
		YTProcessing:     ytProc,
		MissingSegments:  missing,
		SkippedSegments:  skipped,
		Meta:             meta,
		Steps:            timelineForJob(j, isDownloadOnly, len(missing) > 0),
		SummaryLine:      summaryForJob(j, meta),
		HasMP4:           hasMP4,
		IsDownloadOnly:   isDownloadOnly,
		CanPreview:       hasMP4 && !isRunning,
		CanEdit:          j.IsEditable(),
		CanCancel:        j.IsCancellable(),
		CanRetry:         j.Status == db.JobStatusFailed || j.Status == db.JobStatusCancelled || j.Status == db.JobStatusReady,
		CanSkipMissing:   j.Status == db.JobStatusFailed && len(missing) > 0 && j.SegmentsState == db.ArtifactStateAvailable,
		CanQueueUpload:   j.Status == db.JobStatusCompleted && !j.UploadEnabled && j.YouTubeVideoID == "" && hasMP4,
		CanRetryPlaylist: strings.TrimSpace(j.YouTubeVideoID) != "" && strings.TrimSpace(j.TargetPlaylistID) != "" && !j.PlaylistAdded,
		CanDeleteMP4:     hasMP4 && !j.IsInFlightTransfer(),
		CanDelete:        !isRunning,
		Playlists:        playlists,
		PlaylistTitle:    FindPlaylistTitle(playlists, j.TargetPlaylistID),
	}
}

func HasPlaylistOption(options []PlaylistOption, targetID string) bool {
	if targetID == "" {
		return true
	}
	for _, opt := range options {
		if opt.ID == targetID {
			return true
		}
	}
	return false
}

func FindPlaylistTitle(options []PlaylistOption, playlistID string) string {
	if playlistID == "" {
		return ""
	}
	for _, opt := range options {
		if opt.ID == playlistID {
			return opt.Title
		}
	}
	return ""
}

func badgeForJob(j db.Job, isDownloadOnly bool) (string, string, bool) {
	switch j.Status {
	case db.JobStatusWaitingSvila:
		return "Waiting for Svila", "chip-amber", true
	case db.JobStatusQueued:
		if j.QueuePosition != nil && *j.QueuePosition > 0 {
			return fmt.Sprintf("Queued #%d", *j.QueuePosition), "chip-neutral", false
		}
		return "Queued", "chip-neutral", false
	case db.JobStatusResolving:
		return "Resolving", "chip-blue", true
	case db.JobStatusDownloading:
		return "Downloading", "chip-blue", true
	case db.JobStatusAssembling:
		return "Building MP4", "chip-blue", true
	case db.JobStatusReady:
		return "Ready to upload", "chip-amber", false
	case db.JobStatusUploading:
		return "Uploading", "chip-blue", true
	case db.JobStatusYouTubeProcessing:
		return "YouTube processing", "chip-blue", true
	case db.JobStatusCompleted:
		if isDownloadOnly {
			return "Downloaded", "chip-emerald", false
		}
		return "Completed", "chip-emerald", false
	case db.JobStatusFailed:
		return "Failed", "chip-red", false
	case db.JobStatusCancelled:
		return "Cancelled", "chip-neutral", false
	default:
		return j.Status, "chip-neutral", false
	}
}

func timelineForJob(j db.Job, isDownloadOnly, hasMissing bool) []TimelineStep {
	s := []TimelineStep{
		{Label: "Download", State: "pending"},
		{Label: "Build MP4", State: "pending"},
		{Label: "Upload", State: "pending"},
		{Label: "YouTube", State: "pending"},
	}
	switch j.Status {
	case db.JobStatusResolving, db.JobStatusDownloading:
		s[0].State = "active"
	case db.JobStatusAssembling:
		s[0].State, s[1].State = "done", "active"
	case db.JobStatusReady:
		s[0].State, s[1].State, s[2].State = "done", "done", "warning"
	case db.JobStatusUploading:
		s[0].State, s[1].State, s[2].State = "done", "done", "active"
	case db.JobStatusYouTubeProcessing:
		s[0].State, s[1].State, s[2].State, s[3].State = "done", "done", "done", "active"
	case db.JobStatusCompleted:
		s[0].State, s[1].State, s[2].State, s[3].State = "done", "done", "done", "done"
	case db.JobStatusFailed:
		if !isDownloadOnly && j.YouTubeVideoID != "" {
			s[0].State, s[1].State, s[2].State, s[3].State = "done", "done", "done", "error"
		} else if !isDownloadOnly && j.MP4State == db.ArtifactStateAvailable {
			s[0].State, s[1].State, s[2].State = "done", "done", "error"
		} else if j.SegmentsState == db.ArtifactStateAvailable && !hasMissing {
			s[0].State, s[1].State = "done", "error"
		} else {
			s[0].State = "error"
		}
	case db.JobStatusCancelled:
		if j.MP4State == db.ArtifactStateAvailable {
			s[0].State, s[1].State = "done", "done"
		} else if j.SegmentsState == db.ArtifactStateAvailable {
			s[0].State = "done"
		}
	}
	if j.Status == db.JobStatusWaitingSvila {
		waitStep := TimelineStep{Label: "Svila", State: "active"}
		if isDownloadOnly {
			return append([]TimelineStep{waitStep}, s[:2]...)
		}
		return append([]TimelineStep{waitStep}, s...)
	}
	if isDownloadOnly {
		return s[:2]
	}
	return s
}

func summaryForJob(j db.Job, meta *svila.MatchMetadata) string {
	var parts []string
	if j.MatchDate != "" {
		parts = append(parts, j.MatchDate)
	}
	if meta != nil {
		if club := strings.TrimSpace(meta.ClubName); club != "" {
			parts = append(parts, club)
		}
		if court := meta.CourtDisplay(); court != "" {
			parts = append(parts, court)
		}
	}
	if j.DurationSeconds != nil && *j.DurationSeconds > 0 {
		parts = append(parts, FormatDuration(*j.DurationSeconds))
	}
	if j.OutputBytes != nil && *j.OutputBytes > 0 && j.MP4State == db.ArtifactStateAvailable {
		parts = append(parts, FormatBytes(uint64(*j.OutputBytes)))
	}
	if len(parts) == 0 {
		return j.SourceURL
	}
	return strings.Join(parts, " · ")
}

type ActiveProgressSummary struct {
	ShowBar         bool
	Percent         float64
	PercentLabel    string
	PrimaryMetric   string
	RateMetric      string
	MultiplierLabel string
	ETALabel        string
}

func ComputeActiveProgress(vm JobViewModel) ActiveProgressSummary {
	switch vm.Job.Status {
	case db.JobStatusDownloading:
		if vm.Progress.Download == nil {
			return ActiveProgressSummary{ShowBar: true, Percent: 0, PercentLabel: "0%"}
		}
		d := vm.Progress.Download
		pct := clampPercent(d.Percent)
		primary := fmt.Sprintf("%d / %d segs", d.ProcessedSegments, d.SegmentCount)
		if d.DownloadedBytes > 0 {
			primary += " · " + FormatBytes(uint64(d.DownloadedBytes))
		}
		return ActiveProgressSummary{
			ShowBar:         true,
			Percent:         pct,
			PercentLabel:    FormatPercent(pct),
			PrimaryMetric:   primary,
			RateMetric:      FormatByteRate(d.BytesPerSecond),
			MultiplierLabel: formatMultiplier(d.SpeedMultiplier),
			ETALabel:        FormatETA(d.RemainingSeconds),
		}
	case db.JobStatusAssembling:
		if vm.Progress.Assembly == nil {
			return ActiveProgressSummary{ShowBar: true, Percent: 0, PercentLabel: "0%"}
		}
		a := vm.Progress.Assembly
		pct := clampPercent(a.Percent)
		var primary string
		if a.DurationSeconds > 0 {
			primary = fmt.Sprintf("%s / %s", FormatDuration(a.ProcessedSeconds), FormatDuration(a.DurationSeconds))
		}
		if a.OutputBytes > 0 {
			if primary != "" {
				primary += " · "
			}
			primary += FormatBytes(uint64(a.OutputBytes))
		}
		return ActiveProgressSummary{
			ShowBar:         true,
			Percent:         pct,
			PercentLabel:    FormatPercent(pct),
			PrimaryMetric:   primary,
			RateMetric:      FormatByteRate(a.BytesPerSecond),
			MultiplierLabel: formatMultiplier(a.SpeedMultiplier),
			ETALabel:        FormatETA(a.RemainingSeconds),
		}
	case db.JobStatusUploading:
		if vm.Progress.Upload == nil {
			return ActiveProgressSummary{ShowBar: true, Percent: 0, PercentLabel: "0%"}
		}
		u := vm.Progress.Upload
		pct := clampPercent(u.Percent)
		var primary string
		if u.TotalBytes > 0 {
			primary = fmt.Sprintf("%s / %s", FormatBytes(uint64(max(0, u.UploadedBytes))), FormatBytes(uint64(u.TotalBytes)))
		}
		return ActiveProgressSummary{
			ShowBar:       true,
			Percent:       pct,
			PercentLabel:  FormatPercent(pct),
			PrimaryMetric: primary,
			RateMetric:    FormatByteRate(u.BytesPerSecond),
			ETALabel:      FormatETA(u.RemainingSeconds),
		}
	default:
		return ActiveProgressSummary{}
	}
}

func clampPercent(p float64) float64 {
	if math.IsNaN(p) || p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

func formatMultiplier(mult float64) string {
	if mult <= 0 || math.IsNaN(mult) || math.IsInf(mult, 0) {
		return ""
	}
	return fmt.Sprintf("%.1fx", mult)
}

func FormatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

func FormatByteRate(bps float64) string {
	if bps <= 0 || math.IsNaN(bps) || math.IsInf(bps, 0) {
		return ""
	}
	return FormatBytes(uint64(bps)) + "/s"
}

func FormatDuration(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return "0s"
	}
	total := int(math.Round(sec))
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%dh %02dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm %02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func FormatETA(sec *float64) string {
	if sec == nil || *sec <= 0 || math.IsNaN(*sec) || math.IsInf(*sec, 0) {
		return ""
	}
	return "~" + FormatDuration(*sec) + " left"
}

func FormatPercent(pct float64) string {
	clamped := clampPercent(pct)
	if clamped == 100 || math.Abs(clamped-math.Round(clamped)) < 0.05 {
		return fmt.Sprintf("%.0f%%", clamped)
	}
	return fmt.Sprintf("%.1f%%", clamped)
}

func FormatTimestamp(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
