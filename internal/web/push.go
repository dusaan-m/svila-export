package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/notify"
	"github.com/dusaan-m/svila-export/internal/web/views"
)

type pushSubscribePayload struct {
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
	Keys     *struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

type pushUnsubscribePayload struct {
	Endpoint string `json:"endpoint"`
}

func (s *Server) buildPushSettingsView(ctx context.Context, userID string) views.PushSettingsView {
	view := views.PushSettingsView{
		Ready:          s.notify != nil && s.notify.Ready(),
		VAPIDPublicKey: "",
	}
	if s.notify != nil {
		view.VAPIDPublicKey = s.notify.PublicKey()
	}
	if count, err := s.store.CountPushSubscriptionsByUser(ctx, userID); err == nil {
		view.SubscriptionCount = count
	}
	return view
}

func (s *Server) handlePushVAPIDPublicKey(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil || !s.notify.Ready() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Web Push VAPID keys are not initialized"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"publicKey": s.notify.PublicKey(),
	})
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())

	var payload pushSubscribePayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid push subscription JSON"})
		return
	}

	endpoint := strings.TrimSpace(payload.Endpoint)
	if !isValidPushEndpoint(endpoint) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "push subscription endpoint must be a valid https:// URL"})
		return
	}

	p256dh := strings.TrimSpace(payload.P256dh)
	authKey := strings.TrimSpace(payload.Auth)
	if payload.Keys != nil {
		if p256dh == "" {
			p256dh = strings.TrimSpace(payload.Keys.P256dh)
		}
		if authKey == "" {
			authKey = strings.TrimSpace(payload.Keys.Auth)
		}
	}
	if p256dh == "" || len(p256dh) > 512 || authKey == "" || len(authKey) > 512 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "push subscription keys (p256dh and auth) are required"})
		return
	}

	sub, err := s.store.UpsertPushSubscription(r.Context(), user.ID, endpoint, p256dh, authKey)
	if err != nil {
		s.logger.Error("save push subscription failed", "user_id", user.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save push subscription"})
		return
	}
	count, _ := s.store.CountPushSubscriptionsByUser(r.Context(), user.ID)

	writeJSON(w, http.StatusOK, map[string]any{
		"subscribed": true,
		"id":         sub.ID,
		"count":      count,
	})
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())

	endpoint := strings.TrimSpace(r.URL.Query().Get("endpoint"))
	if endpoint == "" && r.Body != nil {
		var payload pushUnsubscribePayload
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&payload); err == nil {
			endpoint = strings.TrimSpace(payload.Endpoint)
		}
	}
	if endpoint == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "push subscription endpoint is required"})
		return
	}

	removed, err := s.store.DeletePushSubscriptionByEndpoint(r.Context(), user.ID, endpoint)
	if err != nil {
		s.logger.Error("delete push subscription failed", "user_id", user.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to remove push subscription"})
		return
	}
	count, _ := s.store.CountPushSubscriptionsByUser(r.Context(), user.ID)

	writeJSON(w, http.StatusOK, map[string]any{
		"unsubscribed": true,
		"removed":      removed,
		"count":        count,
	})
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if s.notify == nil || !s.notify.Ready() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": notify.ErrNotInitialized.Error()})
		return
	}

	res, err := s.notify.SendTest(r.Context(), user.ID)
	if err != nil {
		switch {
		case errors.Is(err, notify.ErrNoSubscriptions):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, notify.ErrNotInitialized):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":   "Failed to deliver test notification: " + err.Error(),
				"sent":    res.Sent,
				"failed":  res.Failed,
				"removed": res.Removed,
			})
		}
		return
	}

	if res.Sent == 0 && res.Removed > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "The saved browser push subscription expired and was removed. Re-enable notifications to subscribe again.",
			"sent":    0,
			"failed":  res.Failed,
			"removed": res.Removed,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"sent":    res.Sent,
		"failed":  res.Failed,
		"removed": res.Removed,
	})
}

func isValidPushEndpoint(raw string) bool {
	if raw == "" || len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && u.Host != "" && u.User == nil
}
