package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/web/views"
	"github.com/dusaan-m/svila-export/internal/youtube"
)

const (
	ytOAuthStateCookieName = "svila_yt_state"
	ytOAuthStateTTL        = 10 * time.Minute
)

func (s *Server) handleYouTubeConnect(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if s.youtube == nil || !s.youtube.Configured() {
		if prefersJSON(r) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": youtube.ErrNotConfigured.Error()})
			return
		}
		http.Redirect(w, r, "/settings?yt_error=not_configured#youtube-notifications", http.StatusSeeOther)
		return
	}

	rawState, err := crypto.GenerateToken(32)
	if err != nil {
		s.logger.Error("generate youtube oauth state failed", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	authURL, err := s.youtube.AuthCodeURL(rawState)
	if err != nil {
		s.logger.Error("build youtube oauth url failed", "err", err)
		http.Error(w, "failed to initiate YouTube authorization", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     ytOAuthStateCookieName,
		Value:    crypto.HashToken(user.ID + ":" + rawState),
		Path:     "/api/youtube/callback",
		Expires:  s.now().Add(ytOAuthStateTTL),
		MaxAge:   int(ytOAuthStateTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.proxy.IsHTTPS(r),
	})
	http.Redirect(w, r, authURL, http.StatusSeeOther)
}

func (s *Server) handleYouTubeCallback(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())

	// Always clear the single-use CSRF state cookie immediately.
	http.SetCookie(w, &http.Cookie{
		Name:     ytOAuthStateCookieName,
		Value:    "",
		Path:     "/api/youtube/callback",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.proxy.IsHTTPS(r),
	})

	cookie, err := r.Cookie(ytOAuthStateCookieName)
	queryState := strings.TrimSpace(r.URL.Query().Get("state"))
	if err != nil || strings.TrimSpace(cookie.Value) == "" || queryState == "" {
		http.Error(w, "missing or expired YouTube OAuth state", http.StatusBadRequest)
		return
	}

	expected := crypto.HashToken(user.ID + ":" + queryState)
	if len(cookie.Value) != len(expected) || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(expected)) != 1 {
		http.Error(w, "invalid YouTube OAuth state", http.StatusBadRequest)
		return
	}

	if errParam := strings.TrimSpace(r.URL.Query().Get("error")); errParam != "" {
		http.Redirect(w, r, "/settings?yt_error=cancelled#youtube-notifications", http.StatusSeeOther)
		return
	}

	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		http.Error(w, "missing OAuth authorization code", http.StatusBadRequest)
		return
	}

	if s.youtube == nil || !s.youtube.Configured() {
		http.Redirect(w, r, "/settings?yt_error=not_configured#youtube-notifications", http.StatusSeeOther)
		return
	}

	if err := s.youtube.ConnectUser(r.Context(), user.ID, code); err != nil {
		s.logger.Warn("youtube oauth token exchange failed", "user_id", user.ID, "err", err)
		http.Redirect(w, r, "/settings?yt_error=exchange#youtube-notifications", http.StatusSeeOther)
		return
	}

	http.Redirect(w, r, "/settings?yt=connected#youtube-notifications", http.StatusSeeOther)
}

func (s *Server) handleYouTubeDisconnect(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	var err error
	if s.youtube != nil {
		err = s.youtube.DisconnectUser(r.Context(), user.ID)
	} else {
		err = s.store.DisconnectYouTube(r.Context(), user.ID)
	}
	if err != nil {
		s.logger.Error("disconnect youtube failed", "user_id", user.ID, "err", err)
		if prefersJSON(r) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to disconnect YouTube"})
			return
		}
		http.Error(w, "failed to disconnect YouTube", http.StatusInternalServerError)
		return
	}

	if prefersJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{"connected": false})
		return
	}
	http.Redirect(w, r, "/settings?yt=disconnected#youtube-notifications", http.StatusSeeOther)
}

func (s *Server) handleYouTubePlaylists(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for playlists failed", "err", err)
		if isHTMX(r) {
			http.Error(w, "failed to load settings", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load settings"})
		return
	}

	selectedID := r.URL.Query().Get("selected")
	if !r.URL.Query().Has("selected") {
		selectedID = settings.DefaultPlaylistID
	}

	connected := len(settings.YouTubeTokensEnc) > 0
	var (
		playlists []youtube.Playlist
		plErr     error
	)
	if s.youtube != nil && s.youtube.Configured() && connected {
		refresh := isTruthyFlag(r.URL.Query().Get("refresh"))
		playlists, plErr = s.youtube.ListPlaylists(r.Context(), user.ID, refresh)
		if errors.Is(plErr, jobs.ErrYouTubeAuthExpired) {
			connected = false
		}
	}

	if isHTMX(r) {
		errMsg := ""
		if plErr != nil {
			errMsg = plErr.Error()
		}
		s.renderTempl(w, r, http.StatusOK, views.SettingsPlaylistField(selectedID, toPlaylistOptions(playlists), connected, errMsg))
		return
	}

	if plErr != nil {
		status := http.StatusBadGateway
		if errors.Is(plErr, jobs.ErrYouTubeAuthExpired) {
			status = http.StatusUnauthorized
		} else if errors.Is(plErr, jobs.ErrYouTubeNotConnected) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{
			"connected": connected,
			"playlists": []youtube.Playlist{},
			"error":     plErr.Error(),
		})
		return
	}

	if playlists == nil {
		playlists = []youtube.Playlist{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connected": connected,
		"playlists": playlists,
	})
}

