package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/oauth2"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/sse"
	"github.com/dusaan-m/svila-export/internal/svila"
	"github.com/dusaan-m/svila-export/internal/youtube"
)

type testEnv struct {
	server  *Server
	cfg     *config.Config
	store   *db.Store
	sealer  *crypto.Sealer
	jobs    *jobs.Manager
	sse     *sse.Hub
	owner   *db.User
	dataDir string
	clock   time.Time
}

type testResolverStub struct {
	fn func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error)
}

func (r *testResolverStub) ResolveVideo(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
	return r.fn(ctx, creds, inputURL, opts)
}

type testDownloaderStub struct {
	fn func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error)
}

func (d *testDownloaderStub) Download(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
	return d.fn(ctx, opts)
}

type testRemuxerStub struct {
	fn func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error)
}

func (m *testRemuxerStub) Remux(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
	return m.fn(ctx, opts)
}

type testEnvOptions struct {
	configureConfig func(*config.Config)
	freeSpaceFn     func(string) (uint64, error)
	now             func() time.Time
	configureMgr    func(*jobs.ManagerConfig)
	setup           func(*testEnv, *jobs.ManagerConfig, *Dependencies)
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, testEnvOptions{})
}

func newTestEnvWith(t *testing.T, opts testEnvOptions) *testEnv {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	key := bytes.Repeat([]byte{0x33}, 32)

	proxies, err := config.ParseTrustedProxies("127.0.0.1/8")
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	cfg := &config.Config{
		Port:           "8080",
		BaseURL:        "http://localhost:8080",
		DataDir:        dataDir,
		TrustedProxies: proxies,
		EncryptionKey:  key,
		OwnerUsername:  "owner",
		OwnerPassword:  "correct-padel-password",
	}
	if opts.configureConfig != nil {
		opts.configureConfig(cfg)
	}
	if err := os.MkdirAll(cfg.JobsDir(), 0o750); err != nil {
		t.Fatalf("mkdir jobs dir: %v", err)
	}

	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sealer, err := crypto.NewSealer(key)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}

	if _, err := auth.SeedOwnerIfEmpty(ctx, store, sealer, cfg); err != nil {
		t.Fatalf("SeedOwnerIfEmpty: %v", err)
	}
	owner, err := store.GetUserByUsername(ctx, cfg.OwnerUsername)
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}

	sseHub := sse.NewHub()
	t.Cleanup(sseHub.Close)

	env := &testEnv{
		cfg:     cfg,
		store:   store,
		sealer:  sealer,
		sse:     sseHub,
		owner:   owner,
		dataDir: dataDir,
		clock:   time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
	}

	freeSpaceFn := opts.freeSpaceFn
	if freeSpaceFn == nil {
		freeSpaceFn = func(string) (uint64, error) { return 50 << 30, nil }
	}
	mgrCfg := jobs.ManagerConfig{
		Store:   store,
		Sealer:  sealer,
		DataDir: dataDir,
		JobsDir: cfg.JobsDir(),
		MP4Verifier: func(context.Context, string, float64) error {
			return nil
		},
		FreeSpace: freeSpaceFn,
	}
	if opts.configureMgr != nil {
		opts.configureMgr(&mgrCfg)
	}

	limiterClock := opts.now
	if limiterClock == nil {
		limiterClock = func() time.Time { return env.clock }
	}
	proxyCfg := auth.NewProxyConfig(cfg.TrustedProxies)
	deps := Dependencies{
		Config:   cfg,
		Store:    store,
		Sealer:   sealer,
		Proxy:    proxyCfg,
		Sessions: auth.NewManager(store, proxyCfg),
		Limiter:  auth.NewLoginLimiterWithClock(limiterClock),
		Library:  svila.NewClient(svila.ClientOptions{}),
		SSE:      sseHub,
		Logger:   slog.Default(),
		Now:      opts.now,
	}
	if opts.setup != nil {
		opts.setup(env, &mgrCfg, &deps)
	}

	env.jobs = jobs.NewManager(mgrCfg)
	deps.Jobs = env.jobs

	srv, err := NewServer(deps)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	env.server = srv
	return env
}

func (e *testEnv) newHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(e.server)
	t.Cleanup(ts.Close)
	return ts
}

func (e *testEnv) loginCookie(t *testing.T, username, password string) *http.Cookie {
	t.Helper()
	form := url.Values{
		"username": {username},
		"password": {password},
	}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:4321"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on valid login, got %d (%s)", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie on login")
	}
	return cookies[0]
}

