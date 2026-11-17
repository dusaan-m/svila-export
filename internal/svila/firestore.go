package svila

import (
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var cdnDatePattern = regexp.MustCompile(`/(\d{4}-\d{2}-\d{2})/`)

type MatchMetadata struct {
	VideoID            string         `json:"videoId,omitempty"`
	SessionName        string         `json:"sessionName,omitempty"`
	ClubID             string         `json:"clubId,omitempty"`
	ClubName           string         `json:"clubName,omitempty"`
	CourtID            string         `json:"courtId,omitempty"`
	CourtName          string         `json:"courtName,omitempty"`
	DeviceID           string         `json:"deviceId,omitempty"`
	DeviceName         string         `json:"deviceName,omitempty"`
	Sport              string         `json:"sport,omitempty"`
	Status             string         `json:"status,omitempty"`
	MediaStorageStatus string         `json:"mediaStorageStatus,omitempty"`
	StartTime          *time.Time     `json:"startTime,omitempty"`
	EndTime            *time.Time     `json:"endTime,omitempty"`
	CreatedAt          *time.Time     `json:"createdAt,omitempty"`
	DurationSeconds    float64        `json:"durationSeconds,omitempty"`
	ThumbnailURL       string         `json:"thumbnailUrl,omitempty"`
	Unlocked           *bool          `json:"unlocked,omitempty"`
	TournamentName     string         `json:"tournamentName,omitempty"`
	RawRecord          map[string]any `json:"rawRecord,omitempty"`
}

func (m MatchMetadata) IsColdArchived() bool {
	return isColdStorageStatus(m.MediaStorageStatus)
}

func isColdStorageStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), "COLD")
}

func extractMediaStorageStatus(record map[string]any) string {
	if record == nil {
		return ""
	}
	mediaStorage, ok := record["mediaStorage"].(map[string]any)
	if !ok {
		return ""
	}
	return stringField(mediaStorage, "status")
}

func (m MatchMetadata) CourtDisplay() string {
	if court := strings.TrimSpace(m.CourtName); court != "" {
		return court
	}
	return strings.TrimSpace(m.DeviceName)
}

func DecodeFirestoreValue(raw map[string]any) any {
	if raw == nil {
		return nil
	}
	if _, ok := raw["nullValue"]; ok {
		return nil
	}
	if v, ok := raw["stringValue"]; ok {
		s, _ := v.(string)
		return s
	}
	if v, ok := raw["booleanValue"]; ok {
		b, _ := v.(bool)
		return b
	}
	if v, ok := raw["integerValue"]; ok {
		if i, ok := parseInt64(v); ok {
			return i
		}
		return int64(0)
	}
	if v, ok := raw["doubleValue"]; ok {
		if f, ok := parseFloat64(v); ok {
			return f
		}
		return float64(0)
	}
	if v, ok := raw["timestampValue"]; ok {
		return v
	}
	if v, ok := raw["referenceValue"]; ok {
		return v
	}
	if v, ok := raw["bytesValue"]; ok {
		return v
	}
	if v, ok := raw["geoPointValue"]; ok {
		return v
	}
	if v, ok := raw["arrayValue"]; ok {
		arrMap, _ := v.(map[string]any)
		if arrMap == nil {
			return []any{}
		}
		vals, _ := arrMap["values"].([]any)
		out := make([]any, 0, len(vals))
		for _, item := range vals {
			if itemMap, ok := item.(map[string]any); ok {
				out = append(out, DecodeFirestoreValue(itemMap))
			} else {
				out = append(out, item)
			}
		}
		return out
	}
	if v, ok := raw["mapValue"]; ok {
		mv, _ := v.(map[string]any)
		if mv == nil {
			return map[string]any{}
		}
		fields, _ := mv["fields"].(map[string]any)
		return DecodeFirestoreFields(fields)
	}
	return nil
}

func DecodeFirestoreFields(fields map[string]any) map[string]any {
	out := make(map[string]any, len(fields))
	for key, val := range fields {
		if valMap, ok := val.(map[string]any); ok {
			out[key] = DecodeFirestoreValue(valMap)
		} else {
			out[key] = val
		}
	}
	return out
}

// FindPlaylistURL locates and validates the full recording modified_playlist.m3u8 URL from a decoded record.
// It returns ErrColdArchived if mediaStorage.status indicates cold archive storage, prioritizes
// recordingSessionUrl, and avoids letting activePlayPlaylistUrl shadow the full-match stream.
func FindPlaylistURL(record map[string]any) (string, error) {
	if isColdStorageStatus(extractMediaStorageStatus(record)) {
		return "", ErrColdArchived
	}

	if rawURL, ok := record["recordingSessionUrl"].(string); ok {
		if strings.Contains(rawURL, "modified_playlist.m3u8") {
			return ValidatePlaylistURL(rawURL)
		}
	}

	if candidate, found := findPlaylistCandidate(record, true); found {
		return ValidatePlaylistURL(candidate)
	}
	return "", ErrPlaylistNotReady
}

