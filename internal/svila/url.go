package svila

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	ErrInvalidVideoURL = errors.New("enter a valid Svila video URL (https://app.svila.ai/videos/<id> or https://app.smartcourt.ai/videos/<id>)")
	ErrInvalidPlaylistURL = errors.New("svila did not return a trusted modified_playlist.m3u8 URL")
	ErrPlaylistNotReady = errors.New("this video is not ready yet: modified_playlist.m3u8 was not found")
	ErrRecordingActive = errors.New("recording is still active on Svila and has not finished yet")
	ErrMissingCredentials = errors.New("svila credentials are missing")
	ErrAuthFailed = errors.New("svila authentication failed")
	ErrVideoNotFound = errors.New("svila video was not found")
	ErrAccessDenied = errors.New("svila denied access to this recording")
	ErrColdArchived = errors.New("recording is in Svila cold archive. Email the video link to support@svila.ai to have it restored before downloading")
)

var (
	videoPathPattern = regexp.MustCompile(`^/videos/([A-Za-z0-9_-]{8,80})/?$`)
	allowedVideoHost = map[string]struct{}{
		"app.svila.ai":      {},
		"app.smartcourt.ai": {},
	}
)

type ParsedVideoURL struct {
	VideoID      string
	CanonicalURL string
}

func ParseVideoURL(raw string) (ParsedVideoURL, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		return ParsedVideoURL{}, ErrInvalidVideoURL
	}

	host := strings.ToLower(u.Host)
	if strings.ToLower(u.Scheme) != "https" || u.User != nil {
		return ParsedVideoURL{}, ErrInvalidVideoURL
	}
	if _, ok := allowedVideoHost[host]; !ok {
		return ParsedVideoURL{}, ErrInvalidVideoURL
	}

	matches := videoPathPattern.FindStringSubmatch(u.Path)
	if len(matches) != 2 {
		return ParsedVideoURL{}, ErrInvalidVideoURL
	}

	videoID := matches[1]
	return ParsedVideoURL{
		VideoID:      videoID,
		CanonicalURL: fmt.Sprintf("https://%s/videos/%s", host, videoID),
	}, nil
}

func ValidatePlaylistURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", ErrInvalidPlaylistURL
	}

	if strings.ToLower(u.Scheme) != "https" || u.User != nil {
		return "", ErrInvalidPlaylistURL
	}

	port := u.Port()
	if port != "" && port != "443" {
		return "", ErrInvalidPlaylistURL
	}

	hostname := strings.ToLower(u.Hostname())
	if !isTrustedPlaylistHost(hostname) {
		return "", ErrInvalidPlaylistURL
	}

	if !strings.HasSuffix(u.Path, "/modified_playlist.m3u8") {
		return "", ErrInvalidPlaylistURL
	}

	return u.String(), nil
}

func isTrustedPlaylistHost(hostname string) bool {
	if hostname == "" || strings.HasPrefix(hostname, ".") {
		return false
	}
	if hostname == "smartcourt.ai" {
		return true
	}
	const suffix = ".smartcourt.ai"
	if !strings.HasSuffix(hostname, suffix) {
		return false
	}
	prefix := strings.TrimSuffix(hostname, suffix)
	return prefix != "" && !strings.HasSuffix(prefix, ".")
}