func TestPublicRoutesAndAuthEnforcement(t *testing.T) {
	env := newTestEnv(t)

	publicCases := []struct {
		path        string
		wantCT      string
		wantBodySub string
	}{
		{"/healthz", "text/plain", "ok"},
		{"/manifest.json", "application/manifest+json", `"Svila Export"`},
		{"/sw.js", "application/javascript", "self.addEventListener"},
		{"/static/app.css", "text/css", "--bg-canvas"},
		{"/static/app.js", "javascript", "serviceWorker"},
		{"/static/vendor/htmx.min.js", "javascript", "htmx"},
		{"/static/vendor/sse.min.js", "javascript", "sse"},
		{"/static/icons/icon-192.png", "image/png", ""},
		{"/static/icons/favicon.svg", "image/svg+xml", "<svg"},
		{"/login", "text/html", "Svila Export"},
	}

	for _, tc := range publicCases {
		t.Run("public_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()
			env.server.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s returned %d, want 200", tc.path, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.wantCT) {
				t.Fatalf("GET %s Content-Type = %q, want substring %q", tc.path, ct, tc.wantCT)
			}
			if tc.wantBodySub != "" && !strings.Contains(rec.Body.String(), tc.wantBodySub) {
				t.Fatalf("GET %s body missing %q", tc.path, tc.wantBodySub)
			}
		})
	}

	for _, protectedPath := range []string{"/", "/library", "/settings"} {
		t.Run("unauthed_redirect_"+protectedPath, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, protectedPath, nil)
			rec := httptest.NewRecorder()
			env.server.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
				t.Fatalf("GET %s expected redirect to /login, got %d %q", protectedPath, rec.Code, rec.Header().Get("Location"))
			}
		})
	}

	t.Run("unauthed_htmx_gets_hx_redirect", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("HX-Redirect") != "/login" {
			t.Fatalf("expected 401 + HX-Redirect, got %d %q", rec.Code, rec.Header().Get("HX-Redirect"))
		}
	})

	t.Run("unauthed_api_gets_401_json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/jobs", nil)
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"unauthorized"`) {
			t.Fatalf("expected 401 JSON, got %d %q", rec.Code, rec.Body.String())
		}
	})
}

func TestLoginRateLimitAndProxySpoofingProtection(t *testing.T) {
	env := newTestEnv(t)

	// Trusted proxy peer uses CF-Connecting-IP
	for i := 0; i < 5; i++ {
		form := url.Values{"username": {"owner"}, "password": {"wrong"}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.RemoteAddr = "127.0.0.1:9000"
		req.Header.Set("CF-Connecting-IP", "203.0.113.55")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, rec.Code)
		}
	}

	// 6th attempt from same CF-Connecting-IP returns 429 + Retry-After
	form := url.Values{"username": {"owner"}, "password": {"correct-padel-password"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:9000"
	req.Header.Set("CF-Connecting-IP", "203.0.113.55")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// Untrusted peer cannot bypass rate limit or impersonate another IP via CF-Connecting-IP
	for i := 0; i < 5; i++ {
		reqUntrusted := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{"username": {"owner"}, "password": {"wrong"}}.Encode()))
		reqUntrusted.RemoteAddr = "198.51.100.77:5555"
		reqUntrusted.Header.Set("CF-Connecting-IP", "198.51.100."+string(rune('1'+i)))
		reqUntrusted.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		recUntrusted := httptest.NewRecorder()
		env.server.ServeHTTP(recUntrusted, reqUntrusted)
		if recUntrusted.Code != http.StatusUnauthorized {
			t.Fatalf("untrusted attempt %d expected 401, got %d", i+1, recUntrusted.Code)
		}
	}
	reqBlocked := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{"username": {"owner"}, "password": {"wrong"}}.Encode()))
	reqBlocked.RemoteAddr = "198.51.100.77:5555"
	reqBlocked.Header.Set("CF-Connecting-IP", "198.51.100.250")
	reqBlocked.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recBlocked := httptest.NewRecorder()
	env.server.ServeHTTP(recBlocked, reqBlocked)
	if recBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected untrusted peer to be rate-limited by real IP on 6th attempt, got %d", recBlocked.Code)
	}
}

func TestAuthenticatedFlowsShareTargetSettingsAndLogout(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	t.Run("share_target_prefills_dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?text="+url.QueryEscape("Check match https://app.svila.ai/video/abc123"), nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "https://app.svila.ai/video/abc123") {
			t.Fatalf("expected shared URL pre-filled in dashboard HTML")
		}
	})

	t.Run("library_renders", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/library", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Svila Library") {
			t.Fatalf("expected 200 Library page, got %d", rec.Code)
		}
	})

	t.Run("invalid_settings_does_not_save_or_show_password_saved", func(t *testing.T) {
		form := url.Values{
			"svila_email":               {"bad@padel.example"},
			"svila_password":            {"should-not-persist"},
			"default_title_template":    {"match {dd}.{mm}.{yyyy}"},
			"default_description":       {"Recorded"},
			"default_privacy":           {"private"},
			"mp4_retention_mode":        {"keep"},
			"mp4_retention_days":        {"14"},
			"min_free_disk_gb":          {"5"},
			"download_concurrency":      {"99"},
			"download_max_mbps":         {"700"},
			"push_youtube_mode":         {"playable"},
		}
		req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on invalid download_concurrency, got %d", rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "Password saved") {
			t.Fatal("invalid POST /settings must not show Password saved")
		}
		if strings.Contains(body, "should-not-persist") {
			t.Fatal("invalid POST /settings leaked plaintext password")
		}

		user, err := env.store.GetUserByUsername(context.Background(), "owner")
		if err != nil {
			t.Fatalf("GetUserByUsername: %v", err)
		}
		st, err := env.store.GetUserSettings(context.Background(), user.ID)
		if err != nil {
			t.Fatalf("GetUserSettings: %v", err)
		}
		if len(st.SvilaPasswordEnc) != 0 || st.SvilaEmail != "" {
			t.Fatalf("expected settings untouched after 400, got email=%q enc_len=%d", st.SvilaEmail, len(st.SvilaPasswordEnc))
		}
	})

	t.Run("settings_save_encrypts_svila_password_and_never_leaks_plaintext", func(t *testing.T) {
		form := url.Values{
			"svila_email":               {"club@padel.example"},
			"svila_password":            {"super-secret-svila-pw"},
			"default_title_template":    {"match {dd}.{mm}.{yyyy} {club}"},
			"default_description":       {"Recorded at club"},
			"default_privacy":           {"unlisted"},
			"default_upload_enabled":    {"1"},
			"mp4_retention_mode":        {"days"},
			"mp4_retention_days":        {"21"},
			"min_free_disk_gb":          {"8"},
			"download_concurrency":      {"12"},
			"download_max_mbps":         {"450"},
			"youtube_testing_mode_warn": {"1"},
			"push_youtube_mode":         {"both"},
		}
		req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/settings?saved=1" {
			t.Fatalf("expected redirect to /settings?saved=1, got %d %q", rec.Code, rec.Header().Get("Location"))
		}

		// Verify DB stored encrypted ciphertext, not plaintext
		user, err := env.store.GetUserByUsername(context.Background(), "owner")
		if err != nil {
			t.Fatalf("GetUserByUsername: %v", err)
		}
		st, err := env.store.GetUserSettings(context.Background(), user.ID)
		if err != nil {
			t.Fatalf("GetUserSettings: %v", err)
		}
		if st.SvilaEmail != "club@padel.example" || st.DefaultPrivacy != "unlisted" ||
			st.MP4RetentionMode != "days" || st.MP4RetentionDays != 21 ||
			st.DownloadConcurrency != 12 || st.DownloadMaxMbps != 450 {
			t.Fatalf("unexpected persisted settings: %+v", st)
		}
		if bytes.Contains(st.SvilaPasswordEnc, []byte("super-secret-svila-pw")) {
			t.Fatal("svila password stored in plaintext!")
		}
		decrypted, err := env.sealer.DecryptString(st.SvilaPasswordEnc)
		if err != nil || decrypted != "super-secret-svila-pw" {
			t.Fatalf("expected encrypted svila password to decrypt cleanly, got %q err=%v", decrypted, err)
		}

		// GET /settings shows saved banner and NEVER leaks plaintext password
		getReq := httptest.NewRequest(http.MethodGet, "/settings?saved=1", nil)
		getReq.AddCookie(cookie)
		getRec := httptest.NewRecorder()
		env.server.ServeHTTP(getRec, getReq)
		body := getRec.Body.String()
		if getRec.Code != http.StatusOK || !strings.Contains(body, "Settings saved") {
			t.Fatalf("expected 200 with Settings saved banner, got %d", getRec.Code)
		}
		if strings.Contains(body, "super-secret-svila-pw") {
			t.Fatal("GET /settings leaked plaintext svila password")
		}
	})

	t.Run("api_jobs_create_validation_htmx_and_json", func(t *testing.T) {
		badReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader("url=https%3A%2F%2Fapp.svila.ai%2Fv%2F1"))
		badReq.AddCookie(cookie)
		badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		badReq.Header.Set("HX-Request", "true")
		badRec := httptest.NewRecorder()
		env.server.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), "Could not start transfer") {
			t.Fatalf("expected 400 HTMX alert on invalid URL, got %d %q", badRec.Code, badRec.Body.String())
		}

		apiReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"url":"https://app.svila.ai/videos/webcreate1","downloadOnly":true}`))
		apiReq.AddCookie(cookie)
		apiReq.Header.Set("Content-Type", "application/json")
		apiRec := httptest.NewRecorder()
		env.server.ServeHTTP(apiRec, apiReq)
		if apiRec.Code != http.StatusCreated {
			t.Fatalf("expected 201 JSON, got %d (%s)", apiRec.Code, apiRec.Body.String())
		}
		var created map[string]any
		if err := json.Unmarshal(apiRec.Body.Bytes(), &created); err != nil || created["svilaVideoId"] != "webcreate1" {
			t.Fatalf("unexpected JSON created body: %q err=%v", apiRec.Body.String(), err)
		}
	})

	t.Run("logout_revokes_session", func(t *testing.T) {
		logoutReq := httptest.NewRequest(http.MethodPost, "/logout", nil)
		logoutReq.AddCookie(cookie)
		logoutRec := httptest.NewRecorder()
		env.server.ServeHTTP(logoutRec, logoutReq)
		if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/login" {
			t.Fatalf("expected redirect to /login on logout, got %d", logoutRec.Code)
		}

		afterReq := httptest.NewRequest(http.MethodGet, "/", nil)
		afterReq.AddCookie(cookie)
		afterRec := httptest.NewRecorder()
		env.server.ServeHTTP(afterRec, afterReq)
		if afterRec.Code != http.StatusSeeOther || afterRec.Header().Get("Location") != "/login" {
			t.Fatalf("expected redirect to /login after session destroyed, got %d", afterRec.Code)
		}
	})
}

