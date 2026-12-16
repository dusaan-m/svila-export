package web

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/notify"
	"github.com/dusaan-m/svila-export/internal/svila"
	"github.com/dusaan-m/svila-export/internal/youtube"
)

type testLibraryStub struct {
	calls atomic.Int32
	fn    func(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error)
}

func (l *testLibraryStub) ListRecordings(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error) {
	l.calls.Add(1)
	return l.fn(ctx, creds, opts)
}

func generateWebPushKeysForTest(t *testing.T) (p256dh, authKey string) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey P256: %v", err)
	}
	rawAuth := make([]byte, 16)
	if _, err := rand.Read(rawAuth); err != nil {
		t.Fatalf("rand auth: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		base64.RawURLEncoding.EncodeToString(rawAuth)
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
		"Ask support@svila.ai to restore this recording",
		"Email support",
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
	if card := extractLibraryItemCardHTML(t, body, "vid_fresh_06"); !strings.Contains(card, ">View in Svila</a>") {
		t.Fatalf("available match missing View in Svila link: %s", card)
	}
	coldCardHTML := extractLibraryItemCardHTML(t, body, "vid_cold_07")
	if !strings.Contains(coldCardHTML, "Cold archive") ||
		!strings.Contains(coldCardHTML, "chip-amber-muted") ||
		!strings.Contains(coldCardHTML, "library-item-archived") ||
		!strings.Contains(coldCardHTML, "mailto:support@svila.ai?") ||
		!strings.Contains(coldCardHTML, url.QueryEscape("https://app.svila.ai/videos/vid_cold_07")) ||
		!strings.Contains(coldCardHTML, "Copy request") ||
		!strings.Contains(coldCardHTML, "View in Svila") ||
		strings.Contains(coldCardHTML, "Restore in Svila") {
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

func TestWebPushEndpointsAndTestDelivery(t *testing.T) {
	ctx := context.Background()

	var pushStatus atomic.Int32
	pushStatus.Store(http.StatusCreated)
	var pushHits atomic.Int32

	mockPush := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushHits.Add(1)
		w.WriteHeader(int(pushStatus.Load()))
	}))
	defer mockPush.Close()

	var notifySvc *notify.Service
	env := newTestEnvWith(t, testEnvOptions{
		configureConfig: func(cfg *config.Config) {
			cfg.BaseURL = "https://svila.example.com"
		},
		setup: func(env *testEnv, _ *jobs.ManagerConfig, deps *Dependencies) {
			notifySvc = notify.NewService(notify.ServiceOptions{
				Store:      env.store,
				Sealer:     env.sealer,
				BaseURL:    env.cfg.BaseURL,
				HTTPClient: mockPush.Client(),
			})
			deps.Notify = notifySvc
		},
	})
	store := env.store
	owner := env.owner
	srv := env.server

	otherHash, _ := crypto.HashPassword("other-password")
	otherUser, _ := store.CreateUser(ctx, "other", otherHash, false)

	ownerCookie := env.loginCookie(t, "owner", "correct-padel-password")
	otherCookie := env.loginCookie(t, otherUser.Username, "other-password")

	// Before EnsureVAPIDKeys -> 503 on vapid-public-key and test.
	reqKeyUninit := httptest.NewRequest(http.MethodGet, "/api/push/vapid-public-key", nil)
	reqKeyUninit.AddCookie(ownerCookie)
	recKeyUninit := httptest.NewRecorder()
	srv.ServeHTTP(recKeyUninit, reqKeyUninit)
	if recKeyUninit.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before VAPID init, got %d", recKeyUninit.Code)
	}

	if err := notifySvc.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatal(err)
	}

	reqKey := httptest.NewRequest(http.MethodGet, "/api/push/vapid-public-key", nil)
	reqKey.AddCookie(ownerCookie)
	recKey := httptest.NewRecorder()
	srv.ServeHTTP(recKey, reqKey)
	if recKey.Code != http.StatusOK || !strings.Contains(recKey.Body.String(), notifySvc.PublicKey()) {
		t.Fatalf("expected 200 publicKey, got %d %s", recKey.Code, recKey.Body.String())
	}

	// Test push with 0 subscriptions returns 409.
	reqTestEmpty := httptest.NewRequest(http.MethodPost, "/api/push/test", nil)
	reqTestEmpty.AddCookie(ownerCookie)
	recTestEmpty := httptest.NewRecorder()
	srv.ServeHTTP(recTestEmpty, reqTestEmpty)
	if recTestEmpty.Code != http.StatusConflict {
		t.Fatalf("expected 409 when unsubscribed, got %d", recTestEmpty.Code)
	}

	// Subscribe validation errors.
	p256, authKey := generateWebPushKeysForTest(t)
	badSubReq := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(`{"endpoint":"http://insecure.example/ep","keys":{"p256dh":"`+p256+`","auth":"`+authKey+`"}}`))
	badSubReq.AddCookie(ownerCookie)
	badSubReq.Header.Set("Content-Type", "application/json")
	badSubRec := httptest.NewRecorder()
	srv.ServeHTTP(badSubRec, badSubReq)
	if badSubRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-HTTPS push endpoint, got %d", badSubRec.Code)
	}

	missingKeyReq := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(`{"endpoint":"`+mockPush.URL+`/sub1"}`))
	missingKeyReq.AddCookie(ownerCookie)
	missingKeyReq.Header.Set("Content-Type", "application/json")
	missingKeyRec := httptest.NewRecorder()
	srv.ServeHTTP(missingKeyRec, missingKeyReq)
	if missingKeyRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing push keys, got %d", missingKeyRec.Code)
	}

	// Valid subscribe -> 200, then test push -> 200.
	subPayload := fmt.Sprintf(`{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}`, mockPush.URL+"/sub1", p256, authKey)
	subReq := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(subPayload))
	subReq.AddCookie(ownerCookie)
	subReq.Header.Set("Content-Type", "application/json")
	subRec := httptest.NewRecorder()
	srv.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusOK || !strings.Contains(subRec.Body.String(), `"count":1`) {
		t.Fatalf("expected 200 count:1 on subscribe, got %d %s", subRec.Code, subRec.Body.String())
	}

	testReq := httptest.NewRequest(http.MethodPost, "/api/push/test", nil)
	testReq.AddCookie(ownerCookie)
	testRec := httptest.NewRecorder()
	srv.ServeHTTP(testRec, testReq)
	if testRec.Code != http.StatusOK || !strings.Contains(testRec.Body.String(), `"sent":1`) || pushHits.Load() != 1 {
		t.Fatalf("expected 200 sent:1 on test push, got %d %s hits=%d", testRec.Code, testRec.Body.String(), pushHits.Load())
	}

	// Cross-user unsubscribe cannot delete owner's subscription.
	unsubOther := httptest.NewRequest(http.MethodPost, "/api/push/unsubscribe", strings.NewReader(fmt.Sprintf(`{"endpoint":%q}`, mockPush.URL+"/sub1")))
	unsubOther.AddCookie(otherCookie)
	unsubOther.Header.Set("Content-Type", "application/json")
	unsubOtherRec := httptest.NewRecorder()
	srv.ServeHTTP(unsubOtherRec, unsubOther)
	if unsubOtherRec.Code != http.StatusOK || !strings.Contains(unsubOtherRec.Body.String(), `"removed":false`) {
		t.Fatalf("expected removed:false for cross-user unsubscribe, got %d %s", unsubOtherRec.Code, unsubOtherRec.Body.String())
	}

	// 410 Gone prunes subscription and returns 409 advising user to re-enable.
	pushStatus.Store(http.StatusGone)
	testGoneReq := httptest.NewRequest(http.MethodPost, "/api/push/test", nil)
	testGoneReq.AddCookie(ownerCookie)
	testGoneRec := httptest.NewRecorder()
	srv.ServeHTTP(testGoneRec, testGoneReq)
	if testGoneRec.Code != http.StatusConflict || !strings.Contains(testGoneRec.Body.String(), `"removed":1`) {
		t.Fatalf("expected 409 removed:1 after 410 Gone, got %d %s", testGoneRec.Code, testGoneRec.Body.String())
	}
	cnt, _ := store.CountPushSubscriptionsByUser(ctx, owner.ID)
	if cnt != 0 {
		t.Fatalf("expected stale subscription deleted, count=%d", cnt)
	}

	// Flat subscribe payload + DELETE /api/push/subscribe.
	flatSub := fmt.Sprintf(`{"endpoint":%q,"p256dh":%q,"auth":%q}`, mockPush.URL+"/sub2", p256, authKey)
	flatReq := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(flatSub))
	flatReq.AddCookie(ownerCookie)
	flatReq.Header.Set("Content-Type", "application/json")
	if rec := httptest.NewRecorder(); func() int { srv.ServeHTTP(rec, flatReq); return rec.Code }() != http.StatusOK {
		t.Fatal("expected 200 on flat push subscribe")
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/push/subscribe?endpoint="+url.QueryEscape(mockPush.URL+"/sub2"), nil)
	delReq.AddCookie(ownerCookie)
	delRec := httptest.NewRecorder()
	srv.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), `"removed":true`) || !strings.Contains(delRec.Body.String(), `"count":0`) {
		t.Fatalf("expected 200 removed:true count:0 on DELETE /api/push/subscribe, got %d %s", delRec.Code, delRec.Body.String())
	}
}

