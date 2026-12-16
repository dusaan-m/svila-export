package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	yt "google.golang.org/api/youtube/v3"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
)

type ytHarness struct {
	store  *db.Store
	sealer *crypto.Sealer
	user   *db.User
}

func newYTHarness(t *testing.T) *ytHarness {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	key := bytes.Repeat([]byte{0x5a}, 32)
	sealer, err := crypto.NewSealer(key)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	if _, err := auth.SeedOwnerIfEmpty(ctx, store, sealer, &config.Config{
		DataDir:       t.TempDir(),
		EncryptionKey: key,
		OwnerUsername: "owner",
		OwnerPassword: "pw",
	}); err != nil {
		t.Fatalf("SeedOwnerIfEmpty: %v", err)
	}
	user, err := store.GetUserByUsername(ctx, "owner")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	return &ytHarness{store: store, sealer: sealer, user: user}
}

func TestOAuthConnectRefreshInvalidGrantAndEvaluateAuthStatus(t *testing.T) {
	h := newYTHarness(t)
	ctx := context.Background()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advanceTime := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	var tokenMode atomic.Value
	tokenMode.Store("initial")
	var invalidCallbackCount atomic.Int32

	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.FormValue("grant_type") {
			case "authorization_code":
				if tokenMode.Load().(string) == "reconnect_no_refresh" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token": "acc-reconnect",
						"token_type":   "Bearer",
						"expires_in":   3600,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "acc-1",
					"refresh_token": "ref-1",
					"token_type":    "Bearer",
					"expires_in":    3600,
				})
			case "refresh_token":
				mode := tokenMode.Load().(string)
				if mode == "invalid_grant" {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":             "invalid_grant",
						"error_description": "Token has been expired or revoked.",
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "acc-refreshed",
					"token_type":   "Bearer",
					"expires_in":   3600,
				})
			default:
				http.Error(w, "unsupported grant_type", http.StatusBadRequest)
			}
		case "/youtube/v3/playlists":
			authHdr := r.Header.Get("Authorization")
			if authHdr == "Bearer acc-1" {
				// Simulate revoked/expired access token that triggers 401 -> forced refresh.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    401,
						"message": "Invalid Credentials",
						"errors":  []map[string]any{{"reason": "authError"}},
					},
				})
				return
			}
			if authHdr != "Bearer acc-refreshed" {
				http.Error(w, "unexpected bearer "+authHdr, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "PL1", "snippet": map[string]any{"title": "Padel Matches"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockOAuth.Close()

	unconfigured := NewService(ServiceOptions{Store: h.store, Sealer: h.sealer})
	if unconfigured.Configured() {
		t.Fatal("expected unconfigured service")
	}
	if _, err := unconfigured.AuthCodeURL("state-1"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}

	svc := NewService(ServiceOptions{
		ClientID:     "cid-123",
		ClientSecret: "csec-456",
		BaseURL:      "https://svila.example.com/",
		Endpoint: &oauth2.Endpoint{
			AuthURL:  mockOAuth.URL + "/auth",
			TokenURL: mockOAuth.URL + "/token",
		},
		APIBaseURL: mockOAuth.URL + "/",
		HTTPClient: mockOAuth.Client(),
		Store:      h.store,
		Sealer:     h.sealer,
		Now:        nowFn,
		OnAuthInvalid: func(userID string, err error) {
			invalidCallbackCount.Add(1)
		},
	})

	if !svc.Configured() {
		t.Fatal("expected configured service")
	}
	if svc.RedirectURL() != "https://svila.example.com/api/youtube/callback" {
		t.Fatalf("unexpected redirect URL: %s", svc.RedirectURL())
	}

	authURL, err := svc.AuthCodeURL("csrf-xyz")
	if err != nil {
		t.Fatalf("AuthCodeURL: %v", err)
	}
	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := parsedAuth.Query()
	if q.Get("scope") != ScopeForceSSL || q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("state") != "csrf-xyz" {
		t.Fatalf("unexpected oauth auth URL query: %v", q)
	}

	// Connect user and verify encrypted storage + connected_at.
	if err := svc.ConnectUser(ctx, h.user.ID, "code-1"); err != nil {
		t.Fatalf("ConnectUser: %v", err)
	}
	st, err := h.store.GetUserSettings(ctx, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.YouTubeTokensEnc) == 0 || st.YouTubeConnectedAt == nil || !st.YouTubeConnectedAt.Equal(curNow) {
		t.Fatalf("unexpected stored settings after connect: %+v", st)
	}
	connectedAt := *st.YouTubeConnectedAt

	// EvaluateAuthStatus at day 0, day 5, day 6 (warn), day 7 (red), and with toggle off.
	if status := EvaluateAuthStatus(true, *st, curNow); !status.Connected || status.ExpiringSoon || status.DaysRemaining != 7 {
		t.Fatalf("unexpected day 0 status: %+v", status)
	}
	if status := EvaluateAuthStatus(true, *st, curNow.Add(5*24*time.Hour)); status.ExpiringSoon {
		t.Fatalf("did not expect warning at day 5: %+v", status)
	}
	if status := EvaluateAuthStatus(true, *st, curNow.Add(6*24*time.Hour)); !status.ExpiringSoon || status.WarningTone != "amber" || status.DaysRemaining != 1 {
		t.Fatalf("expected amber warning at day 6: %+v", status)
	}
	if status := EvaluateAuthStatus(true, *st, curNow.Add(7*24*time.Hour)); !status.ExpiringSoon || status.WarningTone != "red" || status.DaysRemaining != 0 {
		t.Fatalf("expected red warning at day 7: %+v", status)
	}
	stNoWarn := *st
	stNoWarn.YouTubeTestingModeWarn = false
	if status := EvaluateAuthStatus(true, stNoWarn, curNow.Add(6*24*time.Hour)); status.ExpiringSoon {
		t.Fatalf("expected no warning when youtube_testing_mode_warn=false: %+v", status)
	}

	// API call returns 401 -> triggers automatic refresh -> updates encrypted tokens while preserving connected_at & refresh_token!
	advanceTime(2 * time.Hour)
	playlists, err := svc.ListPlaylists(ctx, h.user.ID, false)
	if err != nil || len(playlists) != 1 || playlists[0].ID != "PL1" {
		t.Fatalf("ListPlaylists after 401 refresh got %+v err=%v", playlists, err)
	}
	stAfterRefresh, _ := h.store.GetUserSettings(ctx, h.user.ID)
	if stAfterRefresh.YouTubeConnectedAt == nil || !stAfterRefresh.YouTubeConnectedAt.Equal(connectedAt) {
		t.Fatalf("expected connected_at unchanged (%v), got %v", connectedAt, stAfterRefresh.YouTubeConnectedAt)
	}
	rawDec, err := h.sealer.Decrypt(stAfterRefresh.YouTubeTokensEnc)
	if err != nil {
		t.Fatal(err)
	}
	var savedTok oauth2.Token
	if err := json.Unmarshal(rawDec, &savedTok); err != nil {
		t.Fatal(err)
	}
	if savedTok.AccessToken != "acc-refreshed" || savedTok.RefreshToken != "ref-1" {
		t.Fatalf("expected refreshed access token and preserved refresh token, got %+v", savedTok)
	}

	// Reconnect without refresh_token in response preserves existing refresh_token.
	tokenMode.Store("reconnect_no_refresh")
	if err := svc.ConnectUser(ctx, h.user.ID, "code-2"); err != nil {
		t.Fatalf("ConnectUser reconnect: %v", err)
	}
	stReconn, _ := h.store.GetUserSettings(ctx, h.user.ID)
	rawDec2, _ := h.sealer.Decrypt(stReconn.YouTubeTokensEnc)
	var reconnTok oauth2.Token
	_ = json.Unmarshal(rawDec2, &reconnTok)
	if reconnTok.AccessToken != "acc-reconnect" || reconnTok.RefreshToken != "ref-1" {
		t.Fatalf("expected preserved refresh token on reconnect, got %+v", reconnTok)
	}

	// Simulate expired access token + invalid_grant on refresh.
	reconnTok.Expiry = nowFn().Add(-time.Hour)
	reconnEnc, _ := svc.encryptToken(&reconnTok)
	_ = h.store.UpdateYouTubeTokensOnly(ctx, h.user.ID, reconnEnc)
	tokenMode.Store("invalid_grant")

	_, err = svc.ListPlaylists(ctx, h.user.ID, true)
	if !errors.Is(err, jobs.ErrYouTubeAuthExpired) {
		t.Fatalf("expected ErrYouTubeAuthExpired on invalid_grant, got %v", err)
	}
	if invalidCallbackCount.Load() != 1 {
		t.Fatalf("expected OnAuthInvalid called once, got %d", invalidCallbackCount.Load())
	}

	stExpired, _ := h.store.GetUserSettings(ctx, h.user.ID)
	if len(stExpired.YouTubeTokensEnc) != 0 || stExpired.YouTubeAuthError == "" {
		t.Fatalf("expected cleared tokens and persisted youtube_auth_error, got %+v", stExpired)
	}
	// EvaluateAuthStatus MUST alert on invalid_grant even when youtube_testing_mode_warn = false!
	stExpired.YouTubeTestingModeWarn = false
	if status := EvaluateAuthStatus(true, *stExpired, curNow); !status.AuthExpired || status.WarningTone != "red" || status.WarningMessage == "" {
		t.Fatalf("expected immediate red AuthExpired alert even with warning toggle off, got %+v", status)
	}
}

func TestStaleOAuthWritesDoNotUndoReconnect(t *testing.T) {
	h := newYTHarness(t)
	ctx := context.Background()

	oldTokens := []byte("old-connection")
	newTokens := []byte("new-connection")
	connectedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, oldTokens, connectedAt, ScopeForceSSL); err != nil {
		t.Fatalf("SaveYouTubeTokens initial: %v", err)
	}
	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, newTokens, connectedAt.Add(time.Hour), ScopeForceSSL); err != nil {
		t.Fatalf("SaveYouTubeTokens reconnect: %v", err)
	}

	var invalidCallbackCount atomic.Int32
	svc := NewService(ServiceOptions{
		Store:  h.store,
		Sealer: h.sealer,
		OnAuthInvalid: func(string, error) {
			invalidCallbackCount.Add(1)
		},
	})
	_, updated, err := svc.persistRefreshedToken(h.user.ID, oldTokens, &oauth2.Token{AccessToken: "stale"})
	if err != nil || updated {
		t.Fatalf("stale refresh should not be persisted, updated=%v err=%v", updated, err)
	}
	svc.handleInvalidGrant(h.user.ID, oldTokens, errors.New("invalid_grant"))

	settings, err := h.store.GetUserSettings(ctx, h.user.ID)
	if err != nil {
		t.Fatalf("GetUserSettings: %v", err)
	}
	if !bytes.Equal(settings.YouTubeTokensEnc, newTokens) || settings.YouTubeAuthError != "" || settings.YouTubeConnectedAt == nil || !settings.YouTubeConnectedAt.Equal(connectedAt.Add(time.Hour)) {
		t.Fatalf("stale OAuth writes changed reconnected state: %+v", settings)
	}
	if invalidCallbackCount.Load() != 0 {
		t.Fatalf("stale invalid_grant triggered callback %d times", invalidCallbackCount.Load())
	}
}

