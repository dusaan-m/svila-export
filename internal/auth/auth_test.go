package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
)

func TestProxyConfig_ClientIPAndHTTPS(t *testing.T) {
	prefixes, err := config.ParseTrustedProxies(config.DefaultTrustedProxies)
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	proxy := NewProxyConfig(prefixes)

	t.Run("untrusted_peer_ignores_spoofed_headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://svila.example/login", nil)
		req.RemoteAddr = "198.51.100.77:54321"
		req.Header.Set("CF-Connecting-IP", "203.0.113.1")
		req.Header.Set("X-Forwarded-For", "203.0.113.2")
		req.Header.Set("X-Forwarded-Proto", "https")

		if got := proxy.ClientIP(req); got != "198.51.100.77" {
			t.Fatalf("expected peer IP 198.51.100.77, got %q", got)
		}
		if proxy.IsHTTPS(req) {
			t.Fatal("expected IsHTTPS false for untrusted peer")
		}
	})

	t.Run("trusted_peer_honors_cf_connecting_ip_and_https", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://svila.example/login", nil)
		req.RemoteAddr = "172.18.0.5:41000"
		req.Header.Set("CF-Connecting-IP", "203.0.113.42")
		req.Header.Set("X-Forwarded-For", "198.51.100.1, 172.18.0.5")
		req.Header.Set("X-Forwarded-Proto", "https")

		if got := proxy.ClientIP(req); got != "203.0.113.42" {
			t.Fatalf("expected CF-Connecting-IP 203.0.113.42, got %q", got)
		}
		if !proxy.IsHTTPS(req) {
			t.Fatal("expected IsHTTPS true for trusted proxy with X-Forwarded-Proto: https")
		}
	})

	t.Run("trusted_peer_xff_right_to_left_blocks_spoofed_leftmost", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://svila.example/login", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		// Spoofed leftmost IP followed by real client IP added by edge proxy, then internal proxy
		req.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.99, 10.0.0.12")

		if got := proxy.ClientIP(req); got != "198.51.100.99" {
			t.Fatalf("expected first untrusted right-to-left XFF IP 198.51.100.99, got %q", got)
		}
	})

	t.Run("ipv4_mapped_ipv6_trusted_peer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://svila.example/login", nil)
		req.RemoteAddr = "[::ffff:127.0.0.1]:5000"
		req.Header.Set("CF-Connecting-IP", "203.0.113.88")
		req.Header.Set("X-Forwarded-Proto", "https")

		if got := proxy.ClientIP(req); got != "203.0.113.88" {
			t.Fatalf("expected 203.0.113.88 for mapped loopback peer, got %q", got)
		}
		if !proxy.IsHTTPS(req) {
			t.Fatal("expected IsHTTPS true for mapped loopback peer")
		}
	})

	t.Run("direct_tls_is_https", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://svila.example/", nil)
		req.RemoteAddr = "198.51.100.77:54321"
		req.TLS = &tls.ConnectionState{}
		if !proxy.IsHTTPS(req) {
			t.Fatal("expected IsHTTPS true when r.TLS is non-nil")
		}
	})

	t.Run("x_forwarded_proto_uses_rightmost_hop", func(t *testing.T) {
		reqFalse := httptest.NewRequest(http.MethodGet, "http://svila.example/", nil)
		reqFalse.RemoteAddr = "127.0.0.1:5000"
		reqFalse.Header.Set("X-Forwarded-Proto", "https, http")
		if proxy.IsHTTPS(reqFalse) {
			t.Fatal("expected IsHTTPS false when rightmost X-Forwarded-Proto is http")
		}

		reqTrue := httptest.NewRequest(http.MethodGet, "http://svila.example/", nil)
		reqTrue.RemoteAddr = "127.0.0.1:5000"
		reqTrue.Header.Set("X-Forwarded-Proto", "http, https")
		if !proxy.IsHTTPS(reqTrue) {
			t.Fatal("expected IsHTTPS true when rightmost X-Forwarded-Proto is https")
		}
	})

	t.Run("cf_visitor_https_trusted_and_untrusted", func(t *testing.T) {
		reqTrusted := httptest.NewRequest(http.MethodGet, "http://svila.example/", nil)
		reqTrusted.RemoteAddr = "172.18.0.5:5000"
		reqTrusted.Header.Set("CF-Visitor", `{"scheme":"https"}`)
		if !proxy.IsHTTPS(reqTrusted) {
			t.Fatal("expected IsHTTPS true when trusted peer sends CF-Visitor scheme=https")
		}

		reqHTTP := httptest.NewRequest(http.MethodGet, "http://svila.example/", nil)
		reqHTTP.RemoteAddr = "172.18.0.5:5000"
		reqHTTP.Header.Set("CF-Visitor", `{"scheme":"http"}`)
		if proxy.IsHTTPS(reqHTTP) {
			t.Fatal("expected IsHTTPS false when CF-Visitor scheme=http")
		}

		reqUntrusted := httptest.NewRequest(http.MethodGet, "http://svila.example/", nil)
		reqUntrusted.RemoteAddr = "198.51.100.77:5000"
		reqUntrusted.Header.Set("CF-Visitor", `{"scheme":"https"}`)
		if proxy.IsHTTPS(reqUntrusted) {
			t.Fatal("expected IsHTTPS false for untrusted peer sending CF-Visitor")
		}
	})
}