func TestJobDuplicatesEditsAndActions(t *testing.T) {
	ctx := context.Background()
	env := newTestEnvWith(t, testEnvOptions{
		configureMgr: func(mc *jobs.ManagerConfig) {
		mc.Resolver = &testResolverStub{fn: func(ctx context.Context, creds svila.Credentials, inputURL string, opts svila.ResolveOptions) (*svila.ResolvedVideo, error) {
			return &svila.ResolvedVideo{
				VideoID:      "webpipe001",
				CanonicalURL: inputURL,
				PlaylistURL:  "https://cdn.smartcourt.ai/2026-11-20/w/modified_playlist.m3u8",
				MatchDate:    "2026-11-20",
			}, nil
		}}
		mc.Downloader = &testDownloaderStub{fn: func(ctx context.Context, opts hls.DownloadOptions) (*hls.DownloadResult, error) {
			_ = os.MkdirAll(filepath.Join(opts.JobDir, "segments"), 0o750)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "local.m3u8"), []byte("#EXTM3U\n#EXTINF:1,\nsegments/000000.ts\n#EXT-X-ENDLIST\n"), 0o640)
			_ = os.WriteFile(filepath.Join(opts.JobDir, "segments", "000000.ts"), []byte("ts"), 0o640)
			return &hls.DownloadResult{DurationSeconds: 10, SegmentCount: 1}, nil
		}}
		mc.Remuxer = &testRemuxerStub{fn: func(ctx context.Context, opts ffmpeg.RemuxOptions) (*ffmpeg.RemuxResult, error) {
			_ = os.WriteFile(opts.OutputPath, []byte("0123456789abcdefMP4DATA"), 0o640)
			return &ffmpeg.RemuxResult{OutputPath: opts.OutputPath, OutputBytes: 23}, nil
		}}
		},
	})

	// Seed second user for cross-user isolation checks.
	otherHash, _ := crypto.HashPassword("other-pw")
	otherUser, err := env.store.CreateUser(ctx, "other", otherHash, false)
	if err != nil {
		t.Fatal(err)
	}
	otherCookie := env.loginCookie(t, otherUser.Username, "other-pw")
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	// 1. HTMX create job -> 201 + HX-Trigger-After-Swap: transferCreated + OOB sections.
	form := url.Values{
		"options_present": {"1"},
		"url":             {"https://app.svila.ai/videos/webact0001"},
		"title":           {"Queued Match"},
		"privacy_status":  {"private"},
		"download_only":   {"1"},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || rec.Header().Get("HX-Trigger-After-Swap") != "transferCreated" {
		t.Fatalf("expected 201 + HX-Trigger-After-Swap=transferCreated, got %d trigger=%q body=%s",
			rec.Code, rec.Header().Get("HX-Trigger-After-Swap"), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Queued Match") {
		t.Fatal("expected OOB active section to include newly created job")
	}

	// List jobs API to grab created ID.
	listReq := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
	listReq.AddCookie(cookie)
	listRec := httptest.NewRecorder()
	env.server.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs status = %d", listRec.Code)
	}
	var listBody struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil || len(listBody.Jobs) != 1 {
		t.Fatalf("unexpected /api/jobs response: %s", listRec.Body.String())
	}
	jobID, _ := listBody.Jobs[0]["id"].(string)

	// 2. Active duplicate check returns 409 even when force=1.
	dupForm := url.Values{
		"url":   {"https://app.svila.ai/videos/webact0001"},
		"force": {"1"},
	}
	dupReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(dupForm.Encode()))
	dupReq.AddCookie(cookie)
	dupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	dupReq.Header.Set("HX-Request", "true")
	dupRec := httptest.NewRecorder()
	env.server.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusConflict || !strings.Contains(dupRec.Body.String(), "Transfer already in progress") {
		t.Fatalf("expected 409 active conflict warning, got %d %q", dupRec.Code, dupRec.Body.String())
	}

	// 3. Inline edit allowed while queued; cross-user edit returns 404.
	editForm := url.Values{
		"title":              {"Updated Match Title"},
		"description":        {"Court 2"},
		"privacy_status":     {"unlisted"},
		"target_playlist_id": {"PL99"},
	}
	editReq := httptest.NewRequest(http.MethodPatch, "/api/jobs/"+jobID, strings.NewReader(editForm.Encode()))
	editReq.AddCookie(cookie)
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editReq.Header.Set("HX-Request", "true")
	editRec := httptest.NewRecorder()
	env.server.ServeHTTP(editRec, editReq)
	if editRec.Code != http.StatusOK || !strings.Contains(editRec.Body.String(), "Updated Match Title") {
		t.Fatalf("expected 200 updated job card, got %d %q", editRec.Code, editRec.Body.String())
	}

	crossEditReq := httptest.NewRequest(http.MethodPatch, "/api/jobs/"+jobID, strings.NewReader(editForm.Encode()))
	crossEditReq.AddCookie(otherCookie)
	crossEditReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossEditRec := httptest.NewRecorder()
	env.server.ServeHTTP(crossEditRec, crossEditReq)
	if crossEditRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-user edit, got %d", crossEditRec.Code)
	}

	// 4. Cancel queued job via HTTP POST /api/jobs/{id}/cancel.
	cancelReq := httptest.NewRequest(http.MethodPost, "/api/jobs/"+jobID+"/cancel", nil)
	cancelReq.AddCookie(cookie)
	cancelRec := httptest.NewRecorder()
	env.server.ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Code != http.StatusOK || !strings.Contains(cancelRec.Body.String(), `"cancelled"`) {
		t.Fatalf("expected cancelled JSON, got %d %s", cancelRec.Code, cancelRec.Body.String())
	}

	// 5. Simulate a failed job with missing segment and partial TS file -> test skip-missing endpoint.
	failedJob, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        env.owner.ID,
		SourceURL:     "https://app.svila.ai/videos/skipweb001",
		SvilaVideoID:  "skipweb001",
		Title:         "Skip Match",
		PrivacyStatus: "private",
		UploadEnabled: false,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	failedDir, _ := jobs.SafeJobDir(env.cfg.JobsDir(), failedJob.ID)
	_ = os.MkdirAll(filepath.Join(failedDir, "segments"), 0o750)
	_ = os.WriteFile(filepath.Join(failedDir, "local.m3u8"), []byte("#EXTM3U\n#EXTINF:1,\nsegments/000000.ts\n#EXTINF:1,\nsegments/000001.ts\n#EXT-X-ENDLIST\n"), 0o640)
	_ = os.WriteFile(filepath.Join(failedDir, "segments", "000000.ts"), []byte("valid-ts"), 0o640)
	if _, err := env.store.UpdateJobMissingSegments(ctx, failedJob.ID, `[{"index":1,"filename":"000001.ts","url":"x"}]`, db.ArtifactStateAvailable, "1 missing", "{}"); err != nil {
		t.Fatal(err)
	}

	skipReq := httptest.NewRequest(http.MethodPost, "/api/jobs/"+failedJob.ID+"/skip-missing", nil)
	skipReq.AddCookie(cookie)
	skipRec := httptest.NewRecorder()
	env.server.ServeHTTP(skipRec, skipReq)
	if skipRec.Code != http.StatusOK || !strings.Contains(skipRec.Body.String(), `"queued"`) {
		t.Fatalf("expected 200 queued after skip-missing, got %d %s", skipRec.Code, skipRec.Body.String())
	}

	// 6. Simulate completed download-only job -> soft duplicate warning + force=1 + QueueUpload + edit blocked in completed.
	doneJob, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        env.owner.ID,
		SourceURL:     "https://app.svila.ai/videos/doneweb001",
		SvilaVideoID:  "doneweb001",
		Title:         "Done Match",
		PrivacyStatus: "private",
		UploadEnabled: false,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	doneDir, _ := jobs.SafeJobDir(env.cfg.JobsDir(), doneJob.ID)
	_ = os.MkdirAll(doneDir, 0o750)
	_ = os.WriteFile(filepath.Join(doneDir, "match.mp4"), []byte("mp4content"), 0o640)
	if _, err := env.store.UpdateJobAssemblyComplete(ctx, doneJob.ID, 10, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.UpdateJobStage(ctx, doneJob.ID, db.JobStatusCompleted, "Done", "{}", true); err != nil {
		t.Fatal(err)
	}

	// Edit rejected with 409 on completed job.
	editCompletedReq := httptest.NewRequest(http.MethodPatch, "/api/jobs/"+doneJob.ID, strings.NewReader(editForm.Encode()))
	editCompletedReq.AddCookie(cookie)
	editCompletedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editCompletedRec := httptest.NewRecorder()
	env.server.ServeHTTP(editCompletedRec, editCompletedReq)
	if editCompletedRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 editing completed job, got %d", editCompletedRec.Code)
	}

	// Soft duplicate returns 409 with "Transfer anyway", and force=1 succeeds with 201.
	softDupReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader("url="+url.QueryEscape("https://app.svila.ai/videos/doneweb001")))
	softDupReq.AddCookie(cookie)
	softDupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	softDupReq.Header.Set("HX-Request", "true")
	softDupRec := httptest.NewRecorder()
	env.server.ServeHTTP(softDupRec, softDupReq)
	if softDupRec.Code != http.StatusConflict || !strings.Contains(softDupRec.Body.String(), "Transfer anyway") {
		t.Fatalf("expected 409 soft duplicate alert with Transfer anyway, got %d %q", softDupRec.Code, softDupRec.Body.String())
	}

	// Cancel active/queued job first? Notice soft duplicate wasn't created yet; force=1 creates it.
	forceReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader("url="+url.QueryEscape("https://app.svila.ai/videos/doneweb001")+"&force=1"))
	forceReq.AddCookie(cookie)
	forceReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	forceRec := httptest.NewRecorder()
	env.server.ServeHTTP(forceRec, forceReq)
	if forceRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect on plain form POST with force=1, got %d", forceRec.Code)
	}

	// QueueUpload on doneJob -> flips upload_enabled=true & status=queued.
	upReq := httptest.NewRequest(http.MethodPost, "/api/jobs/"+doneJob.ID+"/upload", nil)
	upReq.AddCookie(cookie)
	upRec := httptest.NewRecorder()
	env.server.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusOK || !strings.Contains(upRec.Body.String(), `"uploadEnabled":true`) {
		t.Fatalf("expected queued upload job JSON, got %d %s", upRec.Code, upRec.Body.String())
	}

	// DeleteJob on running job returns 409; DeleteJob on cancelled job returns 200.
	if _, err := env.store.UpdateJobStage(ctx, doneJob.ID, db.JobStatusDownloading, "Downloading", "{}", false); err != nil {
		t.Fatal(err)
	}
	delActiveReq := httptest.NewRequest(http.MethodDelete, "/api/jobs/"+doneJob.ID, nil)
	delActiveReq.AddCookie(cookie)
	delActiveRec := httptest.NewRecorder()
	env.server.ServeHTTP(delActiveRec, delActiveReq)
	if delActiveRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting active job, got %d", delActiveRec.Code)
	}

	delCancelledReq := httptest.NewRequest(http.MethodDelete, "/api/jobs/"+jobID, nil)
	delCancelledReq.AddCookie(cookie)
	delCancelledRec := httptest.NewRecorder()
	env.server.ServeHTTP(delCancelledRec, delCancelledReq)
	if delCancelledRec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting cancelled job, got %d %s", delCancelledRec.Code, delCancelledRec.Body.String())
	}
}

