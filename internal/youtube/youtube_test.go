package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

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