func TestLoginLimiter(t *testing.T) {
	now := time.Date(2026, 11, 15, 20, 0, 0, 0, time.UTC)
	limiter := NewLoginLimiterWithClock(func() time.Time { return now })

	for i := 0; i < 5; i++ {
		ok, wait := limiter.Allow("203.0.113.10")
		if !ok || wait != 0 {
			t.Fatalf("attempt %d should be allowed, got ok=%v wait=%v", i+1, ok, wait)
		}
	}

	// 6th attempt blocked
	ok, wait := limiter.Allow("203.0.113.10")
	if ok || wait <= 0 {
		t.Fatalf("6th attempt should be blocked with positive wait, got ok=%v wait=%v", ok, wait)
	}

	// Isolated per IP
	if okOther, _ := limiter.Allow("203.0.113.11"); !okOther {
		t.Fatal("other IP should not be rate-limited")
	}

	// After 12s (1 token refills at 5/min), allowed again
	now = now.Add(12 * time.Second)
	ok, wait = limiter.Allow("203.0.113.10")
	if !ok || wait != 0 {
		t.Fatalf("expected attempt allowed after 12s refill, got ok=%v wait=%v", ok, wait)
	}
}

func TestSeedOwnerIfEmpty(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}

	t.Run("fails_without_owner_password_on_empty_db", func(t *testing.T) {
		cfg := &config.Config{OwnerUsername: "owner", OwnerPassword: ""}
		if _, err := SeedOwnerIfEmpty(ctx, store, sealer, cfg); err == nil {
			t.Fatal("expected error when OWNER_PASSWORD is empty on first boot")
		}
	})

	cfg := &config.Config{
		OwnerUsername: "owner",
		OwnerPassword: "initial-password-123",
		SvilaEmail:    "me@padel.example",
		SvilaPassword: "svila-secret-password",
	}

	seeded, err := SeedOwnerIfEmpty(ctx, store, sealer, cfg)
	if err != nil || !seeded {
		t.Fatalf("expected seeded=true, got %v err=%v", seeded, err)
	}

	user, err := store.GetUserByUsername(ctx, "owner")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	ok, err := crypto.VerifyPassword("initial-password-123", user.PasswordHash)
	if err != nil || !ok {
		t.Fatalf("expected owner password to verify, ok=%v err=%v", ok, err)
	}

	st, err := store.GetUserSettings(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserSettings: %v", err)
	}
	if st.SvilaEmail != "me@padel.example" {
		t.Fatalf("expected SvilaEmail seeded, got %q", st.SvilaEmail)
	}
	gotSvilaPass, err := sealer.DecryptString(st.SvilaPasswordEnc)
	if err != nil || gotSvilaPass != "svila-secret-password" {
		t.Fatalf("expected decrypted svila password, got %q err=%v", gotSvilaPass, err)
	}

	// Simulate user updating password & Svila email in DB; second seed call MUST NOT overwrite.
	newHash, _ := crypto.HashPassword("changed-in-db")
	if _, err := store.ResetUserPassword(ctx, "owner", newHash); err != nil {
		t.Fatalf("ResetUserPassword: %v", err)
	}
	st.SvilaEmail = "updated@padel.example"
	if err := store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatalf("UpdateUserSettings: %v", err)
	}

	cfg2 := &config.Config{
		OwnerUsername: "different-owner",
		OwnerPassword: "overwrite-attempt",
		SvilaEmail:    "overwrite@padel.example",
		SvilaPassword: "overwrite-svila-pass",
	}
	seeded2, err := SeedOwnerIfEmpty(ctx, store, sealer, cfg2)
	if err != nil || seeded2 {
		t.Fatalf("expected seeded=false on non-empty DB, got %v err=%v", seeded2, err)
	}

	userAfter, err := store.GetUserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if ok, _ := crypto.VerifyPassword("changed-in-db", userAfter.PasswordHash); !ok {
		t.Fatal("existing DB password should not be overwritten by second seed")
	}
	stAfter, _ := store.GetUserSettings(ctx, user.ID)
	if stAfter.SvilaEmail != "updated@padel.example" {
		t.Fatalf("existing SvilaEmail should not be overwritten, got %q", stAfter.SvilaEmail)
	}
}

func TestSanitizeNextURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "/"},
		{"/", "/"},
		{"/settings", "/settings"},
		{"/settings?saved=1", "/settings?saved=1"},
		{"/?url=https://app.svila.ai/v/1", "/?url=https://app.svila.ai/v/1"},
		{"https://evil.com", "/"},
		{"http://evil.com/phish", "/"},
		{"//evil.com", "/"},
		{"///evil.com", "/"},
		{`/\evil.com`, "/"},
		{"/foo\nLocation: evil", "/"},
		{"javascript:alert(1)", "/"},
	}

	for _, tc := range cases {
		if got := SanitizeNextURL(tc.in); got != tc.want {
			t.Errorf("SanitizeNextURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSessionLifecycleAndRequireAuth(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	user, err := store.CreateUser(ctx, "owner", "hash", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	prefixes, _ := config.ParseTrustedProxies("127.0.0.1/8")
	mgr := NewManager(store, NewProxyConfig(prefixes))

	protected := mgr.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := UserFromContext(r.Context())
		if u == nil {
			t.Fatal("expected user in context")
		}
		_, _ = w.Write([]byte("ok:" + u.Username))
	}))

	t.Run("browser_redirect", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?next=%2Fsettings" {
			t.Fatalf("unexpected browser redirect: %d %q", rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("htmx_redirect", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("HX-Redirect") != "/login" {
			t.Fatalf("unexpected HTMX response: %d %q", rec.Code, rec.Header().Get("HX-Redirect"))
		}
	})

	t.Run("api_unauthorized_json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/jobs", nil)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"error":"unauthorized"`) {
			t.Fatalf("unexpected API response: %d %q", rec.Code, rec.Body.String())
		}
	})

	t.Run("create_authenticate_and_destroy", func(t *testing.T) {
		loginReq := httptest.NewRequest(http.MethodPost, "/login", nil)
		loginReq.RemoteAddr = "127.0.0.1:9000"
		loginReq.Header.Set("X-Forwarded-Proto", "https")
		loginReq.Header.Set("User-Agent", "TestAgent/1.0")
		loginRec := httptest.NewRecorder()

		if err := mgr.CreateSession(ctx, loginRec, loginReq, user.ID); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		cookies := loginRec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected 1 cookie, got %d", len(cookies))
		}
		c := cookies[0]
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.MaxAge <= 0 {
			t.Fatalf("unexpected cookie attributes: %+v", c)
		}

		// Valid session accesses protected route
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok:owner" {
			t.Fatalf("expected 200 ok:owner, got %d %q", rec.Code, rec.Body.String())
		}

		// Destroy session revokes access
		logoutReq := httptest.NewRequest(http.MethodPost, "/logout", nil)
		logoutReq.AddCookie(c)
		logoutRec := httptest.NewRecorder()
		if err := mgr.DestroySession(ctx, logoutRec, logoutReq); err != nil {
			t.Fatalf("DestroySession: %v", err)
		}

		reqAfter := httptest.NewRequest(http.MethodGet, "/settings", nil)
		reqAfter.AddCookie(c)
		recAfter := httptest.NewRecorder()
		protected.ServeHTTP(recAfter, reqAfter)
		if recAfter.Code != http.StatusSeeOther {
			t.Fatalf("expected redirect after logout, got %d", recAfter.Code)
		}
	})

	t.Run("require_same_origin_blocks_cross_site", func(t *testing.T) {
		h := RequireSameOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		req := httptest.NewRequest(http.MethodPost, "/settings", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-site POST, got %d", rec.Code)
		}
	})
}