func TestSSEStreamingAndUserIsolation(t *testing.T) {
	env := newTestEnv(t)
	env.sse.HeartbeatInterval = 50 * time.Millisecond

	otherHash, _ := crypto.HashPassword("other-pw")
	if _, err := env.store.CreateUser(context.Background(), "other", otherHash, false); err != nil {
		t.Fatal(err)
	}

	ownerCookie := env.loginCookie(t, "owner", "correct-padel-password")
	otherCookie := env.loginCookie(t, "other", "other-pw")

	ts := env.newHTTPServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	openSSE := func(c *http.Cookie) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(c)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	ownerResp := openSSE(ownerCookie)
	defer func() { _ = ownerResp.Body.Close() }()
	otherResp := openSSE(otherCookie)
	defer func() { _ = otherResp.Body.Close() }()

	if ct := ownerResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected SSE Content-Type: %q", ct)
	}
	if xab := ownerResp.Header.Get("X-Accel-Buffering"); xab != "no" {
		t.Fatalf("expected X-Accel-Buffering=no, got %q", xab)
	}

	ownerLines := make(chan string, 64)
	go func() {
		r := bufio.NewReader(ownerResp.Body)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				ownerLines <- line
			}
			if err != nil {
				close(ownerLines)
				return
			}
		}
	}()

	otherLines := make(chan string, 64)
	go func() {
		r := bufio.NewReader(otherResp.Body)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				otherLines <- line
			}
			if err != nil {
				close(otherLines)
				return
			}
		}
	}()

	// Wait for initial ping frame on owner stream.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case line := <-ownerLines:
			if strings.HasPrefix(line, "event: ping") {
				goto PingSeen
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial SSE ping")
		}
	}
PingSeen:

	// Submitting a job for owner triggers jobs-active SSE HTML fragment ONLY for owner.
	created, err := env.jobs.Submit(context.Background(), env.owner.ID, CreateJobInputForWebTest("https://app.svila.ai/videos/ssevid0001", "SSE Match"))
	if err != nil {
		t.Fatal(err)
	}

	// Emit granular EventProgress for created job.
	progSnap := *created
	progSnap.Status = db.JobStatusDownloading
	progSnap.Message = "Downloading segments…"
	progSnap.ProgressJSON = jobs.MarshalProgressJSON(jobs.JobProgress{
		Stage: db.JobStatusDownloading,
		Download: &jobs.DownloadMetrics{
			Percent:           50,
			ProcessedSegments: 5,
			SegmentCount:      10,
		},
	})
	env.server.handleJobEvent(jobs.Event{
		Kind:   jobs.EventProgress,
		UserID: env.owner.ID,
		JobID:  created.ID,
		Job:    &progSnap,
	})

	var sawActive, sawProgress bool
	var inProgressEvent bool
	var progressData strings.Builder
	deadline2 := time.After(2 * time.Second)
	for !(sawActive && sawProgress) {
		select {
		case line := <-ownerLines:
			if strings.Contains(line, "event: jobs-active") {
				sawActive = true
				inProgressEvent = false
			} else if strings.Contains(line, "event: job-progress-"+created.ID) {
				inProgressEvent = true
			} else if inProgressEvent {
				if line == "\n" {
					sawProgress = true
					inProgressEvent = false
				} else {
					progressData.WriteString(line)
				}
			}
		case <-deadline2:
			t.Fatalf("timed out waiting for owner SSE events (active=%v progress=%v)", sawActive, sawProgress)
		}
	}
	progHTML := progressData.String()
	if !strings.Contains(progHTML, "50%") {
		t.Fatalf("expected granular job-progress HTML to include 50%%, got %q", progHTML)
	}
	if strings.Contains(progHTML, "<video") || strings.Contains(progHTML, "Edit details") {
		t.Fatalf("granular job-progress payload must exclude <video> and Edit details drawer, got %q", progHTML)
	}

	// Verify other user never received owner's job event.
	drainTimer := time.After(120 * time.Millisecond)
	for {
		select {
		case line, ok := <-otherLines:
			if !ok {
				goto DrainDone
			}
			if strings.Contains(line, created.ID) || strings.Contains(line, "SSE Match") {
				t.Fatalf("SSE isolation violation: other user received %q", line)
			}
		case <-drainTimer:
			goto DrainDone
		}
	}
DrainDone:
}

