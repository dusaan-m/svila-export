package svila

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const samplePlaylistURL = "https://cdn2.smartcourt.ai/gIWV4Qknsc1agsRte4jm/2026-06-30/VbmQWcfF5qwkouckdD9s/modified_playlist.m3u8"

func TestParseVideoURL(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantID    string
		wantCanon string
		wantErr   bool
	}{
		{
			name:      "svila_canonical",
			input:     "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s",
			wantID:    "VbmQWcfF5qwkouckdD9s",
			wantCanon: "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s",
		},
		{
			name:      "smartcourt_trailing_slash_whitespace",
			input:     "  https://app.smartcourt.ai/videos/5I6gRG0JFlDZsP9kTy8d/?ref=share  ",
			wantID:    "5I6gRG0JFlDZsP9kTy8d",
			wantCanon: "https://app.smartcourt.ai/videos/5I6gRG0JFlDZsP9kTy8d",
		},
		{
			name:      "uppercase_host_normalized",
			input:     "https://APP.SVILA.AI/videos/VbmQWcfF5qwkouckdD9s",
			wantID:    "VbmQWcfF5qwkouckdD9s",
			wantCanon: "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s",
		},
		{
			name:    "http_scheme_rejected",
			input:   "http://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s",
			wantErr: true,
		},
		{
			name:    "lookalike_svila_domain_rejected",
			input:   "https://app.svila.ai.attacker.test/videos/abc123456",
			wantErr: true,
		},
		{
			name:    "lookalike_smartcourt_domain_rejected",
			input:   "https://app.smartcourt.ai.attacker.test/videos/abc123456",
			wantErr: true,
		},
		{
			name:    "custom_port_rejected",
			input:   "https://app.svila.ai:8443/videos/VbmQWcfF5qwkouckdD9s",
			wantErr: true,
		},
		{
			name:    "userinfo_rejected",
			input:   "https://user@app.svila.ai/videos/VbmQWcfF5qwkouckdD9s",
			wantErr: true,
		},
		{
			name:    "short_id_rejected",
			input:   "https://app.svila.ai/videos/short",
			wantErr: true,
		},
		{
			name:    "nested_path_rejected",
			input:   "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s/extra",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseVideoURL(tc.input)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidVideoURL) {
					t.Fatalf("expected ErrInvalidVideoURL, got (%+v, %v)", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.VideoID != tc.wantID || got.CanonicalURL != tc.wantCanon {
				t.Fatalf("got %+v, want ID=%q Canon=%q", got, tc.wantID, tc.wantCanon)
			}
		})
	}
}

func TestValidatePlaylistURL(t *testing.T) {
	validCases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "cdn_subdomain",
			input: samplePlaylistURL,
			want:  samplePlaylistURL,
		},
		{
			name:  "apex_domain_with_443",
			input: "https://smartcourt.ai:443/2026-06-30/abc/modified_playlist.m3u8",
			want:  "https://smartcourt.ai:443/2026-06-30/abc/modified_playlist.m3u8",
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidatePlaylistURL(tc.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name  string
		input string
	}{
		{name: "untrusted_host", input: "https://example.com/modified_playlist.m3u8"},
		{name: "lookalike_host", input: "https://smartcourt.ai.evil.com/modified_playlist.m3u8"},
		{name: "leading_dot_host", input: "https://.smartcourt.ai/modified_playlist.m3u8"},
		{name: "non_https", input: "http://cdn2.smartcourt.ai/a/modified_playlist.m3u8"},
		{name: "wrong_port", input: "https://cdn2.smartcourt.ai:8443/a/modified_playlist.m3u8"},
		{name: "wrong_filename", input: "https://cdn2.smartcourt.ai/a/playlist.m3u8"},
		{name: "userinfo", input: "https://u@cdn2.smartcourt.ai/a/modified_playlist.m3u8"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidatePlaylistURL(tc.input); !errors.Is(err, ErrInvalidPlaylistURL) {
				t.Fatalf("expected ErrInvalidPlaylistURL for %q, got %v", tc.input, err)
			}
		})
	}
}