func TestEndToEndBehindSimulatedCloudflareTunnel(t *testing.T) {
	ctx := context.Background()

	// 1. Real TLS Web Push endpoint recording every encrypted VAPID push.
	var (
		pushMu       sync.Mutex
		pushedCount  int
		pushRequests []string
	)
	mockPush := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "vapid t=") || r.Header.Get("Content-Encoding") != "aes128gcm" || len(body) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pushMu.Lock()
		pushedCount++
		pushRequests = append(pushRequests, r.URL.Path)
		pushMu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer mockPush.Close()

	// 2. Mock YouTube OAuth + Resumable Upload + Playlists + SD->HD Video Monitor.
	var (
		ytPollStep atomic.Int32
		ytBaseURL  string
	)
	mockYT := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			_ = r.ParseForm()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "yt-e2e-acc",
				"refresh_token": "yt-e2e-ref",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/playlists":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "PL_E2E", "snippet": map[string]any{"title": "Court Matches"}, "status": map[string]any{"privacyStatus": "unlisted"}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
			_, _ = io.ReadAll(r.Body)
			if r.URL.Query().Get("uploadType") == "resumable" {
				w.Header().Set("Location", ytBaseURL+"/upload/session/e2e")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "yt_e2e_vid_1"})
		case (r.Method == http.MethodPost || r.Method == http.MethodPut) && r.URL.Path == "/upload/session/e2e":
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "yt_e2e_vid_1"})
		case r.Method == http.MethodPost && r.URL.Path == "/youtube/v3/playlistItems":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pli_e2e_1"})
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
			step := ytPollStep.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if step == 1 {
				// First poll: SD playable, HD still processing.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id": "yt_e2e_vid_1",
						"status": map[string]any{
							"uploadStatus": "processed",
						},
						"contentDetails": map[string]any{
							"definition": "sd",
						},
						"processingDetails": map[string]any{
							"processingStatus": "processing",
						},
					}},
				})
				return
			}
			// Second poll: HD ready!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"id": "yt_e2e_vid_1",
					"status": map[string]any{
						"uploadStatus": "processed",
					},
					"contentDetails": map[string]any{
						"definition": "hd",
					},
					"processingDetails": map[string]any{
						"processingStatus": "succeeded",
					},
					"fileDetails": map[string]any{
						"videoStreams": []map[string]any{{"widthPixels": 1920, "heightPixels": 1080}},
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockYT.Close()
	ytBaseURL = mockYT.URL

	var clockNs atomic.Int64
	baseNow := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	clockNs.Store(baseNow.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clockNs.Load()).UTC() }

	mp4Sample := []byte("0123456789ABCDEF-e2e-mp4-content")
	libStub := &testLibraryStub{
		fn: func(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error) {
			return &svila.LibraryResult{
				Items: []svila.LibraryItem{{
					VideoID:         "e2e_match_01",
					CanonicalURL:    "https://app.svila.ai/videos/e2e_match_01",
					Playable:        true,
					MatchDate:       "2026-11-26",
					ClubName:        "Svila Club",
					CourtName:       "Court 2",
					DurationSeconds: 120,
					Metadata: svila.MatchMetadata{
						VideoID:         "e2e_match_01",
						ClubName:        "Svila Club",
						CourtName:       "Court 2",
						DurationSeconds: 120,
					},
				}},
			}, nil
		},
	}

	var (
		notifySvc *notify.Service
		ytSvc     *youtube.Service
	)
	env := newTestEnvWith(t, testEnvOptions{
		configureConfig: func(cfg *config.Config) {
			proxies, err := config.ParseTrustedProxies(config.DefaultTrustedProxies)
			if err != nil {
				t.Fatal(err)
			}
			cfg.BaseURL = "https://svila.tunnel.test"
			cfg.TrustedProxies = proxies
			cfg.OwnerPassword = "e2e-padel-password"
			cfg.YouTubeClientID = "yt-e2e-client"
			cfg.YouTubeClientSecret = "yt-e2e-secret"
		},
		now: nowFn,
		setup: func(env *testEnv, mgrCfg *jobs.ManagerConfig, deps *Dependencies) {
			notifySvc = notify.NewService(notify.ServiceOptions{
				Store:      env.store,
				Sealer:     env.sealer,
				BaseURL:    env.cfg.BaseURL,
				HTTPClient: mockPush.Client(),
				Now:        nowFn,
			})
			if err := notifySvc.EnsureVAPIDKeys(ctx); err != nil {
				t.Fatal(err)
			}

			ytSvc = youtube.NewService(youtube.ServiceOptions{
				ClientID:     env.cfg.YouTubeClientID,
				ClientSecret: env.cfg.YouTubeClientSecret,
				BaseURL:      env.cfg.BaseURL,
				Endpoint: &oauth2.Endpoint{
					AuthURL:  mockYT.URL + "/auth",
					TokenURL: mockYT.URL + "/token",
				},
				APIBaseURL: mockYT.URL + "/",
				HTTPClient: mockYT.Client(),
				Store:      env.store,
				Sealer:     env.sealer,
				Now:        nowFn,
				OnAuthInvalid: func(userID string, _ error) {
					notifySvc.NotifyYouTubeAuthExpiredAsync(userID)
				},
			})

			mgrCfg.YouTubePollInterval = 20 * time.Millisecond
			mgrCfg.YouTubeMonitorTimeout = 5 * time.Second
			mgrCfg.Now = nowFn
			mgrCfg.Resolver = &testResolverStub{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
				parsed, _ := svila.ParseVideoURL(inputURL)
				return &svila.ResolvedVideo{
					VideoID:      parsed.VideoID,
					CanonicalURL: parsed.CanonicalURL,
					PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-26/" + parsed.VideoID + "/modified_playlist.m3u8",
					MatchDate:    "2026-11-26",
					Metadata: svila.MatchMetadata{
						VideoID:   parsed.VideoID,
						ClubName:  "Svila Club",
						CourtName: "Court 2",
					},
				}, nil
			}}
			mgrCfg.Downloader = &testDownloaderStub{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
				if strings.Contains(opts.PlaylistURL, "e2e_fail_03") {
					return nil, errors.New("simulated CDN failure")
				}
				_ = os.MkdirAll(filepath.Join(opts.JobDir, "segments"), 0o750)
				_ = os.WriteFile(filepath.Join(opts.JobDir, "local.m3u8"), []byte("#EXTM3U\n#EXTINF:2,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640)
				_ = os.WriteFile(filepath.Join(opts.JobDir, "segments", "000000.ts"), []byte("ts"), 0o640)
				return &hls.DownloadResult{DurationSeconds: 120, SegmentCount: 1}, nil
			}}
			mgrCfg.Remuxer = &testRemuxerStub{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
				if err := os.WriteFile(opts.OutputPath, mp4Sample, 0o640); err != nil {
					return nil, err
				}
				return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: int64(len(mp4Sample))}, nil
			}}
			mgrCfg.Uploader = ytSvc
			mgrCfg.PlaylistAdder = ytSvc
			mgrCfg.StatusChecker = ytSvc
			mgrCfg.Notifier = notifySvc

			deps.YouTube = ytSvc
			deps.Library = libStub
			deps.Notify = notifySvc
		},
	})

	store := env.store
	owner := env.owner
	jobMgr := env.jobs
	jobMgr.Start(ctx)
	t.Cleanup(func() {
		_ = jobMgr.Stop(context.Background())
		_ = notifySvc.Wait(context.Background())
	})

	// 3. Backend HTTP listener + simulated Cloudflare Tunnel HTTPS ReverseProxy.
	backendSrv := env.newHTTPServer(t)
	backendURL, _ := url.Parse(backendSrv.URL)

	var cfClientIP atomic.Value
	cfClientIP.Store("203.0.113.77")

	rp := httputil.NewSingleHostReverseProxy(backendURL)
	rp.FlushInterval = -1
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		origDirector(req)
		ip := cfClientIP.Load().(string)
		req.Header.Set("CF-Connecting-IP", ip)
		req.Header.Add("X-Forwarded-For", ip)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("CF-Visitor", `{"scheme":"https"}`)
	}
	cfEdge := httptest.NewTLSServer(rp)
	defer cfEdge.Close()

	// Point YouTube BaseURL at cfEdge.URL? No, oauth2 redirect check only needs callback on cfEdge.URL.
	jar, _ := cookiejar.New(nil)
	client := cfEdge.Client()
	client.Jar = jar
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	// Step A: Public PWA assets through Cloudflare edge.
	for _, path := range []string{"/healthz", "/manifest.json", "/sw.js"} {
		resp, err := client.Get(cfEdge.URL + path)
		if err != nil {
			t.Fatalf("GET %s via CF edge: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d", path, resp.StatusCode)
		}
	}

	// Step B: Rate-limiting per CF-Connecting-IP + Secure session cookie over simulated HTTPS tunnel.
	for i := 0; i < 5; i++ {
		cfClientIP.Store("198.51.100.10")
		resp, err := client.PostForm(cfEdge.URL+"/login", url.Values{"username": {"owner"}, "password": {"wrong"}})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, resp.StatusCode)
		}
	}
	resp429, err := client.PostForm(cfEdge.URL+"/login", url.Values{"username": {"owner"}, "password": {"e2e-padel-password"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp429.Body.Close()
	if resp429.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th login attempt for same CF-Connecting-IP, got %d", resp429.StatusCode)
	}

	// Different CF-Connecting-IP logs in cleanly and receives Secure + HttpOnly cookie.
	cfClientIP.Store("203.0.113.77")
	loginResp, err := client.PostForm(cfEdge.URL+"/login", url.Values{"username": {"owner"}, "password": {"e2e-padel-password"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login via CF edge expected 303, got %d", loginResp.StatusCode)
	}
	var sessionSecure bool
	for _, c := range loginResp.Cookies() {
		if c.Name == auth.SessionCookieName {
			sessionSecure = c.Secure && c.HttpOnly
		}
	}
	if !sessionSecure {
		t.Fatal("expected Secure + HttpOnly session cookie behind Cloudflare Tunnel HTTPS headers")
	}

	// Step C: Save Svila credentials via /settings.
	saveSettings := url.Values{
		"svila_email":               {"player@svila.test"},
		"svila_password":            {"svila-pass"},
		"default_title_template":    {"padel {dd}.{mm}.{yyyy}"},
		"default_description":       {"Match"},
		"default_privacy":           {"unlisted"},
		"default_playlist_id":       {"PL_E2E"},
		"default_upload_enabled":    {"1"},
		"youtube_testing_mode_warn": {"1"},
		"push_youtube_mode":         {"playable"},
		"mp4_retention_mode":        {"keep"},
		"mp4_retention_days":        {"14"},
		"min_free_disk_gb":          {"5"},
		"download_concurrency":      {"16"},
		"download_max_mbps":         {"700"},
	}
	setResp, err := client.PostForm(cfEdge.URL+"/settings", saveSettings)
	if err != nil {
		t.Fatal(err)
	}
	_ = setResp.Body.Close()
	if setResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("settings POST expected 303, got %d", setResp.StatusCode)
	}

	// Step D: Subscribe Web Push and send test notification through proxy.
	keyResp, err := client.Get(cfEdge.URL + "/api/push/vapid-public-key")
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, _ := io.ReadAll(keyResp.Body)
	_ = keyResp.Body.Close()
	if keyResp.StatusCode != http.StatusOK || !strings.Contains(string(keyBytes), notifySvc.PublicKey()) {
		t.Fatalf("unexpected vapid key response: %d %s", keyResp.StatusCode, string(keyBytes))
	}

	p256, authKey := generateWebPushKeysForTest(t)
	subBody := fmt.Sprintf(`{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}`, mockPush.URL+"/e2e-sub", p256, authKey)
	subResp, err := client.Post(cfEdge.URL+"/api/push/subscribe", "application/json", strings.NewReader(subBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = subResp.Body.Close()
	if subResp.StatusCode != http.StatusOK {
		t.Fatalf("push subscribe expected 200, got %d", subResp.StatusCode)
	}

	testPushResp, err := client.Post(cfEdge.URL+"/api/push/test", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = testPushResp.Body.Close()
	if testPushResp.StatusCode != http.StatusOK {
		t.Fatalf("push test expected 200, got %d", testPushResp.StatusCode)
	}

	// Step E: Connect YouTube OAuth via proxy.
	connResp, err := client.Post(cfEdge.URL+"/api/youtube/connect", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = connResp.Body.Close()
	locURL, err := url.Parse(connResp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	cbResp, err := client.Get(cfEdge.URL + "/api/youtube/callback?code=e2e-code&state=" + url.QueryEscape(locURL.Query().Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusSeeOther || !strings.Contains(cbResp.Header.Get("Location"), "yt=connected") {
		t.Fatalf("youtube callback expected connected redirect, got %d %q", cbResp.StatusCode, cbResp.Header.Get("Location"))
	}

	// Step F: Open SSE /api/events stream through simulated Cloudflare Tunnel proxy.
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, cfEdge.URL+"/api/events", nil)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK ||
		!strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") ||
		sseResp.Header.Get("Cache-Control") != "no-cache, no-transform" ||
		sseResp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("unexpected SSE headers through proxy: status=%d headers=%+v", sseResp.StatusCode, sseResp.Header)
	}

	var sseMu sync.Mutex
	var sseChunks strings.Builder
	sseGotPing := make(chan struct{}, 1)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			sseMu.Lock()
			sseChunks.WriteString(line)
			sseChunks.WriteByte('\n')
			sseMu.Unlock()
			if strings.HasPrefix(line, "event: ping") {
				select {
				case sseGotPing <- struct{}{}:
				default:
				}
			}
		}
	}()

	select {
	case <-sseGotPing:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial SSE ping through Cloudflare proxy")
	}

	// Step G: Browse /library and queue e2e_match_01 via one-tap POST /api/library/queue.
	libResp, err := client.Get(cfEdge.URL + "/library")
	if err != nil {
		t.Fatal(err)
	}
	libHTML, _ := io.ReadAll(libResp.Body)
	_ = libResp.Body.Close()
	if libResp.StatusCode != http.StatusOK || !strings.Contains(string(libHTML), "Svila Club") {
		t.Fatalf("expected /library to show Svila Club, got %d", libResp.StatusCode)
	}

	qReq, _ := http.NewRequest(http.MethodPost, cfEdge.URL+"/api/library/queue", strings.NewReader(url.Values{
		"url":      {"https://app.svila.ai/videos/e2e_match_01"},
		"video_id": {"e2e_match_01"},
	}.Encode()))
	qReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	qReq.Header.Set("HX-Request", "true")
	qResp, err := client.Do(qReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = qResp.Body.Close()
	if qResp.StatusCode != http.StatusCreated {
		t.Fatalf("queue from library expected 201, got %d", qResp.StatusCode)
	}

	// Wait for e2e_match_01 to complete HD YouTube processing.
	deadline := time.Now().Add(8 * time.Second)
	var e2eJob db.Job
	for time.Now().Before(deadline) {
		list, _ := store.ListJobsByUserAndSvilaIDs(ctx, owner.ID, []string{"e2e_match_01"})
		if len(list) == 1 {
			e2eJob = list[0]
			if e2eJob.Status == db.JobStatusCompleted || e2eJob.Status == db.JobStatusFailed {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if e2eJob.Status != db.JobStatusCompleted || e2eJob.YouTubeVideoID != "yt_e2e_vid_1" || !e2eJob.PlaylistAdded {
		t.Fatalf("expected completed YouTube job with playlist added, got %+v", e2eJob)
	}

	// Wait briefly for SSE jobs-history transition & async Web Push completion.
	time.Sleep(80 * time.Millisecond)
	sseCancel()

	sseMu.Lock()
	sseText := sseChunks.String()
	sseMu.Unlock()
	if !strings.Contains(sseText, "event: jobs-active") || !strings.Contains(sseText, "event: jobs-history") {
		t.Fatalf("expected jobs-active and jobs-history SSE events through proxy, got:\n%s", sseText)
	}

	// Step H: /library now displays "Already on YouTube" badge!
	libAfterResp, err := client.Get(cfEdge.URL + "/library")
	if err != nil {
		t.Fatal(err)
	}
	libAfterHTML, _ := io.ReadAll(libAfterResp.Body)
	_ = libAfterResp.Body.Close()
	if !strings.Contains(string(libAfterHTML), "Already on YouTube") || !strings.Contains(string(libAfterHTML), "Watch on YouTube") {
		t.Fatalf("expected Already on YouTube badge in /library after completion")
	}

	// Step I: HTTP Range MP4 streaming (206 Partial Content) + attachment download through proxy.
	rangeReq, _ := http.NewRequest(http.MethodGet, cfEdge.URL+"/api/jobs/"+e2eJob.ID+"/video", nil)
	rangeReq.Header.Set("Range", "bytes=0-5")
	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBytes, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || string(rangeBytes) != "012345" {
		t.Fatalf("expected 206 Partial Content '012345', got %d %q", rangeResp.StatusCode, string(rangeBytes))
	}

	dlResp, err := client.Get(cfEdge.URL + "/api/jobs/" + e2eJob.ID + "/video?download=1")
	if err != nil {
		t.Fatal(err)
	}
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || !strings.Contains(dlResp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("expected attachment download headers, got %d %q", dlResp.StatusCode, dlResp.Header.Get("Content-Disposition"))
	}

	// Step J: Trigger download-only job, failed job, day-6 expiry warning, and invalid_grant alert pushes.
	dlJob, err := jobMgr.Submit(ctx, owner.ID, jobs.CreateJobInput{
		URL:              "https://app.svila.ai/videos/e2e_dl_02",
		UploadEnabled:    false,
		HasUploadEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	failJob, err := jobMgr.Submit(ctx, owner.ID, jobs.CreateJobInput{
		URL: "https://app.svila.ai/videos/e2e_fail_03",
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline2 := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline2) {
		g1, _ := store.GetJob(ctx, dlJob.ID)
		g2, _ := store.GetJob(ctx, failJob.ID)
		if g1.Status == db.JobStatusCompleted && g2.Status == db.JobStatusFailed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Day-6 Testing-mode expiry warning push.
	clockNs.Store(baseNow.Add(6*24*time.Hour + time.Hour).UnixNano())
	warned, err := notifySvc.CheckYouTubeExpiryWarnings(ctx)
	if err != nil || warned != 1 {
		t.Fatalf("expected 1 expiry warning push at day 6, got warned=%d err=%v", warned, err)
	}

	// invalid_grant push via OnAuthInvalid callback.
	notifySvc.NotifyYouTubeAuthExpiredAsync(owner.ID)

	if err := jobMgr.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := notifySvc.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	pushMu.Lock()
	defer pushMu.Unlock()
	// Expected pushes:
	// 1. Test notification
	// 2. YouTube playable (1 push only in default 'playable' mode — no double buzz on HD!)
	// 3. Download-only ready
	// 4. Transfer failed
	// 5. Day-6 Testing-mode expiry warning
	// 6. invalid_grant alert
	if pushedCount != 6 {
		t.Fatalf("expected 6 total Web Push deliveries across full E2E suite, got %d (%v)", pushedCount, pushRequests)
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
		!strings.Contains(coldCard, "Ask support@svila.ai to restore this recording") ||
		!strings.Contains(coldCard, "Email support") {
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

func TestMatchRecommendationsOneClickStartWaitAndDismiss(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)

	t10mAgo := fixedNow.Add(-10 * time.Minute)
	t1hAgo := fixedNow.Add(-1 * time.Hour)
	t2hAgo := fixedNow.Add(-2 * time.Hour)
	t3hAgo := fixedNow.Add(-3 * time.Hour)
	t4hAgo := fixedNow.Add(-4 * time.Hour)
	t30hAgo := fixedNow.Add(-30 * time.Hour)

	var libErr atomic.Value
	libErr.Store("")

	libStub := &testLibraryStub{
		fn: func(ctx context.Context, creds svila.Credentials, opts svila.LibraryListOptions) (*svila.LibraryResult, error) {
			if msg := libErr.Load().(string); msg != "" {
				return nil, errors.New(msg)
			}
			if !opts.IncludeActive {
				t.Errorf("expected IncludeActive=true when fetching recommendations")
			}
			return &svila.LibraryResult{
				Items: []svila.LibraryItem{
					{
						VideoID:      "rec_active_01",
						CanonicalURL: "https://app.svila.ai/videos/rec_active_01",
						Playable:     false,
						Status:       "ACTIVE",
						MatchDate:    "2026-12-02",
						ClubName:     "Sava Padel",
						CourtName:    "Court 1",
						StartTime:    &t10mAgo,
						Metadata:     svila.MatchMetadata{VideoID: "rec_active_01", Status: "ACTIVE", ClubName: "Sava Padel", CourtName: "Court 1", StartTime: &t10mAgo},
					},
					{
						VideoID:         "rec_ready_02",
						CanonicalURL:    "https://app.svila.ai/videos/rec_ready_02",
						Playable:        true,
						Status:          "COMPLETED",
						MatchDate:       "2026-12-02",
						ClubName:        "Sava Padel",
						CourtName:       "Court 2",
						DurationSeconds: 4500,
						StartTime:       &t1hAgo,
						Metadata:        svila.MatchMetadata{VideoID: "rec_ready_02", Status: "COMPLETED", ClubName: "Sava Padel", CourtName: "Court 2", DurationSeconds: 4500, StartTime: &t1hAgo},
					},
					{
						VideoID:      "rec_shared_03",
						CanonicalURL: "https://app.svila.ai/videos/rec_shared_03",
						Playable:     true,
						Status:       "COMPLETED",
						Shared:       true,
						MatchDate:    "2026-12-02",
						ClubName:     "Partner Club",
						CourtName:    "Center",
						StartTime:    &t2hAgo,
						Metadata:     svila.MatchMetadata{VideoID: "rec_shared_03", SessionName: "Partner Match", Status: "COMPLETED", ClubName: "Partner Club", CourtName: "Center", StartTime: &t2hAgo},
					},
					{
						VideoID:      "rec_fourth_04",
						CanonicalURL: "https://app.svila.ai/videos/rec_fourth_04",
						Playable:     true,
						Status:       "COMPLETED",
						MatchDate:    "2026-12-02",
						StartTime:    &t3hAgo,
						Metadata:     svila.MatchMetadata{VideoID: "rec_fourth_04", SessionName: "Fourth Today", Status: "COMPLETED", StartTime: &t3hAgo},
					},
					{
						VideoID:      "rec_existing_05",
						CanonicalURL: "https://app.svila.ai/videos/rec_existing_05",
						Playable:     true,
						Status:       "COMPLETED",
						MatchDate:    "2026-12-02",
						StartTime:    &t4hAgo,
						Metadata:     svila.MatchMetadata{VideoID: "rec_existing_05", Status: "COMPLETED", StartTime: &t4hAgo},
					},
					{
						VideoID:            "rec_cold_06",
						CanonicalURL:       "https://app.svila.ai/videos/rec_cold_06",
						Playable:           false,
						Status:             "COMPLETED",
						MediaStorageStatus: "COLD",
						MatchDate:          "2026-12-02",
						StartTime:          &t4hAgo,
						Metadata:           svila.MatchMetadata{VideoID: "rec_cold_06", MediaStorageStatus: "COLD", StartTime: &t4hAgo},
					},
					{
						VideoID:      "rec_old_07",
						CanonicalURL: "https://app.svila.ai/videos/rec_old_07",
						Playable:     true,
						Status:       "COMPLETED",
						MatchDate:    "2026-12-01",
						StartTime:    &t30hAgo,
						Metadata:     svila.MatchMetadata{VideoID: "rec_old_07", Status: "COMPLETED", StartTime: &t30hAgo},
					},
				},
			}, nil
		},
	}

	env := newTestEnvWith(t, testEnvOptions{
		setup: func(_ *testEnv, _ *jobs.ManagerConfig, deps *Dependencies) {
			deps.Library = libStub
			deps.Now = func() time.Time { return fixedNow }
		},
	})
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	// Before Svila credentials are configured, dashboard omits recommendations slot and partial returns empty.
	reqDashNoCreds := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDashNoCreds.AddCookie(cookie)
	recDashNoCreds := httptest.NewRecorder()
	env.server.ServeHTTP(recDashNoCreds, reqDashNoCreds)
	if strings.Contains(recDashNoCreds.Body.String(), `id="recommendations-slot"`) {
		t.Fatal("expected dashboard to omit recommendations slot when Svila credentials are not configured")
	}

	// Configure Svila credentials directly in DB and seed an existing failed job for rec_existing_05.
	st, err := env.store.GetUserSettings(ctx, env.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.SvilaEmail = "player@svila.test"
	st.SvilaPasswordEnc, err = env.sealer.EncryptString("svila-secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatal(err)
	}
	existingJob, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:       env.owner.ID,
		SourceURL:    "https://app.svila.ai/videos/rec_existing_05",
		SvilaVideoID: "rec_existing_05",
		Title:        "Already Handled",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.UpdateJobStage(ctx, existingJob.ID, db.JobStatusFailed, "prev fail", "{}", false); err != nil {
		t.Fatal(err)
	}

	// Dashboard now renders the async recommendations loader slot.
	reqDash := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDash.AddCookie(cookie)
	recDash := httptest.NewRecorder()
	env.server.ServeHTTP(recDash, reqDash)
	if !strings.Contains(recDash.Body.String(), `hx-get="/partials/recommendations"`) {
		t.Fatalf("expected dashboard to include async recommendations loader")
	}

	// GET /api/recommendations returns top 3 eligible matches from last 24h (active + ready + shared).
	reqAPI := httptest.NewRequest(http.MethodGet, "/api/recommendations", nil)
	reqAPI.AddCookie(cookie)
	recAPI := httptest.NewRecorder()
	env.server.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("GET /api/recommendations expected 200, got %d", recAPI.Code)
	}
	var recResp struct {
		Items []recommendationItemJSON `json:"items"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &recResp); err != nil {
		t.Fatalf("decode recommendations API: %v", err)
	}
	if len(recResp.Items) != 3 {
		t.Fatalf("expected 3 recommendations, got %d: %+v", len(recResp.Items), recResp.Items)
	}
	if recResp.Items[0].VideoID != "rec_active_01" || !recResp.Items[0].IsActiveRecording || recResp.Items[0].Playable || recResp.Items[0].StatusLabel != "Recording on Svila" {
		t.Fatalf("unexpected first recommendation: %+v", recResp.Items[0])
	}
	if recResp.Items[1].VideoID != "rec_ready_02" || !recResp.Items[1].Playable {
		t.Fatalf("unexpected second recommendation: %+v", recResp.Items[1])
	}
	if recResp.Items[2].VideoID != "rec_shared_03" || !recResp.Items[2].Shared {
		t.Fatalf("unexpected third recommendation: %+v", recResp.Items[2])
	}

	// GET /partials/recommendations renders Transfer when ready, Start transfer, and Dismiss controls.
	reqPartial := httptest.NewRequest(http.MethodGet, "/partials/recommendations", nil)
	reqPartial.AddCookie(cookie)
	reqPartial.Header.Set("HX-Request", "true")
	recPartial := httptest.NewRecorder()
	env.server.ServeHTTP(recPartial, reqPartial)
	partialHTML := recPartial.Body.String()
	for _, want := range []string{"3 new matches detected", "Recording on Svila", "Transfer when ready", "Start transfer", "Partner Match", "Dismiss"} {
		if !strings.Contains(partialHTML, want) {
			t.Fatalf("recommendations partial missing %q: %s", want, partialHTML)
		}
	}

	// 1-click Start transfer on playable match rec_ready_02 -> 201 + OOB active jobs + removed from recommendations.
	startForm := url.Values{
		"url":      {"https://app.svila.ai/videos/rec_ready_02"},
		"video_id": {"rec_ready_02"},
	}
	reqStart := httptest.NewRequest(http.MethodPost, "/api/recommendations/start", strings.NewReader(startForm.Encode()))
	reqStart.AddCookie(cookie)
	reqStart.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqStart.Header.Set("HX-Request", "true")
	recStart := httptest.NewRecorder()
	env.server.ServeHTTP(recStart, reqStart)
	if recStart.Code != http.StatusCreated {
		t.Fatalf("POST /api/recommendations/start expected 201, got %d (%s)", recStart.Code, recStart.Body.String())
	}
	startBody := recStart.Body.String()
	if strings.Contains(startBody, `id="recommendation-rec_ready_02"`) {
		t.Fatalf("started match must be removed from recommendations: %s", startBody)
	}
	if !strings.Contains(startBody, `id="active-jobs-section"`) {
		t.Fatalf("expected OOB active jobs section update after starting recommendation")
	}

	// 1-click Transfer when ready on ACTIVE match rec_active_01 -> creates waiting_svila job.
	waitForm := url.Values{
		"url":            {"https://app.svila.ai/videos/rec_active_01"},
		"video_id":       {"rec_active_01"},
		"wait_for_svila": {"1"},
	}
	reqWait := httptest.NewRequest(http.MethodPost, "/api/recommendations/start", strings.NewReader(waitForm.Encode()))
	reqWait.AddCookie(cookie)
	reqWait.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqWait.Header.Set("HX-Request", "true")
	recWait := httptest.NewRecorder()
	env.server.ServeHTTP(recWait, reqWait)
	if recWait.Code != http.StatusCreated {
		t.Fatalf("POST /api/recommendations/start (wait) expected 201, got %d (%s)", recWait.Code, recWait.Body.String())
	}
	waitBody := recWait.Body.String()
	if !strings.Contains(waitBody, "Waiting for Svila") || strings.Contains(waitBody, `id="recommendation-rec_active_01"`) {
		t.Fatalf("expected Waiting for Svila badge and removal from recommendations: %s", waitBody)
	}

	// Dismiss rec_shared_03 -> persists in SQLite so it never returns on recommendations, but still appears in /library.
	disForm := url.Values{"video_id": {"rec_shared_03"}}
	reqDis := httptest.NewRequest(http.MethodPost, "/api/recommendations/dismiss", strings.NewReader(disForm.Encode()))
	reqDis.AddCookie(cookie)
	reqDis.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqDis.Header.Set("HX-Request", "true")
	recDis := httptest.NewRecorder()
	env.server.ServeHTTP(recDis, reqDis)
	if recDis.Code != http.StatusOK || strings.Contains(recDis.Body.String(), "Partner Match") {
		t.Fatalf("expected dismissed match removed from recommendations, got %d (%s)", recDis.Code, recDis.Body.String())
	}
	// Fourth eligible match today (rec_fourth_04) now surfaces cleanly!
	if !strings.Contains(recDis.Body.String(), "Fourth Today") {
		t.Fatalf("expected remaining eligible match rec_fourth_04 to appear, got: %s", recDis.Body.String())
	}

	// Verify /library still shows dismissed rec_shared_03 as queueable AND shows Waiting for Svila on rec_active_01.
	reqLib := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqLib.AddCookie(cookie)
	recLib := httptest.NewRecorder()
	env.server.ServeHTTP(recLib, reqLib)
	libHTML := recLib.Body.String()
	if !strings.Contains(libHTML, "Partner Match") || !strings.Contains(libHTML, "Waiting for Svila") {
		t.Fatalf("expected /library to show dismissed Partner Match and Waiting for Svila badge")
	}

	// Svila failure stays silently hidden on /partials/recommendations (HTTP 200, empty HTML).
	libErr.Store("svila temporary outage")
	reqErr := httptest.NewRequest(http.MethodGet, "/partials/recommendations?refresh=1", nil)
	reqErr.AddCookie(cookie)
	recErr := httptest.NewRecorder()
	env.server.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusOK || strings.TrimSpace(recErr.Body.String()) != "" {
		t.Fatalf("expected silent empty 200 on Svila error, got %d %q", recErr.Code, recErr.Body.String())
	}
}