func TestDashboardJobViewsKeepActiveJobsBeyondHistoryLimit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	active, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:       env.owner.ID,
		SourceURL:    "https://app.svila.ai/videos/active-old",
		SvilaVideoID: "active-old",
		Title:        "Active job",
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked active: %v", err)
	}
	if _, err := env.store.DB().ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = ?`, db.FormatTime(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)), active.ID); err != nil {
		t.Fatalf("age active job: %v", err)
	}
	for i := 0; i < 101; i++ {
		videoID := fmt.Sprintf("history-%03d", i)
		history, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
			UserID:       env.owner.ID,
			SourceURL:    "https://app.svila.ai/videos/" + videoID,
			SvilaVideoID: videoID,
			Title:        videoID,
		}, false)
		if err != nil {
			t.Fatalf("CreateJobChecked history %d: %v", i, err)
		}
		if _, err := env.store.UpdateJobStage(ctx, history.ID, db.JobStatusCompleted, "Done", "{}", true); err != nil {
			t.Fatalf("UpdateJobStage history %d: %v", i, err)
		}
	}

	assertActiveInHTML := func(label, body string) {
		t.Helper()
		if !strings.Contains(body, active.ID) {
			t.Errorf("%s omitted active job %q", label, active.ID)
		}
	}

	dashboardReq := httptest.NewRequest(http.MethodGet, "/", nil)
	dashboardReq.AddCookie(cookie)
	dashboardRec := httptest.NewRecorder()
	env.server.ServeHTTP(dashboardRec, dashboardReq)
	if dashboardRec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d: %s", dashboardRec.Code, dashboardRec.Body.String())
	}
	assertActiveInHTML("initial dashboard", dashboardRec.Body.String())

	listReq := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
	listReq.AddCookie(cookie)
	listRec := httptest.NewRecorder()
	env.server.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs status = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listBody struct {
		Jobs []jobJSON `json:"jobs"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("decode /api/jobs response: %v", err)
	}
	foundActive := false
	for _, job := range listBody.Jobs {
		foundActive = foundActive || job.ID == active.ID
	}
	if !foundActive || len(listBody.Jobs) != 101 {
		t.Fatalf("expected active job and 100 history rows in list, foundActive=%v count=%d", foundActive, len(listBody.Jobs))
	}

	partialReq := httptest.NewRequest(http.MethodGet, "/partials/jobs", nil)
	partialReq.AddCookie(cookie)
	partialRec := httptest.NewRecorder()
	env.server.ServeHTTP(partialRec, partialReq)
	if partialRec.Code != http.StatusOK {
		t.Fatalf("GET /partials/jobs status = %d: %s", partialRec.Code, partialRec.Body.String())
	}
	assertActiveInHTML("OOB partial", partialRec.Body.String())

	client, unsubscribe := env.sse.Subscribe(env.owner.ID)
	defer unsubscribe()
	env.server.handleJobEvent(jobs.Event{
		Kind:          jobs.EventTransition,
		UserID:        env.owner.ID,
		ActiveChanged: true,
	})
	select {
	case message := <-client.C:
		if !strings.Contains(string(message), "event: jobs-active") || !strings.Contains(string(message), active.ID) {
			t.Fatalf("SSE active update omitted active job: %s", message)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE active update")
	}
}

func CreateJobInputForWebTest(urlStr, title string) jobs.CreateJobInput {
	return jobs.CreateJobInput{
		URL:              urlStr,
		Title:            title,
		HasUploadEnabled: true,
		UploadEnabled:    false,
	}
}

func TestVideoRangePlaybackDownloadAndSettingsDiskPanel(t *testing.T) {
	env := newTestEnvWith(t, testEnvOptions{
		freeSpaceFn: func(string) (uint64, error) {
			return 1 << 30, nil // 1 GiB free for disk warning test
		},
	})
	ctx := context.Background()

	otherHash, _ := crypto.HashPassword("other-pw")
	otherUser, err := env.store.CreateUser(ctx, "other", otherHash, false)
	if err != nil {
		t.Fatal(err)
	}
	otherCookie := env.loginCookie(t, otherUser.Username, "other-pw")
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	// Create a completed download-only job with an MP4 file on disk.
	job, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        env.owner.ID,
		SourceURL:     "https://app.svila.ai/videos/mp4play001",
		SvilaVideoID:  "mp4play001",
		Title:         `Padel "Final": 26/11`,
		PrivacyStatus: "private",
		UploadEnabled: false,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	jobDir, _ := jobs.SafeJobDir(env.cfg.JobsDir(), job.ID)
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "match.mp4"), payload, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.UpdateJobAssemblyComplete(ctx, job.ID, int64(len(payload)), "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.UpdateJobStage(ctx, job.ID, db.JobStatusCompleted, "Ready", "{}", true); err != nil {
		t.Fatal(err)
	}

	// 1. HEAD /api/jobs/{id}/video returns 200 + Accept-Ranges + Content-Length.
	headReq := httptest.NewRequest(http.MethodHead, "/api/jobs/"+job.ID+"/video", nil)
	headReq.AddCookie(cookie)
	headRec := httptest.NewRecorder()
	env.server.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK ||
		headRec.Header().Get("Accept-Ranges") != "bytes" ||
		headRec.Header().Get("Content-Length") != fmt.Sprintf("%d", len(payload)) {
		t.Fatalf("unexpected HEAD /video response: code=%d headers=%v", headRec.Code, headRec.Header())
	}

	// 2. GET with Range: bytes=0-15 returns 206 Partial Content and exact slice.
	rangeReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+job.ID+"/video", nil)
	rangeReq.AddCookie(cookie)
	rangeReq.Header.Set("Range", "bytes=0-15")
	rangeRec := httptest.NewRecorder()
	env.server.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rangeRec.Code)
	}
	if got := rangeRec.Body.String(); got != string(payload[:16]) {
		t.Fatalf("range body = %q, want %q", got, string(payload[:16]))
	}

	// 3. GET ?download=1 returns sanitized Content-Disposition: attachment.
	dlReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+job.ID+"/video?download=1", nil)
	dlReq.AddCookie(cookie)
	dlRec := httptest.NewRecorder()
	env.server.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on download, got %d", dlRec.Code)
	}
	cd := dlRec.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, ".mp4") || strings.Contains(cd, "/") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}

	// 4. Cross-user video access returns 404.
	crossReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+job.ID+"/video", nil)
	crossReq.AddCookie(otherCookie)
	crossRec := httptest.NewRecorder()
	env.server.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-user /video, got %d", crossRec.Code)
	}

	// 5. GET /partials/jobs and /partials/jobs/{id} render expected HTML fragments.
	partReq := httptest.NewRequest(http.MethodGet, "/partials/jobs", nil)
	partReq.AddCookie(cookie)
	partRec := httptest.NewRecorder()
	env.server.ServeHTTP(partRec, partReq)
	if partRec.Code != http.StatusOK || !strings.Contains(partRec.Body.String(), "mp4play001") {
		t.Fatalf("expected /partials/jobs to include job card, code=%d", partRec.Code)
	}

	cardReq := httptest.NewRequest(http.MethodGet, "/partials/jobs/"+job.ID, nil)
	cardReq.AddCookie(cookie)
	cardRec := httptest.NewRecorder()
	env.server.ServeHTTP(cardRec, cardReq)
	if cardRec.Code != http.StatusOK || !strings.Contains(cardRec.Body.String(), "Preview MP4") {
		t.Fatalf("expected /partials/jobs/{id} to include Preview MP4, code=%d", cardRec.Code)
	}

	// Verify ready card shows "Retry upload" and NOT duplicate "Upload to YouTube".
	readyJob, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        env.owner.ID,
		SourceURL:     "https://app.svila.ai/videos/readycard1",
		SvilaVideoID:  "readycard1",
		Title:         "Ready Match",
		PrivacyStatus: "private",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	readyDir, _ := jobs.SafeJobDir(env.cfg.JobsDir(), readyJob.ID)
	_ = os.MkdirAll(readyDir, 0o750)
	_ = os.WriteFile(filepath.Join(readyDir, "match.mp4"), payload, 0o640)
	if _, err := env.store.UpdateJobAssemblyComplete(ctx, readyJob.ID, int64(len(payload)), "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.UpdateJobStage(ctx, readyJob.ID, db.JobStatusReady, "Ready", "{}", false); err != nil {
		t.Fatal(err)
	}
	readyCardReq := httptest.NewRequest(http.MethodGet, "/partials/jobs/"+readyJob.ID, nil)
	readyCardReq.AddCookie(cookie)
	readyCardRec := httptest.NewRecorder()
	env.server.ServeHTTP(readyCardRec, readyCardReq)
	readyHTML := readyCardRec.Body.String()
	if readyCardRec.Code != http.StatusOK || !strings.Contains(readyHTML, "Retry upload") || strings.Contains(readyHTML, "Upload to YouTube") {
		t.Fatalf("expected ready card to show Retry upload without Upload to YouTube, code=%d body=%s", readyCardRec.Code, readyHTML)
	}

	// Verify GET /settings shows 2 MP4 file(s) while both MP4s are on disk.
	setBeforeReq := httptest.NewRequest(http.MethodGet, "/settings", nil)
	setBeforeReq.AddCookie(cookie)
	setBeforeRec := httptest.NewRecorder()
	env.server.ServeHTTP(setBeforeRec, setBeforeReq)
	if setBeforeRec.Code != http.StatusOK || !strings.Contains(setBeforeRec.Body.String(), "2 MP4 file(s)") {
		t.Fatalf("expected settings page with 2 MP4 file(s), code=%d", setBeforeRec.Code)
	}

	// Verify rune-safe filename sanitization with long multi-byte UTF-8 input.
	utf8Name := sanitizeDownloadFilename(strings.Repeat("🎾Padel", 40), "utf8vid")
	if !utf8.ValidString(utf8Name) || !strings.HasSuffix(utf8Name, ".mp4") {
		t.Fatalf("expected valid UTF-8 .mp4 filename, got %q", utf8Name)
	}

	// 6. Delete MP4 removes file from disk, preserves history row, and /video returns 404.
	delMP4Req := httptest.NewRequest(http.MethodDelete, "/api/jobs/"+job.ID+"/mp4", nil)
	delMP4Req.AddCookie(cookie)
	delMP4Rec := httptest.NewRecorder()
	env.server.ServeHTTP(delMP4Rec, delMP4Req)
	if delMP4Rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting MP4, got %d", delMP4Rec.Code)
	}
	afterVideoReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+job.ID+"/video", nil)
	afterVideoReq.AddCookie(cookie)
	afterVideoRec := httptest.NewRecorder()
	env.server.ServeHTTP(afterVideoRec, afterVideoReq)
	if afterVideoRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after MP4 deleted, got %d", afterVideoRec.Code)
	}

	// 7. GET /settings displays live disk usage, updated 1 MP4 file(s), and below-guard alert when MinFreeDiskGB exceeds free disk.
	st, err := env.store.GetUserSettings(ctx, env.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.MinFreeDiskGB = 1000000 // 1 PB ensures real Statfs free bytes are below guard
	if err := env.store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatal(err)
	}

	setReq := httptest.NewRequest(http.MethodGet, "/settings", nil)
	setReq.AddCookie(cookie)
	setRec := httptest.NewRecorder()
	env.server.ServeHTTP(setRec, setReq)
	body := setRec.Body.String()
	if setRec.Code != http.StatusOK ||
		!strings.Contains(body, "1 MP4 file(s)") ||
		!strings.Contains(body, "Free disk space below minimum guard") {
		t.Fatalf("expected settings page with 1 MP4 file(s) and low-disk alert, code=%d", setRec.Code)
	}
	_ = io.Discard
}

