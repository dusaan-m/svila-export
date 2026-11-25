package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
)

const (
	SecretVAPIDPublic = "vapid_public"
	SecretVAPIDPrivateEnc = "vapid_private_enc"

	// YouTubeTestingModeWarnAge is the day-6 warning threshold for Google Testing-mode OAuth tokens.
	YouTubeTestingModeWarnAge = 6 * 24 * time.Hour
	// YouTubeTestingModeExpiryAge is Google's 7-day Testing-mode refresh token expiry limit.
	YouTubeTestingModeExpiryAge = 7 * 24 * time.Hour

	defaultPushTimeout = 10 * time.Second
	asyncNotifyTimeout = 15 * time.Second
)

var (
	ErrNotInitialized = errors.New("web push VAPID keys are not initialized")
	ErrNoSubscriptions = errors.New("no push subscriptions registered for this browser or device")
)

type Payload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	Tag   string `json:"tag,omitempty"`
}

type SendResult struct {
	Sent    int `json:"sent"`
	Failed  int `json:"failed"`
	Removed int `json:"removed"`
}

type ServiceOptions struct {
	Store      *db.Store
	Sealer     *crypto.Sealer
	BaseURL    string
	Subscriber string
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

type Service struct {
	store      *db.Store
	sealer     *crypto.Sealer
	subscriber string
	httpClient *http.Client
	logger     *slog.Logger
	now        func() time.Time

	mu           sync.RWMutex
	vapidPublic  string
	vapidPrivate string

	wg sync.WaitGroup
}

var _ jobs.JobNotifier = (*Service)(nil)

func NewService(opts ServiceOptions) *Service {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultPushTimeout}
	}

	return &Service{
		store:      opts.Store,
		sealer:     opts.Sealer,
		subscriber: formatSubscriber(opts.Subscriber, opts.BaseURL),
		httpClient: httpClient,
		logger:     logger,
		now:        nowFn,
	}
}

func (s *Service) EnsureVAPIDKeys(ctx context.Context) error {
	if s.store == nil || s.sealer == nil {
		return errors.New("notify service requires store and sealer")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	pubRaw, pubErr := s.store.GetAppSecret(ctx, SecretVAPIDPublic)
	privEnc, privErr := s.store.GetAppSecret(ctx, SecretVAPIDPrivateEnc)

	if pubErr != nil && !errors.Is(pubErr, db.ErrNotFound) {
		return fmt.Errorf("load vapid public key: %w", pubErr)
	}
	if privErr != nil && !errors.Is(privErr, db.ErrNotFound) {
		return fmt.Errorf("load encrypted vapid private key: %w", privErr)
	}

	if pubErr == nil && privErr == nil {
		pubKey := strings.TrimSpace(string(pubRaw))
		privKey, decErr := s.sealer.DecryptString(privEnc)
		if decErr != nil {
			return fmt.Errorf("decrypt vapid private key: %w", decErr)
		}
		privKey = strings.TrimSpace(privKey)
		if pubKey == "" || privKey == "" {
			return errors.New("stored VAPID keys are empty")
		}
		s.vapidPublic = pubKey
		s.vapidPrivate = privKey
		return nil
	}

	// Generate a fresh ECDSA VAPID keypair on first boot (or if secrets are missing).
	privKey, pubKey, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return fmt.Errorf("generate VAPID keys: %w", err)
	}
	encPriv, err := s.sealer.EncryptString(privKey)
	if err != nil {
		return fmt.Errorf("encrypt VAPID private key: %w", err)
	}
	if err := s.store.SetAppSecret(ctx, SecretVAPIDPublic, []byte(pubKey)); err != nil {
		return fmt.Errorf("save VAPID public key: %w", err)
	}
	if err := s.store.SetAppSecret(ctx, SecretVAPIDPrivateEnc, encPriv); err != nil {
		return fmt.Errorf("save encrypted VAPID private key: %w", err)
	}

	s.vapidPublic = pubKey
	s.vapidPrivate = privKey
	s.logger.Info("generated new VAPID Web Push keypair")
	return nil
}

func (s *Service) PublicKey() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.vapidPublic
}

func (s *Service) Ready() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.vapidPublic != "" && s.vapidPrivate != ""
}

