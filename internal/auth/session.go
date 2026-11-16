package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
)

const (
	SessionCookieName = "svila_session"
	SessionTTL        = 365 * 24 * time.Hour
)

type contextKey int

const userContextKey contextKey = 1

func WithUser(ctx context.Context, user *db.User) context.Context {
	return context.WithValue(ctx, userContextKey, user)
}

func UserFromContext(ctx context.Context) *db.User {
	u, _ := ctx.Value(userContextKey).(*db.User)
	return u
}

type Manager struct {
	store *db.Store
	proxy *ProxyConfig
	ttl   time.Duration
}

func NewManager(store *db.Store, proxy *ProxyConfig) *Manager {
	if proxy == nil {
		proxy = NewProxyConfig(nil)
	}
	return &Manager{
		store: store,
		proxy: proxy,
		ttl:   SessionTTL,
	}
}

func (m *Manager) CreateSession(ctx context.Context, w http.ResponseWriter, r *http.Request, userID string) error {
	rawToken, err := crypto.GenerateToken(32)
	if err != nil {
		return err
	}
	tokenHash := crypto.HashToken(rawToken)
	expiresAt := time.Now().UTC().Add(m.ttl)
	ua := r.UserAgent()
	if len(ua) > 512 {
		ua = ua[:512]
	}

	if _, err := m.store.CreateSession(ctx, tokenHash, userID, ua, expiresAt); err != nil {
		return err
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   int(m.ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   m.proxy.IsHTTPS(r),
	})
	return nil
}

func (m *Manager) DestroySession(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		if delErr := m.store.DeleteSession(ctx, crypto.HashToken(cookie.Value)); delErr != nil {
			return delErr
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   m.proxy.IsHTTPS(r),
	})
	return nil
}

func (m *Manager) AuthenticateRequest(r *http.Request) (*db.User, error) {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return nil, db.ErrNotFound
	}
	_, user, err := m.store.GetSessionWithUser(r.Context(), crypto.HashToken(cookie.Value), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (m *Manager) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, err := m.AuthenticateRequest(r)
		if err == nil && user != nil {
			next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
			return
		}

		if !errors.Is(err, db.ErrNotFound) && err != nil {
			http.Error(w, "internal authentication error", http.StatusInternalServerError)
			return
		}

		if strings.EqualFold(r.Header.Get("HX-Request"), "true") {
			w.Header().Set("HX-Redirect", "/login")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}

		target := "/login"
		if r.Method == http.MethodGet {
			nextPath := SanitizeNextURL(r.URL.RequestURI())
			if nextPath != "/" {
				target = "/login?next=" + url.QueryEscape(nextPath)
			}
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	})
}

// RequireSameOrigin rejects mutating browser requests flagged by Fetch Metadata as cross-site.
func RequireSameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
				http.Error(w, "cross-site request forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// SanitizeNextURL ensures post-login redirects stay strictly on the local origin.
func SanitizeNextURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") {
		return "/"
	}
	if strings.HasPrefix(s, "//") || strings.HasPrefix(s, `/\`) || strings.ContainsAny(s, "\r\n\x00\\") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "/"
	}
	return u.RequestURI()
}
