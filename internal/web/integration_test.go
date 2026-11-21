package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/svila"
)

type testLibraryStub struct {
	calls atomic.Int32
	fn    func(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error)
}

func (l *testLibraryStub) ListRecordings(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error) {
	l.calls.Add(1)
	return l.fn(ctx, creds, opts)
}

func TestLibraryBrowserBadgesCachingAndQueue(t *testing.T) {
	ctx := context.Background()

	var libMode atomic.Value
	libMode.Store("normal")
	startTime := time.Date(2026, 11, 20, 19, 30, 0, 0, time.UTC)

	libStub := &testLibraryStub{
		fn: func(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error) {
			if creds.Email == "" || creds.Password == "" {
				return nil, svila.ErrMissingCredentials
			}
			switch libMode.Load().(string) {
			case "denied":
				return nil, svila.ErrAccessDenied
			case "auth_failed":
				return nil, svila.ErrAuthFailed
			}
			return &svila.LibraryResult{
				Warnings: []string{"Shared matches omitted temporarily."},
				Items: []svila.LibraryItem{
					{
						VideoID:         "vid_queued_01",
						CanonicalURL:    "https://app.svila.ai/videos/vid_queued_01",
						Playable:        true,
						MatchDate:       "2026-11-20",
						ClubName:        "Padel Club",
						CourtName:       "Court 1",
						DurationSeconds: 3600,
						StartTime:       &startTime,
						ThumbnailURL:    "https://cdn.smartcourt.ai/thumb1.jpg",
						Metadata: svila.MatchMetadata{
							VideoID:         "vid_queued_01",
							ClubName:        "Padel Club",
							CourtName:       "Court 1",
							DurationSeconds: 3600,
							StartTime:       &startTime,
						},
					},
					{
						VideoID:      "vid_youtube_02",
						CanonicalURL: "https://app.svila.ai/videos/vid_youtube_02",
						Playable:     true,
						MatchDate:    "2026-11-19",
						ClubName:     "Club Norte",
						CourtName:    "Center",
						Shared:       true,
						Metadata: svila.MatchMetadata{
							VideoID:     "vid_youtube_02",
							SessionName: "Finals Night",
							ClubName:    "Club Norte",
							CourtName:   "Center",
						},
					},
					{
						VideoID:      "vid_dl_only_03",
						CanonicalURL: "https://app.svila.ai/videos/vid_dl_only_03",
						Playable:     true,
						MatchDate:    "2026-11-18",
						Metadata:     svila.MatchMetadata{VideoID: "vid_dl_only_03"},
					},
					{
						VideoID:      "vid_ready_04",
						CanonicalURL: "https://app.svila.ai/videos/vid_ready_04",
						Playable:     true,
						MatchDate:    "2026-11-17",
						Metadata:     svila.MatchMetadata{VideoID: "vid_ready_04"},
					},
					{
						VideoID:      "vid_proc_05",
						CanonicalURL: "https://app.svila.ai/videos/vid_proc_05",
						Playable:     false,
						MatchDate:    "2026-11-21",
						Metadata:     svila.MatchMetadata{VideoID: "vid_proc_05"},
					},
					{
						VideoID:      "vid_fresh_06",
						CanonicalURL: "https://app.svila.ai/videos/vid_fresh_06",
						Playable:     true,
						MatchDate:    "2026-11-21",
						ClubName:     "Sava Padel",
						CourtName:    "Court 3",
						ThumbnailURL: "javascript:alert(1)", // must be stripped!
						Metadata: svila.MatchMetadata{
							VideoID:   "vid_fresh_06",
							ClubName:  "Sava Padel",
							CourtName: "Court 3",
						},
					},
					{
						VideoID:            "vid_cold_07",
						CanonicalURL:       "https://app.svila.ai/videos/vid_cold_07",
						Playable:           false,
						MatchDate:          "2026-10-15",
						ClubName:           "Archive Club",
						CourtName:          "Court 5",
						MediaStorageStatus: "COLD",
						Metadata: svila.MatchMetadata{
							VideoID:            "vid_cold_07",
							ClubName:           "Archive Club",
							CourtName:          "Court 5",
							MediaStorageStatus: "COLD",
						},
					},
				},
			}, nil
		},
	}

	env := newTestEnvWith(t, testEnvOptions{
		setup: func(_ *testEnv, _ *jobs.ManagerConfig, deps *Dependencies) {
			deps.Library = libStub
		},
	})
	store := env.store
	owner := env.owner
	srv := env.server
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	// 1. Unconfigured Svila credentials shows prompt without calling LibraryProvider.
	reqUnconf := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqUnconf.AddCookie(cookie)
	recUnconf := httptest.NewRecorder()
	srv.ServeHTTP(recUnconf, reqUnconf)
	if recUnconf.Code != http.StatusOK || !strings.Contains(recUnconf.Body.String(), "Credentials needed") {
		t.Fatalf("expected unconfigured prompt, got %d", recUnconf.Code)
	}
	if libStub.calls.Load() != 0 {
		t.Fatalf("expected 0 LibraryProvider calls when unconfigured, got %d", libStub.calls.Load())
	}

	// 2. Seed existing jobs covering In Queue, Already on YouTube, and Downloaded/Ready.
	if _, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid_queued_01",
		SvilaVideoID:  "vid_queued_01",
		Title:         "Queued Match",
		UploadEnabled: true,
	}, false); err != nil {
		t.Fatal(err)
	}
	jYT, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid_youtube_02",
		SvilaVideoID:  "vid_youtube_02",
		Title:         "Finals Night",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobUploadComplete(ctx, jYT.ID, "yt_123", "https://www.youtube.com/watch?v=yt_123", true, "", "Checking…", "{}", `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobYouTubeProcessing(ctx, jYT.ID, db.JobStatusCompleted, "Done", `{"playable":true}`, true); err != nil {
		t.Fatal(err)
	}
	jDL, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid_dl_only_03",
		SvilaVideoID:  "vid_dl_only_03",
		Title:         "Downloaded Match",
		UploadEnabled: false,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobStage(ctx, jDL.ID, db.JobStatusCompleted, "Downloaded", `{}`, true); err != nil {
		t.Fatal(err)
	}
	jReady, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid_ready_04",
		SvilaVideoID:  "vid_ready_04",
		Title:         "Ready Match",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobStage(ctx, jReady.ID, db.JobStatusReady, "Ready to upload", `{}`, false); err != nil {
		t.Fatal(err)
	}

	// Save Svila credentials via Settings POST -> invalidates cache and enables library.
	saveForm := url.Values{
		"svila_email":               {"player@svila.test"},
		"svila_password":            {"svila-pass-1"},
		"default_title_template":    {"padel {dd}.{mm}.{yyyy}"},
		"default_description":       {"Padel match."},
		"default_privacy":           {"private"},
		"default_upload_enabled":    {"1"},
		"youtube_testing_mode_warn": {"1"},
		"push_youtube_mode":         {"playable"},
		"mp4_retention_mode":        {"keep"},
		"mp4_retention_days":        {"14"},
		"min_free_disk_gb":          {"5"},
		"download_concurrency":      {"16"},
		"download_max_mbps":         {"700"},
	}
	saveReq := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(saveForm.Encode()))
	saveReq.AddCookie(cookie)
	saveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveRec := httptest.NewRecorder()
	srv.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusSeeOther {
		t.Fatalf("settings POST expected 303, got %d", saveRec.Code)
	}

	// 3. Load /library -> verify badges, warnings, thumbnail sanitization, and cache hit on repeat load.
	reqLib := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqLib.AddCookie(cookie)
	recLib := httptest.NewRecorder()
	srv.ServeHTTP(recLib, reqLib)
	body := recLib.Body.String()
	if recLib.Code != http.StatusOK {
		t.Fatalf("GET /library expected 200, got %d", recLib.Code)
	}
	for _, want := range []string{
		"In Queue",
		"Already on YouTube",
		"Downloaded",
		"Ready to upload",
		"Processing on Svila",
		"Cold archive",
		"Restore this recording in Svila before downloading",
		"Restore in Svila",
		"Finals Night",
		"Shared matches omitted temporarily.",
		"https://cdn.smartcourt.ai/thumb1.jpg",
		"Watch on YouTube",
		"View transfer",
		"Queue again",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /library missing %q", want)
		}
	}
	coldCardHTML := extractLibraryItemCardHTML(t, body, "vid_cold_07")
	if !strings.Contains(coldCardHTML, "Cold archive") ||
		!strings.Contains(coldCardHTML, "chip-amber-muted") ||
		!strings.Contains(coldCardHTML, "library-item-archived") ||
		!strings.Contains(coldCardHTML, "Restore in Svila") {
		t.Fatalf("unexpected cold archive card HTML: %s", coldCardHTML)
	}
	if strings.Contains(coldCardHTML, "/api/library/queue") || strings.Contains(coldCardHTML, ">Queue<") || strings.Contains(coldCardHTML, ">Queue download<") {
		t.Fatalf("cold archive card must not contain a Queue button: %s", coldCardHTML)
	}
	if strings.Contains(body, "javascript:alert(1)") {
		t.Fatal("unsafe non-HTTPS thumbnail URL must not be rendered")
	}
	if libStub.calls.Load() != 1 {
		t.Fatalf("expected 1 LibraryProvider call, got %d", libStub.calls.Load())
	}

	// Second GET /library uses cache (no extra LibraryProvider call).
	reqLib2 := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqLib2.AddCookie(cookie)
	srv.ServeHTTP(httptest.NewRecorder(), reqLib2)
	if libStub.calls.Load() != 1 {
		t.Fatalf("expected cached library result (1 call), got %d", libStub.calls.Load())
	}

	// GET /partials/library?refresh=1 bypasses cache.
	reqRefresh := httptest.NewRequest(http.MethodGet, "/partials/library?refresh=1", nil)
	reqRefresh.AddCookie(cookie)
	reqRefresh.Header.Set("HX-Request", "true")
	recRefresh := httptest.NewRecorder()
	srv.ServeHTTP(recRefresh, reqRefresh)
	if recRefresh.Code != http.StatusOK || !strings.Contains(recRefresh.Body.String(), `id="library-content"`) {
		t.Fatalf("expected 200 library partial, got %d", recRefresh.Code)
	}
	if libStub.calls.Load() != 2 {
		t.Fatalf("expected 2 LibraryProvider calls after refresh=1, got %d", libStub.calls.Load())
	}

	// Updating Svila password in Settings invalidates cache -> next GET /library fetches again.
	saveForm.Set("svila_password", "svila-pass-2")
	saveReq2 := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(saveForm.Encode()))
	saveReq2.AddCookie(cookie)
	saveReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.ServeHTTP(httptest.NewRecorder(), saveReq2)

	reqAPI := httptest.NewRequest(http.MethodGet, "/api/library", nil)
	reqAPI.AddCookie(cookie)
	recAPI := httptest.NewRecorder()
	srv.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK || libStub.calls.Load() != 3 {
		t.Fatalf("expected 200 /api/library and 3 calls after settings invalidation, got code=%d calls=%d", recAPI.Code, libStub.calls.Load())
	}
	var apiResp struct {
		Configured bool              `json:"configured"`
		Items      []libraryItemJSON `json:"items"`
		Warnings   []string          `json:"warnings"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &apiResp); err != nil {
		t.Fatalf("decode /api/library JSON: %v", err)
	}
	if !apiResp.Configured || len(apiResp.Items) != 7 || len(apiResp.Warnings) != 1 {
		t.Fatalf("unexpected /api/library payload: %+v", apiResp)
	}
	var foundColdAPI bool
	for _, it := range apiResp.Items {
		if it.VideoID == "vid_cold_07" {
			foundColdAPI = true
			if it.Playable || it.CanQueue || !it.ColdArchived || it.MediaStorageStatus != "COLD" ||
				it.StatusKind != "cold_archive" || it.BadgeLabel != "Cold archive" {
				t.Fatalf("unexpected cold archive /api/library item: %+v", it)
			}
		}
	}
	if !foundColdAPI {
		t.Fatal("missing vid_cold_07 in /api/library response")
	}

	// 4. One-tap POST /api/library/queue on fresh match returns 201 + card flipped to In Queue + OOB feedback.
	qForm := url.Values{
		"url":      {"https://app.svila.ai/videos/vid_fresh_06"},
		"video_id": {"vid_fresh_06"},
	}
	qReq := httptest.NewRequest(http.MethodPost, "/api/library/queue", strings.NewReader(qForm.Encode()))
	qReq.AddCookie(cookie)
	qReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	qReq.Header.Set("HX-Request", "true")
	qRec := httptest.NewRecorder()
	srv.ServeHTTP(qRec, qReq)
	if qRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 queuing fresh match, got %d (%s)", qRec.Code, qRec.Body.String())
	}
	qBody := qRec.Body.String()
	if !strings.Contains(qBody, `id="library-item-vid_fresh_06"`) ||
		!strings.Contains(qBody, "In Queue") ||
		!strings.Contains(qBody, `id="library-feedback"`) {
		t.Fatalf("unexpected library queue HTMX response: %s", qBody)
	}

	// Duplicate click on active vid_fresh_06 returns 409 Conflict with In Queue card and alert.
	qDupReq := httptest.NewRequest(http.MethodPost, "/api/library/queue", strings.NewReader(qForm.Encode()))
	qDupReq.AddCookie(cookie)
	qDupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	qDupReq.Header.Set("HX-Request", "true")
	qDupRec := httptest.NewRecorder()
	srv.ServeHTTP(qDupRec, qDupReq)
	if qDupRec.Code != http.StatusConflict || !strings.Contains(qDupRec.Body.String(), "Transfer already in progress") {
		t.Fatalf("expected 409 conflict on duplicate queue, got %d %s", qDupRec.Code, qDupRec.Body.String())
	}

	// 5. Graceful fallback on Firestore permission error -> HTML page still returns 200 with link to `/`, API returns 502.
	libMode.Store("denied")
	reqErrHTML := httptest.NewRequest(http.MethodGet, "/library?refresh=1", nil)
	reqErrHTML.AddCookie(cookie)
	recErrHTML := httptest.NewRecorder()
	srv.ServeHTTP(recErrHTML, reqErrHTML)
	if recErrHTML.Code != http.StatusOK ||
		!strings.Contains(recErrHTML.Body.String(), "Could not load Svila library") ||
		!strings.Contains(recErrHTML.Body.String(), "Queue a match by link") {
		t.Fatalf("expected graceful 200 fallback on Firestore error, got %d", recErrHTML.Code)
	}

	reqErrAPI := httptest.NewRequest(http.MethodGet, "/api/library?refresh=1", nil)
	reqErrAPI.AddCookie(cookie)
	recErrAPI := httptest.NewRecorder()
	srv.ServeHTTP(recErrAPI, reqErrAPI)
	if recErrAPI.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 from /api/library on Firestore error, got %d", recErrAPI.Code)
	}
}