func (s *Service) SendToUser(ctx context.Context, userID string, payload Payload) (SendResult, error) {
	if s == nil || s.store == nil {
		return SendResult{}, ErrNotInitialized
	}

	s.mu.RLock()
	pubKey := s.vapidPublic
	privKey := s.vapidPrivate
	s.mu.RUnlock()
	if pubKey == "" || privKey == "" {
		return SendResult{}, ErrNotInitialized
	}

	subs, err := s.store.ListPushSubscriptionsByUser(ctx, userID)
	if err != nil {
		return SendResult{}, err
	}
	if len(subs) == 0 {
		return SendResult{}, nil
	}

	if payload.URL == "" {
		payload.URL = "/"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return SendResult{}, fmt.Errorf("marshal push payload: %w", err)
	}

	var res SendResult
	var lastErr error
	for _, sub := range subs {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}

		reqCtx, cancel := context.WithTimeout(ctx, defaultPushTimeout)
		resp, sendErr := webpush.SendNotificationWithContext(reqCtx, body, &webpush.Subscription{
			Endpoint: sub.Endpoint,
			Keys: webpush.Keys{
				P256dh: sub.P256dh,
				Auth:   sub.Auth,
			},
		}, &webpush.Options{
			Subscriber:      s.subscriber,
			VAPIDPublicKey:  pubKey,
			VAPIDPrivateKey: privKey,
			TTL:             3600,
			Urgency:         webpush.UrgencyNormal,
			HTTPClient:      s.httpClient,
		})
		cancel()

		var respSnippet string
		var statusCode int
		if resp != nil {
			statusCode = resp.StatusCode
			if resp.Body != nil {
				if statusCode < 200 || statusCode >= 300 {
					snippetBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
					respSnippet = strings.TrimSpace(string(snippetBytes))
				} else {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				}
				_ = resp.Body.Close()
			}
		}

		if sendErr != nil {
			res.Failed++
			lastErr = sendErr
			s.logger.Warn("web push send failed", "user_id", userID, "sub_id", sub.ID, "err", sendErr)
			continue
		}

		switch {
		case statusCode >= 200 && statusCode < 300:
			res.Sent++
		case statusCode == http.StatusNotFound || statusCode == http.StatusGone:
			if delErr := s.store.DeletePushSubscriptionByID(ctx, sub.ID); delErr != nil {
				s.logger.Warn("delete stale push subscription failed", "sub_id", sub.ID, "err", delErr)
			} else {
				s.logger.Info("removed stale push subscription", "user_id", userID, "sub_id", sub.ID, "status", statusCode)
			}
			res.Removed++
		default:
			res.Failed++
			if respSnippet != "" {
				lastErr = fmt.Errorf("push endpoint returned HTTP %d: %s", statusCode, respSnippet)
			} else {
				lastErr = fmt.Errorf("push endpoint returned HTTP %d", statusCode)
			}
			s.logger.Warn("web push rejected by endpoint", "user_id", userID, "sub_id", sub.ID, "status", statusCode, "body", respSnippet)
		}
	}

	if res.Sent == 0 && res.Failed > 0 {
		return res, lastErr
	}
	return res, nil
}

func (s *Service) SendTest(ctx context.Context, userID string) (SendResult, error) {
	if !s.Ready() {
		return SendResult{}, ErrNotInitialized
	}
	count, err := s.store.CountPushSubscriptionsByUser(ctx, userID)
	if err != nil {
		return SendResult{}, err
	}
	if count == 0 {
		return SendResult{}, ErrNoSubscriptions
	}

	return s.SendToUser(ctx, userID, Payload{
		Title: "Svila Export notifications active",
		Body:  "Test push notification delivered successfully.",
		URL:   "/settings#youtube-notifications",
		Tag:   "svila-test-push",
	})
}

func (s *Service) NotifyDownloadReady(ctx context.Context, job db.Job) {
	if !s.Ready() {
		return
	}
	body := "Local MP4 is ready to preview or download."
	if job.OutputBytes != nil && *job.OutputBytes > 0 {
		body = fmt.Sprintf("Local MP4 (%s) is ready to preview or download.", formatBytes(uint64(*job.OutputBytes)))
	}
	_, err := s.SendToUser(ctx, job.UserID, Payload{
		Title: fmt.Sprintf("%s downloaded", jobDisplayTitle(job)),
		Body:  body,
		URL:   "/#job-" + job.ID,
		Tag:   "job-" + job.ID + "-downloaded",
	})
	if err != nil {
		s.logger.Warn("notify download ready failed", "job_id", job.ID, "err", err)
	}
}

