package youtube

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	yt "google.golang.org/api/youtube/v3"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
)

const (
	// ScopeForceSSL grants YouTube upload, playlist listing/insertion, and processing status reads.
	ScopeForceSSL = yt.YoutubeForceSslScope

	// CategoryIDSports is YouTube's "Sports" video category ID.
	CategoryIDSports = "17"

	// TestingModeWarnAge is the day-6 warning threshold for Google Testing-mode OAuth tokens.
	TestingModeWarnAge = 6 * 24 * time.Hour

	// TestingModeExpiryAge is Google's 7-day Testing-mode refresh token expiry limit.
	TestingModeExpiryAge = 7 * 24 * time.Hour

	// DefaultUploadChunkSize is the resumable upload chunk size (8 MiB, multiple of 256 KiB).
	DefaultUploadChunkSize = 8 * 1024 * 1024

	// DefaultPlaylistCacheTTL controls how long user playlists stay cached in memory.
	DefaultPlaylistCacheTTL = 5 * time.Minute

	// InvalidGrantUserMessage is persisted in user_settings.youtube_auth_error on invalid_grant.
	InvalidGrantUserMessage = "YouTube authorization expired or was revoked (invalid_grant). Reconnect YouTube in Settings."
)

var ErrNotConfigured = errors.New("YouTube OAuth credentials are not configured (set YOUTUBE_CLIENT_ID and YOUTUBE_CLIENT_SECRET)")

type Playlist struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	PrivacyStatus string `json:"privacyStatus,omitempty"`
	ItemCount     int64  `json:"itemCount,omitempty"`
}

type AuthStatus struct {
	Configured     bool       `json:"configured"`
	Connected      bool       `json:"connected"`
	AuthExpired    bool       `json:"authExpired"`
	ExpiringSoon   bool       `json:"expiringSoon"`
	WarningMessage string     `json:"warningMessage,omitempty"`
	WarningTone    string     `json:"warningTone,omitempty"`
	ConnectedAt    *time.Time `json:"connectedAt,omitempty"`
	AgeDays        int        `json:"ageDays"`
	DaysRemaining  int        `json:"daysRemaining"`
}

func EvaluateAuthStatus(configured bool, settings db.UserSettings, now time.Time) AuthStatus {
	status := AuthStatus{
		Configured:  configured,
		ConnectedAt: settings.YouTubeConnectedAt,
	}

	if authErr := strings.TrimSpace(settings.YouTubeAuthError); authErr != "" {
		status.AuthExpired = true
		status.WarningTone = "red"
		status.WarningMessage = authErr
		return status
	}

	if len(settings.YouTubeTokensEnc) == 0 {
		return status
	}

	status.Connected = true
	if settings.YouTubeConnectedAt != nil {
		age := now.Sub(*settings.YouTubeConnectedAt)
		if age < 0 {
			age = 0
		}
		status.AgeDays = int(age / (24 * time.Hour))
		if age < TestingModeExpiryAge {
			status.DaysRemaining = int(math.Ceil((TestingModeExpiryAge - age).Hours() / 24))
		}
		if settings.YouTubeTestingModeWarn {
			if age >= TestingModeExpiryAge {
				status.ExpiringSoon = true
				status.WarningTone = "red"
				status.WarningMessage = "YouTube authorization is 7+ days old (Google Testing-mode tokens expire after 7 days). Reconnect in Settings."
			} else if age >= TestingModeWarnAge {
				status.ExpiringSoon = true
				status.WarningTone = "amber"
				status.WarningMessage = "YouTube authorization expires soon (day 6 of 7 in Google Testing mode). Reconnect in Settings to refresh."
			}
		}
	}

	return status
}

func IsInvalidGrant(err error) bool {
	if err == nil {
		return false
	}
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		if strings.EqualFold(strings.TrimSpace(retrieveErr.ErrorCode), "invalid_grant") {
			return true
		}
		if strings.Contains(strings.ToLower(string(retrieveErr.Body)), "invalid_grant") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "invalid_grant")
}

func isUnauthorizedError(err error) bool {
	if err == nil {
		return false
	}
	var gErr *googleapi.Error
	if errors.As(err, &gErr) && gErr.Code == http.StatusUnauthorized {
		return true
	}
	return false
}

func FormatAPIError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, jobs.ErrYouTubeAuthExpired) {
		return InvalidGrantUserMessage
	}
	if errors.Is(err, jobs.ErrYouTubeNotConnected) {
		return err.Error()
	}

	var gErr *googleapi.Error
	if errors.As(err, &gErr) {
		for _, item := range gErr.Errors {
			switch item.Reason {
			case "quotaExceeded", "dailyLimitExceeded":
				return "YouTube API quota exceeded — try again tomorrow"
			case "playlistNotFound":
				return "target YouTube playlist was not found or was deleted"
			case "playlistItemsNotAccessible", "forbidden", "insufficientPermissions":
				return "YouTube permission denied for this playlist or video"
			case "authError", "unauthorized":
				return InvalidGrantUserMessage
			}
		}
		switch gErr.Code {
		case http.StatusUnauthorized:
			return InvalidGrantUserMessage
		case http.StatusForbidden:
			if strings.TrimSpace(gErr.Message) != "" {
				return "YouTube API forbidden: " + strings.TrimSpace(gErr.Message)
			}
			return "YouTube API forbidden (check quota or permissions)"
		case http.StatusNotFound:
			if strings.TrimSpace(gErr.Message) != "" {
				return "YouTube resource not found: " + strings.TrimSpace(gErr.Message)
			}
			return "YouTube resource not found"
		default:
			if strings.TrimSpace(gErr.Message) != "" {
				return fmt.Sprintf("YouTube API error (%d): %s", gErr.Code, strings.TrimSpace(gErr.Message))
			}
		}
	}

	return err.Error()
}