func TestYouTubeOAuthPlaylistsWarningsAndRetryPlaylist(t *testing.T) {
	ctx := context.Background()

	var playlistFailOnce atomic.Bool
	playlistFailOnce.Store(true)

	mockYT := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			_ = r.ParseForm()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "yt-access-1",
				"refresh_token": "yt-refresh-1",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/playlists":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "PL_PADEL", "snippet": map[string]any{"title": "Padel Matches"}, "status": map[string]any{"privacyStatus": "unlisted"}},
					{"id": "PL_TOURN", "snippet": map[string]any{"title": "Tournaments"}, "status": map[string]any{"privacyStatus": "private"}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/youtube/v3/playlistItems":
			w.Header().Set("Content-Type", "application/json")
			if playlistFailOnce.Swap(false) {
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
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pli_retry_ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockYT.Close()

	var clockNs atomic.Int64
	baseNow := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clockNs.Store(baseNow.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clockNs.Load()).UTC() }

	env := newTestEnvWith(t, testEnvOptions{
		configureConfig: func(cfg *config.Config) {
			cfg.YouTubeClientID = "yt-client-id"
			cfg.YouTubeClientSecret = "yt-client-secret"
		},
		now: nowFn,
		setup: func(env *testEnv, mgrCfg *jobs.ManagerConfig, deps *Dependencies) {
			ytSvc := youtube.NewService(youtube.ServiceOptions{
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
			})
			mgrCfg.Uploader = ytSvc
			mgrCfg.PlaylistAdder = ytSvc
			mgrCfg.StatusChecker = ytSvc
			mgrCfg.Now = nowFn
			deps.YouTube = ytSvc
		},
	})
	store := env.store
	owner := env.owner
	srv := env.server

	otherHash, _ := crypto.HashPassword("other-padel-password")
	otherUser, err := store.CreateUser(ctx, "other", otherHash, false)
	if err != nil {
		t.Fatal(err)
	}

	login := func(username, password string) *http.Cookie {
		return env.loginCookie(t, username, password)
	}

	ownerCookie := login("owner", "correct-padel-password")
	otherCookie := login(otherUser.Username, "other-padel-password")

	// 1. Connect sets HttpOnly SameSite=Lax state cookie & redirects to Google OAuth URL with youtube.force-ssl.
	connReq := httptest.NewRequest(http.MethodPost, "/api/youtube/connect", nil)
	connReq.AddCookie(ownerCookie)
	connRec := httptest.NewRecorder()
	srv.ServeHTTP(connRec, connReq)
	if connRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on connect, got %d", connRec.Code)
	}
	locURL, err := url.Parse(connRec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	oauthState := locURL.Query().Get("state")
	if oauthState == "" || locURL.Query().Get("scope") != youtube.ScopeForceSSL {
		t.Fatalf("unexpected oauth redirect URL: %s", locURL.String())
	}
	var stateCookie *http.Cookie
	for _, c := range connRec.Result().Cookies() {
		if c.Name == ytOAuthStateCookieName {
			stateCookie = c
			break
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly || stateCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected HttpOnly SameSite=Lax state cookie, got %+v", stateCookie)
	}

	// 2. Callback CSRF guards: missing cookie -> 400, mismatched state -> 400, cross-user cookie -> 400.
	noCookieReq := httptest.NewRequest(http.MethodGet, "/api/youtube/callback?code=c1&state="+url.QueryEscape(oauthState), nil)
	noCookieReq.AddCookie(ownerCookie)
	noCookieRec := httptest.NewRecorder()
	srv.ServeHTTP(noCookieRec, noCookieReq)
	if noCookieRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without state cookie, got %d", noCookieRec.Code)
	}

	badStateReq := httptest.NewRequest(http.MethodGet, "/api/youtube/callback?code=c1&state=wrong-state", nil)
	badStateReq.AddCookie(ownerCookie)
	badStateReq.AddCookie(stateCookie)
	badStateRec := httptest.NewRecorder()
	srv.ServeHTTP(badStateRec, badStateReq)
	if badStateRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on mismatched state, got %d", badStateRec.Code)
	}

	crossUserReq := httptest.NewRequest(http.MethodGet, "/api/youtube/callback?code=c1&state="+url.QueryEscape(oauthState), nil)
	crossUserReq.AddCookie(otherCookie)
	crossUserReq.AddCookie(stateCookie)
	crossUserRec := httptest.NewRecorder()
	srv.ServeHTTP(crossUserRec, crossUserReq)
	if crossUserRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on cross-user state cookie, got %d", crossUserRec.Code)
	}

	// 3. Valid callback exchanges code, persists encrypted tokens, and redirects to Settings.
	cbReq := httptest.NewRequest(http.MethodGet, "/api/youtube/callback?code=auth-code-1&state="+url.QueryEscape(oauthState), nil)
	cbReq.AddCookie(ownerCookie)
	cbReq.AddCookie(stateCookie)
	cbRec := httptest.NewRecorder()
	srv.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusSeeOther || !strings.Contains(cbRec.Header().Get("Location"), "/settings?yt=connected") {
		t.Fatalf("expected redirect to /settings?yt=connected, got %d %s", cbRec.Code, cbRec.Header().Get("Location"))
	}

	// 4. Playlists JSON & HTMX partial + saving default_playlist_id in Settings.
	plReq := httptest.NewRequest(http.MethodGet, "/api/youtube/playlists", nil)
	plReq.AddCookie(ownerCookie)
	plRec := httptest.NewRecorder()
	srv.ServeHTTP(plRec, plReq)
	if plRec.Code != http.StatusOK || !strings.Contains(plRec.Body.String(), "PL_PADEL") {
		t.Fatalf("expected playlists JSON with PL_PADEL, got %d %s", plRec.Code, plRec.Body.String())
	}

	plHTMXReq := httptest.NewRequest(http.MethodGet, "/api/youtube/playlists?refresh=1&selected=PL_PADEL", nil)
	plHTMXReq.AddCookie(ownerCookie)
	plHTMXReq.Header.Set("HX-Request", "true")
	plHTMXRec := httptest.NewRecorder()
	srv.ServeHTTP(plHTMXRec, plHTMXReq)
	if plHTMXRec.Code != http.StatusOK || !strings.Contains(plHTMXRec.Body.String(), `id="default-playlist-field"`) || !strings.Contains(plHTMXRec.Body.String(), "Padel Matches") {
		t.Fatalf("expected HTMX playlist partial, got %d %s", plHTMXRec.Code, plHTMXRec.Body.String())
	}

	// Save default_playlist_id in Settings and verify Dashboard shows it selected & topbar shows YouTube connected.
	saveSetForm := url.Values{
		"svila_email":               {""},
		"default_title_template":    {"padel {dd}.{mm}.{yyyy}"},
		"default_description":       {"Match"},
		"default_privacy":           {"unlisted"},
		"default_playlist_id":       {"PL_PADEL"},
		"default_upload_enabled":    {"1"},
		"youtube_testing_mode_warn": {"1"},
		"push_youtube_mode":         {"playable"},
		"mp4_retention_mode":        {"keep"},
		"mp4_retention_days":        {"14"},
		"min_free_disk_gb":          {"5"},
		"download_concurrency":      {"16"},
		"download_max_mbps":         {"700"},
	}
	saveSetReq := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(saveSetForm.Encode()))
	saveSetReq.AddCookie(ownerCookie)
	saveSetReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveSetRec := httptest.NewRecorder()
	srv.ServeHTTP(saveSetRec, saveSetReq)
	if saveSetRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 saving settings, got %d", saveSetRec.Code)
	}

	dashReq := httptest.NewRequest(http.MethodGet, "/", nil)
	dashReq.AddCookie(ownerCookie)
	dashRec := httptest.NewRecorder()
	srv.ServeHTTP(dashRec, dashReq)
	dashBody := dashRec.Body.String()
	if dashRec.Code != http.StatusOK || !strings.Contains(dashBody, "YouTube connected") || !strings.Contains(dashBody, "Padel Matches") {
		t.Fatalf("expected dashboard with YouTube connected and Padel Matches playlist option, got %d", dashRec.Code)
	}

	// 5. Advance clock to Day 6 -> Testing-mode warning appears on dashboard and /api/youtube/status.
	clockNs.Store(baseNow.Add(6 * 24 * time.Hour).UnixNano())
	statReq := httptest.NewRequest(http.MethodGet, "/api/youtube/status", nil)
	statReq.AddCookie(ownerCookie)
	statRec := httptest.NewRecorder()
	srv.ServeHTTP(statRec, statReq)
	if statRec.Code != http.StatusOK || !strings.Contains(statRec.Body.String(), `"expiringSoon":true`) {
		t.Fatalf("expected expiringSoon=true at day 6, got %d %s", statRec.Code, statRec.Body.String())
	}

	dashWarnReq := httptest.NewRequest(http.MethodGet, "/", nil)
	dashWarnReq.AddCookie(ownerCookie)
	dashWarnRec := httptest.NewRecorder()
	srv.ServeHTTP(dashWarnRec, dashWarnReq)
	if !strings.Contains(dashWarnRec.Body.String(), "YouTube expiring") || !strings.Contains(dashWarnRec.Body.String(), "day 6 of 7") {
		t.Fatalf("expected day 6 warning banner and chip on dashboard")
	}

	// Disable youtube_testing_mode_warn -> day 6 warning disappears.
	saveSetForm.Set("youtube_testing_mode_warn", "0")
	saveNoWarnReq := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(saveSetForm.Encode()))
	saveNoWarnReq.AddCookie(ownerCookie)
	saveNoWarnReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.ServeHTTP(httptest.NewRecorder(), saveNoWarnReq)

	dashNoWarnReq := httptest.NewRequest(http.MethodGet, "/", nil)
	dashNoWarnReq.AddCookie(ownerCookie)
	dashNoWarnRec := httptest.NewRecorder()
	srv.ServeHTTP(dashNoWarnRec, dashNoWarnReq)
	if strings.Contains(dashNoWarnRec.Body.String(), "day 6 of 7") {
		t.Fatalf("expected day 6 warning hidden when toggle disabled")
	}

	// 6. Partial playlist failure + Retry add to playlist + SD/HD processing pills & JSON API.
	ytJob, err := store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:           owner.ID,
		SourceURL:        "https://app.svila.ai/videos/ytpartial1",
		SvilaVideoID:     "ytpartial1",
		Title:            "Partial Playlist Job",
		PrivacyStatus:    "unlisted",
		TargetPlaylistID: "PL_PADEL",
		UploadEnabled:    true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateJobUploadComplete(
		ctx,
		ytJob.ID,
		"yt_vid_999",
		"https://www.youtube.com/watch?v=yt_vid_999",
		false,
		"target YouTube playlist was not found",
		"Playable on YouTube (SD) — waiting for HD processing…",
		`{"stage":"youtube_processing"}`,
		`{"playable":true,"hdReady":false,"definition":"sd","sourceQuality":"1080p","processingStatus":"processing"}`,
	); err != nil {
		t.Fatal(err)
	}

	// JSON GET includes playlistAdded, playlistError, ytProcessing.
	getJSONReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+ytJob.ID, nil)
	getJSONReq.AddCookie(ownerCookie)
	getJSONRec := httptest.NewRecorder()
	srv.ServeHTTP(getJSONRec, getJSONReq)
	if getJSONRec.Code != http.StatusOK ||
		!strings.Contains(getJSONRec.Body.String(), `"playlistAdded":false`) ||
		!strings.Contains(getJSONRec.Body.String(), `"sourceQuality":"1080p"`) {
		t.Fatalf("unexpected job JSON: %d %s", getJSONRec.Code, getJSONRec.Body.String())
	}

	// Card partial shows SD playable pill, Waiting for HD pill, playlist warning, and Retry add to playlist button.
	cardReq := httptest.NewRequest(http.MethodGet, "/partials/jobs/"+ytJob.ID, nil)
	cardReq.AddCookie(ownerCookie)
	cardRec := httptest.NewRecorder()
	srv.ServeHTTP(cardRec, cardReq)
	cardHTML := cardRec.Body.String()
	if cardRec.Code != http.StatusOK ||
		!strings.Contains(cardHTML, "SD playable") ||
		!strings.Contains(cardHTML, "Waiting for HD") ||
		!strings.Contains(cardHTML, "Retry add to playlist") {
		t.Fatalf("unexpected youtube_processing card HTML: code=%d body=%s", cardRec.Code, cardHTML)
	}

	// Retry playlist once -> 502; retry again -> 200 and playlistAdded=true.
	retry1Req := httptest.NewRequest(http.MethodPost, "/api/jobs/"+ytJob.ID+"/retry-playlist", nil)
	retry1Req.AddCookie(ownerCookie)
	retry1Req.Header.Set("Accept", "application/json")
	retry1Rec := httptest.NewRecorder()
	srv.ServeHTTP(retry1Rec, retry1Req)
	if retry1Rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on failed retry-playlist, got %d %s", retry1Rec.Code, retry1Rec.Body.String())
	}

	retry2Req := httptest.NewRequest(http.MethodPost, "/api/jobs/"+ytJob.ID+"/retry-playlist", nil)
	retry2Req.AddCookie(ownerCookie)
	retry2Req.Header.Set("Accept", "application/json")
	retry2Rec := httptest.NewRecorder()
	srv.ServeHTTP(retry2Rec, retry2Req)
	if retry2Rec.Code != http.StatusOK || !strings.Contains(retry2Rec.Body.String(), `"playlistAdded":true`) {
		t.Fatalf("expected 200 and playlistAdded=true on retry-playlist, got %d %s", retry2Rec.Code, retry2Rec.Body.String())
	}

	// 7. invalid_grant alert MUST show even with youtube_testing_mode_warn=false.
	if err := store.MarkYouTubeAuthError(ctx, owner.ID, youtube.InvalidGrantUserMessage, true); err != nil {
		t.Fatal(err)
	}
	expiredDashReq := httptest.NewRequest(http.MethodGet, "/", nil)
	expiredDashReq.AddCookie(ownerCookie)
	expiredDashRec := httptest.NewRecorder()
	srv.ServeHTTP(expiredDashRec, expiredDashReq)
	if !strings.Contains(expiredDashRec.Body.String(), "YouTube expired") || !strings.Contains(expiredDashRec.Body.String(), "invalid_grant") {
		t.Fatalf("expected red YouTube expired chip and invalid_grant banner even when warning toggle is off")
	}

	// 8. Disconnect clears tokens/error and preserves default_playlist_id.
	discReq := httptest.NewRequest(http.MethodPost, "/api/youtube/disconnect", nil)
	discReq.AddCookie(ownerCookie)
	discRec := httptest.NewRecorder()
	srv.ServeHTTP(discRec, discReq)
	if discRec.Code != http.StatusSeeOther || !strings.Contains(discRec.Header().Get("Location"), "/settings?yt=disconnected") {
		t.Fatalf("expected redirect to /settings?yt=disconnected, got %d %s", discRec.Code, discRec.Header().Get("Location"))
	}
	finalSet, _ := store.GetUserSettings(ctx, owner.ID)
	if len(finalSet.YouTubeTokensEnc) != 0 || finalSet.YouTubeAuthError != "" || finalSet.DefaultPlaylistID != "PL_PADEL" {
		t.Fatalf("unexpected final settings after disconnect: %+v", finalSet)
	}
}