func (s *Service) NotifyJobFailed(ctx context.Context, job db.Job) {
	if !s.Ready() {
		return
	}
	title := fmt.Sprintf("%s failed", jobDisplayTitle(job))
	body := truncateRunes(strings.TrimSpace(job.Message), 180)
	if body == "" {
		body = "Transfer failed. Open Svila Export for details."
	}

	if missing := jobs.ParseMissingSegments(job.MissingSegments); len(missing) > 0 {
		title = fmt.Sprintf("%s needs attention", jobDisplayTitle(job))
		body = fmt.Sprintf("%d segment(s) could not be downloaded — open to Retry or Skip missing parts.", len(missing))
	}

	_, err := s.SendToUser(ctx, job.UserID, Payload{
		Title: title,
		Body:  body,
		URL:   "/#job-" + job.ID,
		Tag:   "job-" + job.ID + "-failed",
	})
	if err != nil {
		s.logger.Warn("notify job failed error", "job_id", job.ID, "err", err)
	}
}

func (s *Service) NotifyYouTubeProgress(ctx context.Context, job db.Job, prev *jobs.YouTubeProcessing, cur jobs.YouTubeProcessing) {
	if !s.Ready() || job.Status == db.JobStatusFailed {
		return
	}

	mode := "playable"
	if st, err := s.store.GetUserSettings(ctx, job.UserID); err == nil {
		switch strings.TrimSpace(st.PushYouTubeMode) {
		case "playable", "hd_ready", "both":
			mode = strings.TrimSpace(st.PushYouTubeMode)
		}
	}

	becamePlayable := cur.Playable && (prev == nil || !prev.Playable)
	becameHD := cur.HDReady && (prev == nil || !prev.HDReady)
	nonHDComplete := job.Status == db.JobStatusCompleted && cur.Playable && !cur.HDReady && !cur.TimedOut && jobs.IsNonHDSource(cur.SourceQuality)
	becameTimedOutPlayable := cur.TimedOut && cur.Playable && (prev == nil || !prev.TimedOut)

	titleBase := jobDisplayTitle(job)
	targetURL := "/#job-" + job.ID

	var payload *Payload
	switch mode {
	case "playable":
		if becamePlayable {
			body := "Playable on YouTube in SD."
			if cur.HDReady {
				body = hdReadyBody(cur.SourceQuality, "Playable on YouTube in HD")
			}
			payload = &Payload{
				Title: titleBase + " is ready on YouTube",
				Body:  body,
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-playable",
			}
		}
	case "hd_ready":
		if becameHD {
			payload = &Payload{
				Title: titleBase + " is ready in HD",
				Body:  hdReadyBody(cur.SourceQuality, "Video is processed and ready in HD on YouTube"),
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-hd",
			}
		} else if nonHDComplete && becamePlayable {
			body := "Available on YouTube."
			if strings.TrimSpace(cur.SourceQuality) != "" {
				body = fmt.Sprintf("Available on YouTube (%s).", strings.TrimSpace(cur.SourceQuality))
			}
			payload = &Payload{
				Title: titleBase + " is ready on YouTube",
				Body:  body,
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-playable",
			}
		} else if becameTimedOutPlayable {
			payload = &Payload{
				Title: titleBase + " playable in SD",
				Body:  "Playable on YouTube in SD (HD status check timed out).",
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-sd-timeout",
			}
		}
	case "both":
		if becamePlayable && becameHD {
			payload = &Payload{
				Title: titleBase + " is ready in HD",
				Body:  hdReadyBody(cur.SourceQuality, "Playable on YouTube in HD"),
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-hd",
			}
		} else if becamePlayable {
			payload = &Payload{
				Title: titleBase + " playable in SD",
				Body:  "Playable on YouTube in SD while HD finishes processing.",
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-playable",
			}
		} else if becameHD {
			payload = &Payload{
				Title: titleBase + " is ready in HD",
				Body:  hdReadyBody(cur.SourceQuality, "HD processing finished on YouTube"),
				URL:   targetURL,
				Tag:   "job-" + job.ID + "-yt-hd",
			}
		}
	}

	if payload == nil {
		return
	}
	if _, err := s.SendToUser(ctx, job.UserID, *payload); err != nil {
		s.logger.Warn("notify youtube progress failed", "job_id", job.ID, "mode", mode, "err", err)
	}
}

