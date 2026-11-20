package web

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/sse"
	"github.com/dusaan-m/svila-export/internal/svila"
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
		Store:     store,
		Sealer:    sealer,
		DataDir:   dataDir,
		JobsDir:   cfg.JobsDir(),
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

	for _, protectedPath := range []string{"/settings"} {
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

func TestSettingsBasic(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.loginCookie(t, "owner", "correct-padel-password")

	t.Run("invalid_settings_does_not_save_or_show_password_saved", func(t *testing.T) {
		form := url.Values{
			"svila_email":            {"bad@padel.example"},
			"svila_password":         {"should-not-persist"},
			"default_title_template": {"match {dd}.{mm}.{yyyy}"},
			"default_description":    {"Recorded"},
			"default_privacy":        {"private"},
			"mp4_retention_mode":     {"keep"},
			"mp4_retention_days":     {"14"},
			"min_free_disk_gb":       {"5"},
			"download_concurrency":   {"99"},
			"download_max_mbps":      {"700"},
			"push_youtube_mode":      {"playable"},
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

}