func TestDecodeFirestoreFieldsAndFindPlaylistURL(t *testing.T) {
	fields := map[string]any{
		"recordingSessionUrl": map[string]any{"stringValue": samplePlaylistURL},
		"activePlayPlaylistUrl": map[string]any{
			"stringValue": "https://cdn2.smartcourt.ai/gIWV4Qknsc1agsRte4jm/2026-06-30/VbmQWcfF5qwkouckdD9s/active/modified_playlist.m3u8",
		},
		"unlocked": map[string]any{"booleanValue": true},
		"startTime": map[string]any{
			"integerValue": "1782840600000",
		},
		"duration": map[string]any{
			"doubleValue": 5400000.0,
		},
		"nullField": map[string]any{"nullValue": nil},
		"sharedWith": map[string]any{
			"arrayValue": map[string]any{
				"values": []any{
					map[string]any{"stringValue": "uid-1"},
					map[string]any{"stringValue": "uid-2"},
				},
			},
		},
		"match": map[string]any{
			"mapValue": map[string]any{
				"fields": map[string]any{
					"sets": map[string]any{"integerValue": "3"},
				},
			},
		},
	}

	record := DecodeFirestoreFields(fields)
	if record["unlocked"] != true {
		t.Fatalf("expected unlocked=true, got %#v", record["unlocked"])
	}
	if record["startTime"] != int64(1782840600000) {
		t.Fatalf("expected int64 startTime, got %#v", record["startTime"])
	}
	if record["nullField"] != nil {
		t.Fatalf("expected nil nullField, got %#v", record["nullField"])
	}
	if !reflect.DeepEqual(record["sharedWith"], []any{"uid-1", "uid-2"}) {
		t.Fatalf("unexpected sharedWith: %#v", record["sharedWith"])
	}
	matchMap, ok := record["match"].(map[string]any)
	if !ok || matchMap["sets"] != int64(3) {
		t.Fatalf("unexpected match map: %#v", record["match"])
	}

	playlistURL, err := FindPlaylistURL(record)
	if err != nil {
		t.Fatalf("FindPlaylistURL failed: %v", err)
	}
	if playlistURL != samplePlaylistURL {
		t.Fatalf("expected recordingSessionUrl %q, got %q", samplePlaylistURL, playlistURL)
	}

	t.Run("recursive_fallback_skips_activePlayPlaylistUrl", func(t *testing.T) {
		rec := map[string]any{
			"activePlayPlaylistUrl": "https://cdn2.smartcourt.ai/a/active/modified_playlist.m3u8",
			"nested": map[string]any{
				"stream": samplePlaylistURL,
			},
		}
		got, err := FindPlaylistURL(rec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != samplePlaylistURL {
			t.Fatalf("got %q, want %q", got, samplePlaylistURL)
		}
	})

	t.Run("missing_playlist_returns_not_ready", func(t *testing.T) {
		_, err := FindPlaylistURL(map[string]any{"status": "PROCESSING"})
		if !errors.Is(err, ErrPlaylistNotReady) {
			t.Fatalf("expected ErrPlaylistNotReady, got %v", err)
		}
	})

	t.Run("cold_archived_rejects_even_with_recordingSessionUrl", func(t *testing.T) {
		rec := map[string]any{
			"status":              "COMPLETED",
			"recordingSessionUrl": samplePlaylistURL,
			"mediaStorage": map[string]any{
				"status": "COLD",
			},
		}
		_, err := FindPlaylistURL(rec)
		if !errors.Is(err, ErrColdArchived) {
			t.Fatalf("expected ErrColdArchived, got %v", err)
		}
	})
}

func TestColdArchiveMediaStorageDetection(t *testing.T) {
	fields := map[string]any{
		"status":              map[string]any{"stringValue": "COMPLETED"},
		"recordingSessionUrl": map[string]any{"stringValue": samplePlaylistURL},
		"mediaStorage": map[string]any{
			"mapValue": map[string]any{
				"fields": map[string]any{
					"status":     map[string]any{"stringValue": "COLD"},
					"archivedAt": map[string]any{"timestampValue": "2026-07-10T01:00:00Z"},
					"archive": map[string]any{
						"mapValue": map[string]any{
							"fields": map[string]any{
								"bucket": map[string]any{"stringValue": "svila-cold-archive-prod"},
							},
						},
					},
				},
			},
		},
	}

	record := DecodeFirestoreFields(fields)
	meta := ExtractMetadata("VbmQWcfF5qwkouckdD9s", record)
	if meta.MediaStorageStatus != "COLD" {
		t.Fatalf("expected MediaStorageStatus=COLD, got %q", meta.MediaStorageStatus)
	}
	if !meta.IsColdArchived() {
		t.Fatal("expected MatchMetadata.IsColdArchived() to be true")
	}
	if _, err := FindPlaylistURL(record); !errors.Is(err, ErrColdArchived) {
		t.Fatalf("expected FindPlaylistURL to return ErrColdArchived, got %v", err)
	}

	for _, tc := range []struct {
		name   string
		record map[string]any
		want   bool
	}{
		{
			name:   "lowercase_cold",
			record: map[string]any{"mediaStorage": map[string]any{"status": "cold"}},
			want:   true,
		},
		{
			name:   "mixed_case_whitespace_cold",
			record: map[string]any{"mediaStorage": map[string]any{"status": " Cold "}},
			want:   true,
		},
		{
			name:   "hot_storage",
			record: map[string]any{"mediaStorage": map[string]any{"status": "HOT"}},
			want:   false,
		},
		{
			name:   "empty_status",
			record: map[string]any{"mediaStorage": map[string]any{"status": ""}},
			want:   false,
		},
		{
			name:   "missing_media_storage",
			record: map[string]any{"status": "COMPLETED"},
			want:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ExtractMetadata("vid1", tc.record)
			if got := m.IsColdArchived(); got != tc.want {
				t.Fatalf("IsColdArchived() = %v, want %v", got, tc.want)
			}
			item := LibraryItem{MediaStorageStatus: m.MediaStorageStatus, Metadata: m}
			if got := item.IsColdArchived(); got != tc.want {
				t.Fatalf("LibraryItem.IsColdArchived() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExtractMetadataAndMatchDate(t *testing.T) {
	startMs := time.Date(2026, 6, 30, 18, 30, 0, 0, time.UTC).UnixMilli()
	endMs := time.Date(2026, 6, 30, 20, 0, 0, 0, time.UTC).UnixMilli()
	record := map[string]any{
		"sessionName":    "Evening Match",
		"clubId":         "club-1",
		"clubName":       "Padel Centar",
		"courtId":        "court-2",
		"courtName":      "",
		"deviceId":       "dev-9",
		"deviceName":     "Court 2",
		"sport":          "padel",
		"status":         "COMPLETED",
		"startTime":      startMs,
		"endTime":        endMs,
		"duration":       int64(5400000),
		"thumbnailUrl":   "https://cdn2.smartcourt.ai/thumb.jpg",
		"unlocked":       true,
		"tournamentName": "Summer Cup",
	}

	meta := ExtractMetadata("VbmQWcfF5qwkouckdD9s", record)
	if meta.ClubName != "Padel Centar" {
		t.Fatalf("unexpected ClubName: %q", meta.ClubName)
	}
	if meta.CourtDisplay() != "Court 2" {
		t.Fatalf("expected CourtDisplay fallback to DeviceName 'Court 2', got %q", meta.CourtDisplay())
	}
	if meta.DurationSeconds != 5400 {
		t.Fatalf("expected DurationSeconds=5400, got %v", meta.DurationSeconds)
	}
	if meta.StartTime == nil || meta.StartTime.UnixMilli() != startMs {
		t.Fatalf("unexpected StartTime: %v", meta.StartTime)
	}

	// CDN date overrides startTime date if they differ.
	date := ExtractMatchDate(samplePlaylistURL, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if date != "2026-06-30" {
		t.Fatalf("got date %q, want 2026-06-30", date)
	}

	// Fallback to StartTime when playlist URL lacks YYYY-MM-DD.
	metaOtherDay := ExtractMetadata("vid1", map[string]any{
		"startTime": "2026-07-04T12:15:00Z",
		"endTime":   "2026-07-04T13:15:00Z",
	})
	if metaOtherDay.DurationSeconds != 3600 {
		t.Fatalf("expected fallback duration 3600s, got %v", metaOtherDay.DurationSeconds)
	}
	if got := ExtractMatchDate("https://cdn2.smartcourt.ai/vid/modified_playlist.m3u8", metaOtherDay, time.Now()); got != "2026-07-04" {
		t.Fatalf("expected StartTime fallback date 2026-07-04, got %q", got)
	}
}

func TestRenderTitle(t *testing.T) {
	loc := time.FixedZone("CEST", 2*3600)
	start := time.Date(2026, 6, 30, 17, 45, 0, 0, time.UTC) // 19:45 in UTC+2

	cases := []struct {
		name string
		tmpl string
		data TitleData
		want string
	}{
		{
			name: "default_template",
			tmpl: "",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "padel 30.06.2026",
		},
		{
			name: "all_placeholders_populated",
			tmpl: "{club} · {court} — {dd}.{mm}.{yyyy} {HH}:{MM}",
			data: TitleData{
				MatchDate: "2026-06-30",
				StartTime: &start,
				Club:      "Padel Centar",
				Court:     "Court 2",
				Location:  loc,
			},
			want: "Padel Centar · Court 2 — 30.06.2026 19:45",
		},
		{
			name: "missing_club_and_court_with_brackets",
			tmpl: "padel {dd}.{mm}.{yyyy} - {club} ({court})",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "padel 30.06.2026",
		},
		{
			name: "missing_club_present_court",
			tmpl: "padel {dd}.{mm}.{yyyy} - {club} ({court})",
			data: TitleData{MatchDate: "2026-06-30", Court: "C1"},
			want: "padel 30.06.2026 (C1)",
		},
		{
			name: "flanked_double_separators",
			tmpl: "{club} / {court} - {dd}.{mm}.{yyyy}",
			data: TitleData{MatchDate: "2026-06-30", Club: "Svila Club"},
			want: "Svila Club - 30.06.2026",
		},
		{
			name: "leading_missing_field",
			tmpl: "{club} - padel {dd}.{mm}.{yyyy}",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "padel 30.06.2026",
		},
		{
			name: "at_separator_trailing_missing",
			tmpl: "padel {dd}.{mm}.{yyyy} @ {club}",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "padel 30.06.2026",
		},
		{
			name: "missing_time_placeholders",
			tmpl: "{dd}.{mm}.{yyyy} {HH}:{MM} - {court}",
			data: TitleData{MatchDate: "2026-06-30", Court: "Court 3"},
			want: "30.06.2026 Court 3",
		},
		{
			name: "inner_bracket_leading_separator",
			tmpl: "({club} · {court}) padel {dd}.{mm}.{yyyy}",
			data: TitleData{MatchDate: "2026-06-30", Court: "C1"},
			want: "(C1) padel 30.06.2026",
		},
		{
			name: "static_punctuation_preserved_untouched",
			tmpl: "Padel - Match 1: Finals",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "Padel - Match 1: Finals",
		},
		{
			name: "unknown_placeholder_preserved",
			tmpl: "Padel {unknown} {dd}.{mm}.{yyyy}",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "Padel {unknown} 30.06.2026",
		},
		{
			name: "collapse_to_empty_falls_back_to_date",
			tmpl: "{club} - {court}",
			data: TitleData{MatchDate: "2026-06-30"},
			want: "padel 30.06.2026",
		},
		{
			name: "collapse_to_empty_without_date_falls_back",
			tmpl: "{dd}.{mm}.{yyyy} - {club}",
			data: TitleData{},
			want: "Padel match",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RenderTitle(tc.tmpl, tc.data)
			if got != tc.want {
				t.Fatalf("RenderTitle(%q) = %q, want %q", tc.tmpl, got, tc.want)
			}
		})
	}
}

func TestClientResolveVideo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/accounts:signInWithPassword", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != "test-api-key" {
			t.Fatalf("unexpected API key: %q", r.URL.Query().Get("key"))
		}
		var req firebaseSignInRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode sign-in: %v", err)
		}
		if req.Email != "player@example.com" || req.Password != "secret" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"INVALID_PASSWORD"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"idToken":"tok-123","localId":"uid-owner","email":"player@example.com","refreshToken":"ref-1","expiresIn":"3600"}`))
	})
	mux.HandleFunc("/v1/projects/test-proj/databases/(default)/documents/recordingSessions/VbmQWcfF5qwkouckdD9s", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{
			"name": "projects/test-proj/databases/(default)/documents/recordingSessions/VbmQWcfF5qwkouckdD9s",
			"fields": {
				"recordingSessionUrl": {"stringValue": "` + samplePlaylistURL + `"},
				"clubName": {"stringValue": "Padel Arena"},
				"courtName": {"stringValue": "Court 4"},
				"startTime": {"integerValue": "1782840600000"},
				"duration": {"integerValue": "5400000"},
				"status": {"stringValue": "COMPLETED"}
			}
		}`))
	})
	mux.HandleFunc("/v1/projects/test-proj/databases/(default)/documents/recordingSessions/missing123", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/v1/projects/test-proj/databases/(default)/documents/recordingSessions/forbidden1", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/v1/projects/test-proj/databases/(default)/documents/recordingSessions/notready12", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"name":".../notready12","fields":{"status":{"stringValue":"PROCESSING"}}}`))
	})
	mux.HandleFunc("/v1/projects/test-proj/databases/(default)/documents/recordingSessions/coldarch123", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"name": "projects/test-proj/databases/(default)/documents/recordingSessions/coldarch123",
			"fields": {
				"recordingSessionUrl": {"stringValue": "` + samplePlaylistURL + `"},
				"status": {"stringValue": "COMPLETED"},
				"mediaStorage": {
					"mapValue": {
						"fields": {
							"status": {"stringValue": "COLD"},
							"archive": {
								"mapValue": {
									"fields": {
										"bucket": {"stringValue": "svila-cold-archive-prod"}
									}
								}
							}
						}
					}
				}
			}
		}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(ClientOptions{
		APIKey:           "test-api-key",
		ProjectID:        "test-proj",
		IdentityBaseURL:  srv.URL + "/v1",
		FirestoreBaseURL: srv.URL + "/v1",
		HTTPClient:       srv.Client(),
	})

	var progressSteps []string
	res, err := client.ResolveVideo(
		context.Background(),
		Credentials{Email: "player@example.com", Password: "secret"},
		"https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s",
		ResolveOptions{
			TitleTemplate: "{club} - {court} ({dd}.{mm}.{yyyy})",
			OnProgress:    func(s string) { progressSteps = append(progressSteps, s) },
		},
	)
	if err != nil {
		t.Fatalf("ResolveVideo failed: %v", err)
	}
	if res.VideoID != "VbmQWcfF5qwkouckdD9s" || res.PlaylistURL != samplePlaylistURL || res.MatchDate != "2026-06-30" {
		t.Fatalf("unexpected ResolvedVideo: %+v", res)
	}
	if res.Title != "Padel Arena - Court 4 (30.06.2026)" {
		t.Fatalf("unexpected Title: %q", res.Title)
	}
	if len(progressSteps) < 4 {
		t.Fatalf("expected multiple progress messages, got %v", progressSteps)
	}

	// Error paths
	if _, err := client.ResolveVideo(context.Background(), Credentials{}, "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s", ResolveOptions{}); !errors.Is(err, ErrMissingCredentials) {
		t.Fatalf("expected ErrMissingCredentials, got %v", err)
	}
	if _, err := client.ResolveVideo(context.Background(), Credentials{Email: "player@example.com", Password: "wrong"}, "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s", ResolveOptions{}); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed, got %v", err)
	}
	if _, err := client.ResolveVideo(context.Background(), Credentials{Email: "player@example.com", Password: "secret"}, "https://app.svila.ai/videos/missing123", ResolveOptions{}); !errors.Is(err, ErrVideoNotFound) {
		t.Fatalf("expected ErrVideoNotFound, got %v", err)
	}
	if _, err := client.ResolveVideo(context.Background(), Credentials{Email: "player@example.com", Password: "secret"}, "https://app.svila.ai/videos/forbidden1", ResolveOptions{}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied, got %v", err)
	}
	if _, err := client.ResolveVideo(context.Background(), Credentials{Email: "player@example.com", Password: "secret"}, "https://app.svila.ai/videos/notready12", ResolveOptions{}); !errors.Is(err, ErrPlaylistNotReady) {
		t.Fatalf("expected ErrPlaylistNotReady, got %v", err)
	}
	if _, err := client.ResolveVideo(context.Background(), Credentials{Email: "player@example.com", Password: "secret"}, "https://app.svila.ai/videos/coldarch123", ResolveOptions{}); !errors.Is(err, ErrColdArchived) {
		t.Fatalf("expected ErrColdArchived, got %v", err)
	} else if !strings.Contains(strings.ToLower(err.Error()), "cold archive") || !strings.Contains(strings.ToLower(err.Error()), "restore") {
		t.Fatalf("expected user-friendly cold archive message, got %q", err.Error())
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.ResolveVideo(canceledCtx, Credentials{Email: "player@example.com", Password: "secret"}, "https://app.svila.ai/videos/VbmQWcfF5qwkouckdD9s", ResolveOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestClientListRecordings(t *testing.T) {
	fixedNow := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	t.Run("owned_and_shared_merged_deduped_sorted", func(t *testing.T) {
		var sawOwned, sawShared bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/accounts:signInWithPassword" {
				_, _ = w.Write([]byte(`{"idToken":"tok-lib","localId":"uid-owner","email":"u@example.com","expiresIn":"3600"}`))
				return
			}
			if r.URL.Path != "/v1/projects/test-proj/databases/(default)/documents:runQuery" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer tok-lib" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyStr := string(bodyBytes)

			var parsed map[string]any
			if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
				t.Fatalf("invalid runQuery JSON: %v", err)
			}
			sq := parsed["structuredQuery"].(map[string]any)
			if _, ok := sq["limit"].(float64); !ok {
				t.Fatalf("expected numeric limit in structuredQuery, got %T", sq["limit"])
			}

			if strings.Contains(bodyStr, `"fieldPath":"userId"`) && strings.Contains(bodyStr, `"NOT_IN"`) {
				sawOwned = true
				_, _ = w.Write([]byte(`[
					{"document":{"name":"projects/test-proj/databases/(default)/documents/recordingSessions/ownedOlder","fields":{
						"sessionName":{"stringValue":"Morning Match"},
						"recordingSessionUrl":{"stringValue":"https://cdn2.smartcourt.ai/club/2026-06-29/ownedOlder/modified_playlist.m3u8"},
						"status":{"stringValue":"COMPLETED"},
						"startTime":{"integerValue":"1782720000000"},
						"clubName":{"stringValue":"Club One"},
						"deviceName":{"stringValue":"Court 1"}
					}}},
					{"document":{"name":"projects/test-proj/databases/(default)/documents/recordingSessions/processingVid","fields":{
						"status":{"stringValue":"PROCESSING"},
						"createdAt":{"integerValue":"1782880000000"}
					}}}
				]`))
				return
			}
			if strings.Contains(bodyStr, `"fieldPath":"sharedWith"`) && strings.Contains(bodyStr, `"ARRAY_CONTAINS"`) {
				sawShared = true
				_, _ = w.Write([]byte(`[
					{"document":{"name":"projects/test-proj/databases/(default)/documents/recordingSessions/ownedOlder","fields":{
						"sessionName":{"stringValue":"Duplicate Shared Name"},
						"recordingSessionUrl":{"stringValue":"https://cdn2.smartcourt.ai/club/2026-06-29/ownedOlder/modified_playlist.m3u8"},
						"status":{"stringValue":"COMPLETED"},
						"startTime":{"integerValue":"1782720000000"}
					}}},
					{"document":{"name":"projects/test-proj/databases/(default)/documents/recordingSessions/sharedNewest","fields":{
						"sessionName":{"stringValue":"Shared Match"},
						"recordingSessionUrl":{"stringValue":"https://cdn2.smartcourt.ai/club/2026-06-30/sharedNewest/modified_playlist.m3u8"},
						"status":{"stringValue":"COMPLETED"},
						"startTime":{"integerValue":"1782840600000"},
						"courtName":{"stringValue":"Center Court"}
					}}}
				]`))
				return
			}
			t.Fatalf("unexpected runQuery payload: %s", bodyStr)
		}))
		defer srv.Close()

		client := NewClient(ClientOptions{
			ProjectID:        "test-proj",
			IdentityBaseURL:  srv.URL + "/v1",
			FirestoreBaseURL: srv.URL + "/v1",
			HTTPClient:       srv.Client(),
			Now:              func() time.Time { return fixedNow },
		})

		res, err := client.ListRecordings(context.Background(), Credentials{Email: "u@example.com", Password: "pw"}, LibraryListOptions{Limit: 10})
		if err != nil {
			t.Fatalf("ListRecordings failed: %v", err)
		}
		if !sawOwned || !sawShared {
			t.Fatalf("expected both owned and shared queries, got owned=%v shared=%v", sawOwned, sawShared)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("unexpected warnings: %v", res.Warnings)
		}
		if len(res.Items) != 3 {
			t.Fatalf("expected 3 deduped items, got %d: %+v", len(res.Items), res.Items)
		}
		if res.Items[0].VideoID != "processingVid" || res.Items[0].Playable {
			t.Fatalf("expected newest item first and unplayable, got %+v", res.Items[0])
		}
		if res.Items[1].VideoID != "sharedNewest" || !res.Items[1].Shared || !res.Items[1].Playable {
			t.Fatalf("expected sharedNewest second as shared+playable, got %+v", res.Items[1])
		}
		if res.Items[2].VideoID != "ownedOlder" || res.Items[2].Shared || res.Items[2].Title != "Morning Match" {
			t.Fatalf("expected ownedOlder third with owned copy preserved, got %+v", res.Items[2])
		}
	})

	t.Run("empty_results_and_fallback_and_shared_warning", func(t *testing.T) {
		var queryCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/accounts:signInWithPassword" {
				_, _ = w.Write([]byte(`{"idToken":"tok-lib","localId":"uid-owner","email":"u@example.com","expiresIn":"3600"}`))
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyStr := string(bodyBytes)
			n := queryCount.Add(1)
			if n == 1 && strings.Contains(bodyStr, `"NOT_IN"`) {
				// Simulate Firestore FAILED_PRECONDITION on composite query -> triggers fallback.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"requires index"}}`))
				return
			}
			if strings.Contains(bodyStr, `"fieldPath":"userId"`) {
				_, _ = w.Write([]byte(`[
					{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/deletedVid","fields":{"status":{"stringValue":"DELETED"}}}},
					{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/validOwned","fields":{"status":{"stringValue":"COMPLETED"},"recordingSessionUrl":{"stringValue":"` + samplePlaylistURL + `"}}}}
				]`))
				return
			}
			// Shared query fails with 500 -> should warn gracefully without failing owned results.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"status":"INTERNAL","message":"boom"}}`))
		}))
		defer srv.Close()

		client := NewClient(ClientOptions{
			ProjectID:        "p",
			IdentityBaseURL:  srv.URL + "/v1",
			FirestoreBaseURL: srv.URL + "/v1",
			HTTPClient:       srv.Client(),
			Now:              func() time.Time { return fixedNow },
		})

		res, err := client.ListRecordings(context.Background(), Credentials{Email: "u@example.com", Password: "pw"}, LibraryListOptions{})
		if err != nil {
			t.Fatalf("expected fallback+partial success, got err: %v", err)
		}
		if len(res.Items) != 1 || res.Items[0].VideoID != "validOwned" {
			t.Fatalf("expected 1 validOwned item (DELETED filtered), got %+v", res.Items)
		}
		if len(res.Warnings) != 1 {
			t.Fatalf("expected 1 shared warning, got %v", res.Warnings)
		}
	})

	t.Run("empty_runquery_readtime_row", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/accounts:signInWithPassword" {
				_, _ = w.Write([]byte(`{"idToken":"tok-lib","localId":"uid-owner","email":"u@example.com","expiresIn":"3600"}`))
				return
			}
			_, _ = w.Write([]byte(`[{"readTime":"2026-07-01T12:00:00Z"}]`))
		}))
		defer srv.Close()

		client := NewClient(ClientOptions{
			ProjectID:        "p",
			IdentityBaseURL:  srv.URL + "/v1",
			FirestoreBaseURL: srv.URL + "/v1",
			HTTPClient:       srv.Client(),
			Now:              func() time.Time { return fixedNow },
		})
		res, err := client.ListRecordings(context.Background(), Credentials{Email: "u@example.com", Password: "pw"}, LibraryListOptions{ExcludeShared: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(res.Items) != 0 || len(res.Warnings) != 0 {
			t.Fatalf("expected empty library result, got %+v", res)
		}
	})

	t.Run("cold_archived_recording_marked_unplayable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/accounts:signInWithPassword" {
				_, _ = w.Write([]byte(`{"idToken":"tok-lib","localId":"uid-owner","email":"u@example.com","expiresIn":"3600"}`))
				return
			}
			_, _ = w.Write([]byte(`[
				{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/coldArch01","fields":{
					"status":{"stringValue":"COMPLETED"},
					"recordingSessionUrl":{"stringValue":"` + samplePlaylistURL + `"},
					"clubName":{"stringValue":"Archive Club"},
					"mediaStorage":{"mapValue":{"fields":{
						"status":{"stringValue":"COLD"},
						"archive":{"mapValue":{"fields":{"bucket":{"stringValue":"svila-cold-archive-prod"}}}}
					}}}
				}}}
			]`))
		}))
		defer srv.Close()

		client := NewClient(ClientOptions{
			ProjectID:        "p",
			IdentityBaseURL:  srv.URL + "/v1",
			FirestoreBaseURL: srv.URL + "/v1",
			HTTPClient:       srv.Client(),
			Now:              func() time.Time { return fixedNow },
		})
		res, err := client.ListRecordings(context.Background(), Credentials{Email: "u@example.com", Password: "pw"}, LibraryListOptions{ExcludeShared: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(res.Items) != 1 {
			t.Fatalf("expected 1 item, got %d", len(res.Items))
		}
		item := res.Items[0]
		if item.VideoID != "coldArch01" {
			t.Fatalf("unexpected VideoID: %q", item.VideoID)
		}
		if item.Playable {
			t.Fatal("expected cold-archived item to have Playable=false")
		}
		if item.PlaylistURL != "" {
			t.Fatalf("expected dead PlaylistURL cleared, got %q", item.PlaylistURL)
		}
		if item.MediaStorageStatus != "COLD" || !item.IsColdArchived() {
			t.Fatalf("expected MediaStorageStatus=COLD and IsColdArchived()=true, got %q / %v", item.MediaStorageStatus, item.IsColdArchived())
		}
		if item.MatchDate != "2026-06-30" {
			t.Fatalf("expected MatchDate=2026-06-30 derived from recordingSessionUrl, got %q", item.MatchDate)
		}
	})

	t.Run("include_active_returns_active_unplayable_and_excludes_upcoming", func(t *testing.T) {
		var sawOwnedNoActiveExclude bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/accounts:signInWithPassword" {
				_, _ = w.Write([]byte(`{"idToken":"tok-lib","localId":"uid-owner","email":"u@example.com","expiresIn":"3600"}`))
				return
			}
			if r.URL.Path == "/v1/projects/p/databases/(default)/documents/recordingSessions/activeVid01" {
				_, _ = w.Write([]byte(`{
					"name": "projects/p/databases/(default)/documents/recordingSessions/activeVid01",
					"fields": {
						"status": {"stringValue": "ACTIVE"},
						"recordingSessionUrl": {"stringValue": "` + samplePlaylistURL + `"}
					}
				}`))
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyStr := string(bodyBytes)
			if strings.Contains(bodyStr, `"fieldPath":"userId"`) {
				sawOwnedNoActiveExclude = !strings.Contains(bodyStr, `"ACTIVE"`)
				_, _ = w.Write([]byte(`[
					{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/activeVid01","fields":{
						"status":{"stringValue":"ACTIVE"},
						"recordingSessionUrl":{"stringValue":"` + samplePlaylistURL + `"},
						"startTime":{"integerValue":"1782907200000"},
						"clubName":{"stringValue":"Live Club"}
					}}},
					{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/upcomingVid01","fields":{
						"status":{"stringValue":"UPCOMING"},
						"startTime":{"integerValue":"1782914400000"}
					}}}
				]`))
				return
			}
			_, _ = w.Write([]byte(`[
				{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/sharedUpcoming","fields":{
					"status":{"stringValue":"UPCOMING"}
				}}},
				{"document":{"name":"projects/p/databases/(default)/documents/recordingSessions/sharedActive01","fields":{
					"status":{"stringValue":"ACTIVE"},
					"startTime":{"integerValue":"1782903600000"}
				}}}
			]`))
		}))
		defer srv.Close()

		client := NewClient(ClientOptions{
			ProjectID:        "p",
			IdentityBaseURL:  srv.URL + "/v1",
			FirestoreBaseURL: srv.URL + "/v1",
			HTTPClient:       srv.Client(),
			Now:              func() time.Time { return fixedNow },
		})

		res, err := client.ListRecordings(context.Background(), Credentials{Email: "u@example.com", Password: "pw"}, LibraryListOptions{
			IncludeActive: true,
		})
		if err != nil {
			t.Fatalf("ListRecordings IncludeActive failed: %v", err)
		}
		if !sawOwnedNoActiveExclude {
			t.Fatal("expected IncludeActive query not to exclude ACTIVE in Firestore NOT_IN")
		}
		if len(res.Items) != 2 {
			t.Fatalf("expected 2 ACTIVE items (UPCOMING excluded), got %d: %+v", len(res.Items), res.Items)
		}
		if res.Items[0].VideoID != "activeVid01" || !res.Items[0].IsActiveRecording() || res.Items[0].Playable || res.Items[0].PlaylistURL != "" {
			t.Fatalf("expected activeVid01 to be active and unplayable, got %+v", res.Items[0])
		}
		if res.Items[1].VideoID != "sharedActive01" || !res.Items[1].Shared || !res.Items[1].IsActiveRecording() || res.Items[1].Playable {
			t.Fatalf("expected sharedActive01 to be shared active and unplayable, got %+v", res.Items[1])
		}

		// ResolveVideo must reject ACTIVE recordings with ErrRecordingActive even if a URL field is present.
		if _, err := client.ResolveVideo(context.Background(), Credentials{Email: "u@example.com", Password: "pw"}, "https://app.svila.ai/videos/activeVid01", ResolveOptions{}); !errors.Is(err, ErrRecordingActive) {
			t.Fatalf("expected ErrRecordingActive for ACTIVE session, got %v", err)
		}
	})
}