func (s *Server) handleYouTubeStatus(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for youtube status failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load settings"})
		return
	}
	status := youtube.EvaluateAuthStatus(s.youtube != nil && s.youtube.Configured(), *settings, s.now())
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleRetryPlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")

	updated, err := s.jobs.RetryAddToPlaylist(r.Context(), user.ID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) ||
			errors.Is(err, jobs.ErrInvalidTransition) ||
			errors.Is(err, jobs.ErrYouTubeNotConnected) ||
			errors.Is(err, jobs.ErrYouTubeAuthExpired) {
			s.respondActionError(w, r, id, err)
			return
		}
		msg := "Failed to add video to playlist: " + err.Error()
		if isHTMX(r) {
			w.Header().Set("HX-Retarget", "#transfer-feedback")
			w.Header().Set("HX-Reswap", "innerHTML")
			s.renderTempl(w, r, http.StatusBadGateway, views.TransferAlert("red", "Playlist insertion failed", msg))
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
		return
	}

	if isHTMX(r) {
		s.renderDashboardOOB(w, r, user.ID, updated.IsActive(), !updated.IsActive())
		return
	}
	writeJSON(w, http.StatusOK, jobToJSON(*updated))
}

func (s *Server) buildPageMeta(title, activeTab string, user *db.User, settings *db.UserSettings) views.PageMeta {
	configured := s.youtube != nil && s.youtube.Configured()
	st := youtube.EvaluateAuthStatus(configured, *settings, s.now())
	return views.PageMeta{
		Title:              title,
		ActiveTab:          activeTab,
		Username:           user.Username,
		YouTubeConnected:   st.Connected,
		YouTubeAuthExpired: st.AuthExpired,
		YouTubeWarning:     st.WarningMessage,
		YouTubeWarningTone: st.WarningTone,
	}
}

func (s *Server) buildYouTubeStatusView(settings *db.UserSettings) views.YouTubeStatusView {
	configured := s.youtube != nil && s.youtube.Configured()
	st := youtube.EvaluateAuthStatus(configured, *settings, s.now())
	redirectURL := strings.TrimRight(s.cfg.BaseURL, "/") + "/api/youtube/callback"
	if s.youtube != nil {
		redirectURL = s.youtube.RedirectURL()
	}
	return views.YouTubeStatusView{
		Configured:     st.Configured,
		Connected:      st.Connected,
		AuthExpired:    st.AuthExpired,
		ExpiringSoon:   st.ExpiringSoon,
		WarningMessage: st.WarningMessage,
		WarningTone:    st.WarningTone,
		ConnectedAt:    st.ConnectedAt,
		AgeDays:        st.AgeDays,
		DaysRemaining:  st.DaysRemaining,
		Scopes:         settings.YouTubeScopes,
		RedirectURL:    redirectURL,
	}
}

func (s *Server) loadPlaylistOptions(ctx context.Context, userID string, settings *db.UserSettings, allowNetwork bool) ([]views.PlaylistOption, string) {
	if s.youtube == nil || !s.youtube.Configured() {
		return nil, ""
	}
	if settings != nil && len(settings.YouTubeTokensEnc) == 0 {
		return nil, ""
	}
	if !allowNetwork {
		cached, ok := s.youtube.CachedPlaylists(userID)
		if !ok {
			return nil, ""
		}
		return toPlaylistOptions(cached), ""
	}

	plCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	items, err := s.youtube.ListPlaylists(plCtx, userID, false)
	if err != nil {
		return nil, err.Error()
	}
	return toPlaylistOptions(items), ""
}

func toPlaylistOptions(list []youtube.Playlist) []views.PlaylistOption {
	if len(list) == 0 {
		return nil
	}
	out := make([]views.PlaylistOption, 0, len(list))
	for _, p := range list {
		out = append(out, views.PlaylistOption{
			ID:            p.ID,
			Title:         p.Title,
			PrivacyStatus: p.PrivacyStatus,
		})
	}
	return out
}

func youtubeFlashBanner(r *http.Request) (tone, msg string) {
	switch r.URL.Query().Get("yt") {
	case "connected":
		return "emerald", "YouTube connected. You can now pick a default playlist and upload transfers."
	case "disconnected":
		return "amber", "YouTube disconnected. Your transfer history and default playlist preference were preserved."
	}
	switch r.URL.Query().Get("yt_error") {
	case "cancelled":
		return "amber", "YouTube authorization was cancelled before completion."
	case "not_configured":
		return "red", "YouTube OAuth is not configured on the server (set YOUTUBE_CLIENT_ID and YOUTUBE_CLIENT_SECRET)."
	case "exchange":
		return "red", "Could not complete YouTube authorization (token exchange failed). Verify client credentials and redirect URI."
	}
	return "", ""
}