func extractLibraryItemCardHTML(t *testing.T, body, videoID string) string {
	t.Helper()
	marker := `id="library-item-` + videoID + `"`
	idx := strings.Index(body, marker)
	if idx == -1 {
		t.Fatalf("library card %q not found in response", marker)
	}
	start := strings.LastIndex(body[:idx], "<article")
	if start == -1 {
		t.Fatalf("opening <article> for %q not found", marker)
	}
	endRel := strings.Index(body[start:], "</article>")
	if endRel == -1 {
		t.Fatalf("closing </article> for %q not found", marker)
	}
	return body[start : start+endRel+len("</article>")]
}

func TestLibraryColdArchiveDisplayAndLocalJobPrecedence(t *testing.T) {
	ctx := context.Background()
	libStub := &testLibraryStub{
		fn: func(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error) {
			return &svila.LibraryResult{
				Items: []svila.LibraryItem{
					{
						VideoID:            "cold_only_lower",
						CanonicalURL:       "https://app.svila.ai/videos/cold_only_lower",
						Playable:           true, // even if caller forgot to clear Playable, view model must treat cold as non-queueable
						MatchDate:          "2026-09-01",
						MediaStorageStatus: "cold",
						Metadata: svila.MatchMetadata{
							VideoID:            "cold_only_lower",
							SessionName:        "Archived Lowercase Match",
							MediaStorageStatus: "cold",
						},
					},
					{
						VideoID:            "cold_in_queue",
						CanonicalURL:       "https://app.svila.ai/videos/cold_in_queue",
						Playable:           false,
						MatchDate:          "2026-09-02",
						MediaStorageStatus: "COLD",
						Metadata: svila.MatchMetadata{
							VideoID:            "cold_in_queue",
							SessionName:        "Cold Queued Match",
							MediaStorageStatus: "COLD",
						},
					},
					{
						VideoID:            "cold_on_yt",
						CanonicalURL:       "https://app.svila.ai/videos/cold_on_yt",
						Playable:           false,
						MatchDate:          "2026-09-03",
						MediaStorageStatus: "COLD",
						Metadata: svila.MatchMetadata{
							VideoID:            "cold_on_yt",
							SessionName:        "Cold YouTube Match",
							MediaStorageStatus: "COLD",
						},
					},
					{
						VideoID:            "cold_downloaded",
						CanonicalURL:       "https://app.svila.ai/videos/cold_downloaded",
						Playable:           false,
						MatchDate:          "2026-09-04",
						MediaStorageStatus: "COLD",
						Metadata: svila.MatchMetadata{
							VideoID:            "cold_downloaded",
							SessionName:        "Cold Downloaded Match",
							MediaStorageStatus: "COLD",
						},
					},
				},
			}, nil
		},
	}

	env := newTestEnvWith(t, testEnvOptions{
		setup: func(_ *testEnv, _ *jobs.ManagerConfig, deps *Dependencies) {
			deps.Library = libStub
		},
	})
	store := env.store
	owner := env.owner
	srv := env.server

	encPass, err := env.sealer.EncryptString("svila-secret")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := store.GetUserSettings(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings.SvilaEmail = "player@svila.test"
	settings.SvilaPasswordEnc = encPass
	if err := store.UpdateUserSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}

	// Seed local jobs for three cold-archived recordings.
	if _, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/cold_in_queue",
		SvilaVideoID:  "cold_in_queue",
		Title:         "Cold Queued Match",
		UploadEnabled: true,
	}, false); err != nil {
		t.Fatal(err)
	}

	jYT, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/cold_on_yt",
		SvilaVideoID:  "cold_on_yt",
		Title:         "Cold YouTube Match",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobUploadComplete(ctx, jYT.ID, "yt_cold_1", "https://www.youtube.com/watch?v=yt_cold_1", true, "", "Checking…", "{}", `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobYouTubeProcessing(ctx, jYT.ID, db.JobStatusCompleted, "Done", `{"playable":true}`, true); err != nil {
		t.Fatal(err)
	}

	jDL, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/cold_downloaded",
		SvilaVideoID:  "cold_downloaded",
		Title:         "Cold Downloaded Match",
		UploadEnabled: false,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobStage(ctx, jDL.ID, db.JobStatusCompleted, "Downloaded", `{}`, true); err != nil {
		t.Fatal(err)
	}

	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	req := httptest.NewRequest(http.MethodGet, "/library", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /library expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()

	coldCard := extractLibraryItemCardHTML(t, body, "cold_only_lower")
	if !strings.Contains(coldCard, "Cold archive") ||
		!strings.Contains(coldCard, "chip-amber-muted") ||
		!strings.Contains(coldCard, "Restore this recording in Svila before downloading") ||
		!strings.Contains(coldCard, "Restore in Svila") {
		t.Fatalf("expected cold archive badge and restore hint in card: %s", coldCard)
	}
	if strings.Contains(coldCard, "/api/library/queue") || strings.Contains(coldCard, ">Queue") {
		t.Fatalf("cold archive card must hide Queue button: %s", coldCard)
	}

	queueCard := extractLibraryItemCardHTML(t, body, "cold_in_queue")
	if !strings.Contains(queueCard, "In Queue") || strings.Contains(queueCard, "/api/library/queue") {
		t.Fatalf("expected In Queue badge without Queue button: %s", queueCard)
	}

	ytCard := extractLibraryItemCardHTML(t, body, "cold_on_yt")
	if !strings.Contains(ytCard, "Already on YouTube") || !strings.Contains(ytCard, "Watch on YouTube") || strings.Contains(ytCard, "Queue again") {
		t.Fatalf("expected Already on YouTube badge without Queue again button: %s", ytCard)
	}

	dlCard := extractLibraryItemCardHTML(t, body, "cold_downloaded")
	if !strings.Contains(dlCard, "Downloaded") || strings.Contains(dlCard, "Queue again") {
		t.Fatalf("expected Downloaded badge without Queue again button: %s", dlCard)
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/api/library", nil)
	reqAPI.AddCookie(cookie)
	recAPI := httptest.NewRecorder()
	srv.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("GET /api/library expected 200, got %d", recAPI.Code)
	}
	var apiResp struct {
		Items []libraryItemJSON `json:"items"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &apiResp); err != nil {
		t.Fatalf("decode /api/library: %v", err)
	}
	byID := make(map[string]libraryItemJSON, len(apiResp.Items))
	for _, it := range apiResp.Items {
		byID[it.VideoID] = it
	}
	if it := byID["cold_only_lower"]; it.Playable || it.CanQueue || !it.ColdArchived || it.StatusKind != "cold_archive" || it.BadgeLabel != "Cold archive" {
		t.Fatalf("unexpected JSON for cold_only_lower: %+v", it)
	}
	if it := byID["cold_in_queue"]; it.CanQueue || !it.ColdArchived || it.StatusKind != "in_queue" {
		t.Fatalf("unexpected JSON for cold_in_queue: %+v", it)
	}
	if it := byID["cold_on_yt"]; it.CanQueue || !it.ColdArchived || it.StatusKind != "on_youtube" {
		t.Fatalf("unexpected JSON for cold_on_yt: %+v", it)
	}
	if it := byID["cold_downloaded"]; it.CanQueue || !it.ColdArchived || it.StatusKind != "downloaded" {
		t.Fatalf("unexpected JSON for cold_downloaded: %+v", it)
	}
}