func (s *Service) NotifyYouTubeAuthExpired(ctx context.Context, userID string) {
	if !s.Ready() {
		return
	}
	_, err := s.SendToUser(ctx, userID, Payload{
		Title: "YouTube authorization expired",
		Body:  "Google revoked or expired your YouTube connection. Reconnect YouTube in Settings to resume uploads.",
		URL:   "/settings#youtube-notifications",
		Tag:   "youtube-auth-expired",
	})
	if err != nil {
		s.logger.Warn("notify youtube auth expired failed", "user_id", userID, "err", err)
	}
}

func (s *Service) NotifyYouTubeAuthExpiredAsync(userID string) {
	if s == nil || !s.Ready() {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), asyncNotifyTimeout)
		defer cancel()
		s.NotifyYouTubeAuthExpired(ctx, userID)
	}()
}

func (s *Service) Wait(ctx context.Context) error {
	if s == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) CheckYouTubeExpiryWarnings(ctx context.Context) (int, error) {
	if !s.Ready() {
		return 0, nil
	}

	allSettings, err := s.store.ListAllUserSettings(ctx)
	if err != nil {
		return 0, err
	}

	now := s.now()
	warned := 0
	for _, st := range allSettings {
		if ctx.Err() != nil {
			return warned, ctx.Err()
		}
		if !st.YouTubeTestingModeWarn || len(st.YouTubeTokensEnc) == 0 || st.YouTubeConnectedAt == nil || strings.TrimSpace(st.YouTubeAuthError) != "" {
			continue
		}

		age := now.Sub(*st.YouTubeConnectedAt)
		if age < YouTubeTestingModeWarnAge {
			continue
		}

		connKey := db.FormatTime(*st.YouTubeConnectedAt)
		if st.YouTubeExpiryWarnedFor == connKey {
			continue
		}

		payload := Payload{
			Title: "YouTube authorization expiring soon",
			Body:  "Day 6 of 7 in Google Testing mode — reconnect YouTube in Settings to avoid upload interruptions.",
			URL:   "/settings#youtube-notifications",
			Tag:   "youtube-auth-expiring",
		}
		if age >= YouTubeTestingModeExpiryAge {
			payload.Title = "YouTube authorization may be expired"
			payload.Body = "Your Google Testing-mode authorization is 7+ days old. Reconnect YouTube in Settings to keep uploads working."
		}

		res, sendErr := s.SendToUser(ctx, st.UserID, payload)
		if sendErr != nil {
			s.logger.Warn("send youtube expiry warning failed", "user_id", st.UserID, "err", sendErr)
			continue
		}
		if res.Sent > 0 {
			if markErr := s.store.MarkYouTubeExpiryWarned(ctx, st.UserID, connKey); markErr != nil {
				s.logger.Warn("mark youtube expiry warned failed", "user_id", st.UserID, "err", markErr)
			} else {
				warned++
			}
		}
	}

	return warned, nil
}

// formatSubscriber produces a VAPID subscriber string compatible with webpush-go's prefix rule:
// webpush-go prepends "mailto:" unless the value starts with "https:".
func formatSubscriber(rawSubscriber, baseURL string) string {
	trimmed := strings.TrimSpace(rawSubscriber)
	if trimmed != "" {
		if strings.HasPrefix(strings.ToLower(trimmed), "mailto:") {
			return strings.TrimSpace(trimmed[len("mailto:"):])
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "https://") {
			return "https://" + trimmed[len("https://"):]
		}
		return trimmed
	}

	if parsed, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		host := strings.TrimSpace(parsed.Hostname())
		if host != "" && !strings.EqualFold(host, "localhost") && net.ParseIP(host) == nil && strings.Contains(host, ".") {
			return "noreply@" + strings.ToLower(host)
		}
	}
	return "noreply@svila.export"
}

func jobDisplayTitle(job db.Job) string {
	if title := strings.TrimSpace(job.Title); title != "" {
		return title
	}
	if id := strings.TrimSpace(job.SvilaVideoID); id != "" {
		return "Match " + id
	}
	return "Svila match"
}

func hdReadyBody(sourceQuality, prefix string) string {
	q := strings.TrimSpace(sourceQuality)
	if q != "" {
		return fmt.Sprintf("%s (%s).", prefix, q)
	}
	return prefix + "."
}

func truncateRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max-1])) + "…"
}

func formatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