func TestProductionAuditFixes(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	// 1. /favicon.ico returns 200 image/svg+xml instead of 404.
	favReq := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	favRec := httptest.NewRecorder()
	env.server.ServeHTTP(favRec, favReq)
	if favRec.Code != http.StatusOK || !strings.Contains(favRec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("expected 200 image/svg+xml on /favicon.ico, got %d %q", favRec.Code, favRec.Header().Get("Content-Type"))
	}

	// 2. Unknown HTML route renders styled 404 page (authed & unauthed), unknown /api/* returns JSON 404.
	nfAuthedReq := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	nfAuthedReq.AddCookie(cookie)
	nfAuthedRec := httptest.NewRecorder()
	env.server.ServeHTTP(nfAuthedRec, nfAuthedReq)
	if nfAuthedRec.Code != http.StatusNotFound || !strings.Contains(nfAuthedRec.Body.String(), "Back to Transfers") {
		t.Fatalf("expected styled authed 404 page, got %d %q", nfAuthedRec.Code, nfAuthedRec.Body.String())
	}

	nfAnonReq := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	nfAnonRec := httptest.NewRecorder()
	env.server.ServeHTTP(nfAnonRec, nfAnonReq)
	if nfAnonRec.Code != http.StatusNotFound || !strings.Contains(nfAnonRec.Body.String(), "Go to Sign in") {
		t.Fatalf("expected styled unauthed 404 page, got %d %q", nfAnonRec.Code, nfAnonRec.Body.String())
	}

	nfAPIReq := httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil)
	nfAPIReq.AddCookie(cookie)
	nfAPIRec := httptest.NewRecorder()
	env.server.ServeHTTP(nfAPIRec, nfAPIReq)
	if nfAPIRec.Code != http.StatusNotFound || !strings.Contains(nfAPIRec.Body.String(), `"not found"`) {
		t.Fatalf("expected JSON 404 for /api/*, got %d %q", nfAPIRec.Code, nfAPIRec.Body.String())
	}

	// 3. Settings rejects default_description > 5000 chars and default_title_template > 200 chars.
	longDescForm := url.Values{
		"default_title_template": {"{court} {dd}.{mm}.{yyyy}"},
		"default_description":    {strings.Repeat("x", 5001)},
		"default_privacy":        {"private"},
		"push_youtube_mode":      {"playable"},
		"mp4_retention_mode":     {"keep"},
		"mp4_retention_days":     {"14"},
		"min_free_disk_gb":       {"5"},
		"download_concurrency":   {"16"},
		"download_max_mbps":      {"0"},
	}
	longDescReq := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(longDescForm.Encode()))
	longDescReq.AddCookie(cookie)
	longDescReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	longDescRec := httptest.NewRecorder()
	env.server.ServeHTTP(longDescRec, longDescReq)
	if longDescRec.Code != http.StatusBadRequest || !strings.Contains(longDescRec.Body.String(), "5000 characters") {
		t.Fatalf("expected 400 for >5000 description, got %d", longDescRec.Code)
	}

	// 4. DeleteMP4 is blocked with 409 while a job is queued for YouTube upload.
	ctx := context.Background()
	queuedJob, err := env.store.CreateJobChecked(ctx, db.CreateJobParams{
		UserID:        env.owner.ID,
		SourceURL:     "https://app.svila.ai/videos/queuedmp401",
		SvilaVideoID:  "queuedmp401",
		Title:         "Queued Upload Match",
		PrivacyStatus: "private",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	qDir, _ := jobs.SafeJobDir(env.cfg.JobsDir(), queuedJob.ID)
	_ = os.MkdirAll(qDir, 0o750)
	_ = os.WriteFile(filepath.Join(qDir, "match.mp4"), []byte("mp4bytes"), 0o640)
	if _, err := env.store.UpdateJobAssemblyComplete(ctx, queuedJob.ID, 8, "{}"); err != nil {
		t.Fatal(err)
	}

	delMP4Req := httptest.NewRequest(http.MethodDelete, "/api/jobs/"+queuedJob.ID+"/mp4", nil)
	delMP4Req.AddCookie(cookie)
	delMP4Rec := httptest.NewRecorder()
	env.server.ServeHTTP(delMP4Rec, delMP4Req)
	if delMP4Rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting MP4 of queued job, got %d %s", delMP4Rec.Code, delMP4Rec.Body.String())
	}
}