func TestResumableMultiChunkUploadPlaylistsAndMonitor(t *testing.T) {
	h := newYTHarness(t)
	ctx := context.Background()

	// Seed a valid connected token and default playlist preference.
	st, _ := h.store.GetUserSettings(ctx, h.user.ID)
	st.DefaultPlaylistID = "PL_KEEP_ME"
	_ = h.store.UpdateUserSettings(ctx, st)

	var (
		mu                 sync.Mutex
		uploadedMeta       map[string]any
		receivedChunks     [][]byte
		totalUploaded      int64
		playlistRequests   int
		playlistShouldFail atomic.Bool
		playlistPageHits   atomic.Int32
		videoCheckState    atomic.Value
	)
	videoCheckState.Store("processing")

	var serverURL string
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
			if r.URL.Query().Get("uploadType") != "resumable" {
				http.Error(w, "expected resumable uploadType", http.StatusBadRequest)
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(bodyBytes, &uploadedMeta)
			receivedChunks = nil
			totalUploaded = 0
			mu.Unlock()
			w.Header().Set("Location", serverURL+"/upload/session/abc")
			w.WriteHeader(http.StatusOK)

		case (r.Method == http.MethodPost || r.Method == http.MethodPut) && r.URL.Path == "/upload/session/abc":
			chunk, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			contentRange := r.Header.Get("Content-Range")
			mu.Lock()
			receivedChunks = append(receivedChunks, chunk)
			totalUploaded += int64(len(chunk))
			curTotal := totalUploaded
			mu.Unlock()

			// Extract total from "bytes start-end/total" or "bytes start-end/*"
			_, totalStr, hasSlash := strings.Cut(contentRange, "/")
			var expectedTotal int64
			if hasSlash && totalStr != "*" {
				expectedTotal, _ = strconv.ParseInt(strings.TrimSpace(totalStr), 10, 64)
			}
			if expectedTotal == 0 || curTotal < expectedTotal {
				w.Header().Set("X-Http-Status-Code-Override", "308")
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", curTotal-1))
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "yt_uploaded_1",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/youtube/v3/playlistItems":
			mu.Lock()
			playlistRequests++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if playlistShouldFail.Load() {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    404,
						"message": "Playlist not found.",
						"errors":  []map[string]any{{"reason": "playlistNotFound"}},
					},
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pli_1"})

		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/playlists":
			playlistPageHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("pageToken") == "p2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"id": "PL2", "snippet": map[string]any{"title": "Tournaments"}, "status": map[string]any{"privacyStatus": "unlisted"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"nextPageToken": "p2",
				"items": []map[string]any{
					{"id": "PL1", "snippet": map[string]any{"title": "Padel Matches"}, "contentDetails": map[string]any{"itemCount": 12}},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
			w.Header().Set("Content-Type", "application/json")
			switch videoCheckState.Load().(string) {
			case "processing":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id":     "yt_uploaded_1",
						"status": map[string]any{"uploadStatus": "uploaded"},
						"processingDetails": map[string]any{
							"processingStatus": "processing",
							"processingProgress": map[string]any{
								"partsTotal":     "100",
								"partsProcessed": "40",
								"timeLeftMs":     "5000",
							},
						},
					}},
				})
			case "sd":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id":             "yt_uploaded_1",
						"status":         map[string]any{"uploadStatus": "processed"},
						"contentDetails": map[string]any{"definition": "sd"},
						"processingDetails": map[string]any{
							"processingStatus": "processing",
						},
						"fileDetails": map[string]any{
							"videoStreams": []map[string]any{{"heightPixels": 1080}},
						},
					}},
				})
			case "hd_processing":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id":             "yt_uploaded_1",
						"status":         map[string]any{"uploadStatus": "uploaded"},
						"contentDetails": map[string]any{"definition": "hd"},
						"processingDetails": map[string]any{
							"processingStatus": "processing",
						},
						"fileDetails": map[string]any{
							"videoStreams": []map[string]any{{"heightPixels": 1080}},
						},
					}},
				})
			case "hd":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id":             "yt_uploaded_1",
						"status":         map[string]any{"uploadStatus": "processed"},
						"contentDetails": map[string]any{"definition": "hd"},
						"processingDetails": map[string]any{
							"processingStatus": "succeeded",
						},
						"fileDetails": map[string]any{
							"videoStreams": []map[string]any{{"heightPixels": 1080}},
						},
					}},
				})
			case "rejected":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id":     "yt_uploaded_1",
						"status": map[string]any{"uploadStatus": "rejected", "rejectionReason": "duplicate"},
					}},
				})
			case "notfound":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()
	serverURL = mockAPI.URL

	svc := NewService(ServiceOptions{
		ClientID:        "cid",
		ClientSecret:    "csec",
		BaseURL:         "http://localhost:8080",
		APIBaseURL:      mockAPI.URL + "/",
		HTTPClient:      mockAPI.Client(),
		UploadChunkSize: 256 * 1024, // 256 KiB chunks
		Store:           h.store,
		Sealer:          h.sealer,
		Now:             func() time.Time { return time.Date(2026, 11, 23, 15, 0, 0, 0, time.UTC) },
	})

	tokEnc, err := svc.encryptToken(&oauth2.Token{
		AccessToken:  "valid-access",
		RefreshToken: "valid-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveYouTubeTokens(ctx, h.user.ID, tokEnc, svc.now(), ScopeForceSSL); err != nil {
		t.Fatal(err)
	}

	// Create ~600 KiB MP4 test payload (3 chunks at 256 KiB).
	payload := bytes.Repeat([]byte("SVILA_MP4_FRAME_"), 38*1024)
	mp4Path := filepath.Join(t.TempDir(), "match.mp4")
	if err := os.WriteFile(mp4Path, payload, 0o640); err != nil {
		t.Fatal(err)
	}

	var progressUpdates []jobs.UploadMetrics
	res, err := svc.Upload(ctx, db.Job{
		ID:               "job_up_1",
		UserID:           h.user.ID,
		SvilaVideoID:     "vid123",
		Title:            "Padel Match Final",
		Description:      "Court 2",
		PrivacyStatus:    "unlisted",
		TargetPlaylistID: "PL1",
	}, *st, mp4Path, func(m jobs.UploadMetrics) {
		progressUpdates = append(progressUpdates, m)
	})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if res.VideoID != "yt_uploaded_1" || res.VideoURL != "https://www.youtube.com/watch?v=yt_uploaded_1" {
		t.Fatalf("unexpected UploadResult: %+v", res)
	}
	mu.Lock()
	if playlistRequests != 0 {
		t.Fatalf("Upload inserted into playlist; expected playlist insertion to be a separate step, got %d request(s)", playlistRequests)
	}
	mu.Unlock()
	if err := svc.AddVideoToPlaylist(ctx, h.user.ID, "PL1", res.VideoID); err != nil {
		t.Fatalf("AddVideoToPlaylist: %v", err)
	}

	mu.Lock()
	reassembled := bytes.Join(receivedChunks, nil)
	chunkCount := len(receivedChunks)
	metaCopy := uploadedMeta
	mu.Unlock()

	if chunkCount < 2 {
		t.Fatalf("expected multi-chunk resumable upload (>=2 chunks), got %d", chunkCount)
	}
	if !bytes.Equal(reassembled, payload) {
		t.Fatalf("uploaded byte payload mismatch: got %d bytes, want %d bytes", len(reassembled), len(payload))
	}

	snippet, _ := metaCopy["snippet"].(map[string]any)
	statusMeta, _ := metaCopy["status"].(map[string]any)
	if snippet["categoryId"] != CategoryIDSports || snippet["title"] != "Padel Match Final" {
		t.Fatalf("unexpected snippet metadata: %+v", snippet)
	}
	madeForKids, hasMadeForKids := statusMeta["selfDeclaredMadeForKids"].(bool)
	if !hasMadeForKids || madeForKids || statusMeta["privacyStatus"] != "unlisted" {
		t.Fatalf("expected explicit selfDeclaredMadeForKids=false & privacy=unlisted, got %+v", statusMeta)
	}
	if len(progressUpdates) < 3 || progressUpdates[len(progressUpdates)-1].Percent != 100 {
		t.Fatalf("expected intermediate and 100%% progress callbacks, got %+v", progressUpdates)
	}

	// Upload remains successful independently of a later playlist insertion failure.
	playlistShouldFail.Store(true)
	resPartial, err := svc.Upload(ctx, db.Job{
		ID:               "job_up_2",
		UserID:           h.user.ID,
		SvilaVideoID:     "vid124",
		Title:            "Partial Playlist",
		PrivacyStatus:    "private",
		TargetPlaylistID: "PL_MISSING",
	}, *st, mp4Path, nil)
	if err != nil {
		t.Fatalf("expected upload to succeed independently of playlist insertion, got %v", err)
	}
	if resPartial.VideoID != "yt_uploaded_1" {
		t.Fatalf("unexpected upload result: %+v", resPartial)
	}
	if err := svc.AddVideoToPlaylist(ctx, h.user.ID, "PL_MISSING", resPartial.VideoID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected separate playlist insertion to fail, got %v", err)
	}

	// ListPlaylists pagination + 5-min cache + forceRefresh + DisconnectUser cache invalidation.
	playlists, err := svc.ListPlaylists(ctx, h.user.ID, false)
	if err != nil || len(playlists) != 2 || playlists[0].ID != "PL1" || playlists[1].ID != "PL2" {
		t.Fatalf("expected 2 paginated playlists, got %+v err=%v", playlists, err)
	}
	hitsAfterFirst := playlistPageHits.Load()
	if _, err := svc.ListPlaylists(ctx, h.user.ID, false); err != nil {
		t.Fatal(err)
	}
	if playlistPageHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cached playlist hit without network call")
	}
	if _, err := svc.ListPlaylists(ctx, h.user.ID, true); err != nil {
		t.Fatal(err)
	}
	if playlistPageHits.Load() <= hitsAfterFirst {
		t.Fatalf("expected forceRefresh=true to hit API")
	}

	// CheckVideoProcessing states: processing -> sd -> hd_processing -> hd -> rejected -> notfound.
	p1, err := svc.CheckVideoProcessing(ctx, h.user.ID, "yt_uploaded_1")
	if err != nil || p1.Playable || p1.HDReady || p1.ProcessingPartsProcessed != 40 {
		t.Fatalf("unexpected processing state: %+v err=%v", p1, err)
	}
	videoCheckState.Store("sd")
	p2, err := svc.CheckVideoProcessing(ctx, h.user.ID, "yt_uploaded_1")
	if err != nil || !p2.Playable || p2.HDReady || p2.SourceQuality != "1080p" {
		t.Fatalf("unexpected sd state: %+v err=%v", p2, err)
	}
	videoCheckState.Store("hd_processing")
	p2b, err := svc.CheckVideoProcessing(ctx, h.user.ID, "yt_uploaded_1")
	if err != nil || !p2b.Playable || p2b.HDReady || p2b.Definition != "hd" || p2b.UploadStatus != "uploaded" || p2b.ProcessingStatus != "processing" || p2b.SourceQuality != "1080p" {
		t.Fatalf("unexpected hd_processing state: %+v err=%v", p2b, err)
	}
	videoCheckState.Store("hd")
	p3, err := svc.CheckVideoProcessing(ctx, h.user.ID, "yt_uploaded_1")
	if err != nil || !p3.Playable || !p3.HDReady || p3.Definition != "hd" || p3.SourceQuality != "1080p" {
		t.Fatalf("unexpected hd state: %+v err=%v", p3, err)
	}
	videoCheckState.Store("rejected")
	p4, err := svc.CheckVideoProcessing(ctx, h.user.ID, "yt_uploaded_1")
	if err != nil || p4.FailureReason != "duplicate" || p4.UploadStatus != "rejected" {
		t.Fatalf("unexpected rejected state: %+v err=%v", p4, err)
	}
	videoCheckState.Store("notfound")
	if _, err := svc.CheckVideoProcessing(ctx, h.user.ID, "yt_uploaded_1"); !errors.Is(err, jobs.ErrYouTubeVideoNotFound) {
		t.Fatalf("expected ErrYouTubeVideoNotFound, got %v", err)
	}

	// DisconnectUser clears tokens & cache while preserving default_playlist_id.
	if err := svc.DisconnectUser(ctx, h.user.ID); err != nil {
		t.Fatalf("DisconnectUser: %v", err)
	}
	if _, ok := svc.CachedPlaylists(h.user.ID); ok {
		t.Fatal("expected playlist cache cleared on DisconnectUser")
	}
	stEnd, _ := h.store.GetUserSettings(ctx, h.user.ID)
	if len(stEnd.YouTubeTokensEnc) != 0 || stEnd.DefaultPlaylistID != "PL_KEEP_ME" {
		t.Fatalf("expected tokens cleared and default_playlist_id preserved, got %+v", stEnd)
	}
}