func findPlaylistCandidate(value any, skipActivePlay bool) (string, bool) {
	switch v := value.(type) {
	case string:
		if strings.Contains(v, "modified_playlist.m3u8") {
			return v, true
		}
		return "", false
	case []any:
		for _, item := range v {
			if match, ok := findPlaylistCandidate(item, false); ok {
				return match, true
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			if skipActivePlay && k == "activePlayPlaylistUrl" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if match, ok := findPlaylistCandidate(v[k], false); ok {
				return match, true
			}
		}
	}
	return "", false
}

func ExtractMetadata(videoID string, record map[string]any) MatchMetadata {
	meta := MatchMetadata{
		VideoID:            videoID,
		SessionName:        stringField(record, "sessionName"),
		ClubID:             stringField(record, "clubId"),
		ClubName:           stringField(record, "clubName"),
		CourtID:            stringField(record, "courtId"),
		CourtName:          stringField(record, "courtName"),
		DeviceID:           stringField(record, "deviceId"),
		DeviceName:         stringField(record, "deviceName"),
		Sport:              stringField(record, "sport"),
		Status:             stringField(record, "status"),
		MediaStorageStatus: extractMediaStorageStatus(record),
		StartTime:          parseSvilaTime(record["startTime"]),
		EndTime:            parseSvilaTime(record["endTime"]),
		CreatedAt:          parseSvilaTime(record["createdAt"]),
		ThumbnailURL:       stringField(record, "thumbnailUrl"),
		TournamentName:     stringField(record, "tournamentName"),
		RawRecord:          record,
	}

	if b, ok := record["unlocked"].(bool); ok {
		meta.Unlocked = &b
	}

	if durMs, ok := parseFloat64(record["duration"]); ok && durMs > 0 {
		meta.DurationSeconds = durMs / 1000.0
	} else if meta.StartTime != nil && meta.EndTime != nil {
		if d := meta.EndTime.Sub(*meta.StartTime).Seconds(); d > 0 {
			meta.DurationSeconds = d
		}
	}

	return meta
}

func ExtractMatchDate(playlistURL string, meta MatchMetadata, now time.Time) string {
	if playlistURL != "" {
		if u, err := url.Parse(playlistURL); err == nil {
			if matches := cdnDatePattern.FindStringSubmatch(u.Path); len(matches) == 2 {
				if parsed, parseErr := time.Parse("2006-01-02", matches[1]); parseErr == nil {
					return parsed.Format("2006-01-02")
				}
			}
		}
	}

	if meta.StartTime != nil {
		return meta.StartTime.UTC().Format("2006-01-02")
	}
	if meta.CreatedAt != nil {
		return meta.CreatedAt.UTC().Format("2006-01-02")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return now.UTC().Format("2006-01-02")
}

func stringField(record map[string]any, key string) string {
	if record == nil {
		return ""
	}
	s, _ := record[key].(string)
	return strings.TrimSpace(s)
}

func parseInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case int64:
		return val, true
	case int:
		return int64(val), true
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return i, true
		}
		if f, err := val.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(val), true
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return 0, false
		}
		if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

func parseFloat64(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case int64:
		return float64(val), true
	case int:
		return float64(val), true
	case json.Number:
		f, err := val.Float64()
		return f, err == nil
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(trimmed, 64)
		return f, err == nil
	}
	return 0, false
}

func parseSvilaTime(raw any) *time.Time {
	if raw == nil {
		return nil
	}

	switch v := raw.(type) {
	case time.Time:
		t := v.UTC()
		return &t
	case int64:
		return timeFromEpochNumber(float64(v))
	case int:
		return timeFromEpochNumber(float64(v))
	case float64:
		return timeFromEpochNumber(v)
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return timeFromEpochNumber(float64(i))
		}
		if f, err := v.Float64(); err == nil {
			return timeFromEpochNumber(f)
		}
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
		} {
			if parsed, err := time.Parse(layout, s); err == nil {
				t := parsed.UTC()
				return &t
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return timeFromEpochNumber(f)
		}
	case map[string]any:
		sec, ok := parseInt64(v["seconds"])
		if !ok {
			return nil
		}
		ns, _ := parseInt64(v["nanoseconds"])
		t := time.Unix(sec, ns).UTC()
		return &t
	}
	return nil
}

func timeFromEpochNumber(n float64) *time.Time {
	if n >= 1e11 {
		ms := int64(n)
		t := time.UnixMilli(ms).UTC()
		return &t
	}
	if n >= 1e8 {
		sec := int64(n)
		ns := int64((n - float64(sec)) * float64(time.Second))
		t := time.Unix(sec, ns).UTC()
		return &t
	}
	return nil
}