func TestParseYouTubeVideoProcessingHDReadyRequiresCompletion(t *testing.T) {
	checkedAt := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name             string
		definition       string
		uploadStatus     string
		processingStatus string
		wantPlayable     bool
		wantHDReady      bool
	}{
		{
			name:             "hd definition while still processing and uploaded",
			definition:       "hd",
			uploadStatus:     "uploaded",
			processingStatus: "processing",
			wantPlayable:     true,
			wantHDReady:      false,
		},
		{
			name:             "hd definition after processing succeeded",
			definition:       "hd",
			uploadStatus:     "uploaded",
			processingStatus: "succeeded",
			wantPlayable:     true,
			wantHDReady:      true,
		},
		{
			name:             "hd definition when upload status is processed",
			definition:       "hd",
			uploadStatus:     "processed",
			processingStatus: "processing",
			wantPlayable:     true,
			wantHDReady:      true,
		},
		{
			name:             "sd definition when upload status is processed",
			definition:       "sd",
			uploadStatus:     "processed",
			processingStatus: "processing",
			wantPlayable:     true,
			wantHDReady:      false,
		},
		{
			name:             "empty definition while uploaded and processing",
			definition:       "",
			uploadStatus:     "uploaded",
			processingStatus: "processing",
			wantPlayable:     false,
			wantHDReady:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			item := &yt.Video{
				Status:            &yt.VideoStatus{UploadStatus: tc.uploadStatus},
				ContentDetails:    &yt.VideoContentDetails{Definition: tc.definition},
				ProcessingDetails: &yt.VideoProcessingDetails{ProcessingStatus: tc.processingStatus},
			}
			got := parseYouTubeVideoProcessing(item, checkedAt)
			if got.Playable != tc.wantPlayable || got.HDReady != tc.wantHDReady {
				t.Fatalf("parseYouTubeVideoProcessing() Playable=%v HDReady=%v, want Playable=%v HDReady=%v (%+v)",
					got.Playable, got.HDReady, tc.wantPlayable, tc.wantHDReady, got)
			}
		})
	}
}
