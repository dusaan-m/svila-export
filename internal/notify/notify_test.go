package notify

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
)

type capturedPush struct {
	Path            string
	Authorization   string
	ContentEncoding string
	ContentType     string
	TTL             string
	Urgency         string
	Body            []byte
}

func generateTestBrowserSubscriptionKeys(t *testing.T) (p256dh, auth string) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey P256: %v", err)
	}
	authBytes := make([]byte, 16)
	if _, err := rand.Read(authBytes); err != nil {
		t.Fatalf("rand auth bytes: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		base64.RawURLEncoding.EncodeToString(authBytes)
}

func openNotifyTestSetup(t *testing.T) (*db.Store, *crypto.Sealer, *db.User) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	key := bytes.Repeat([]byte{0x42}, 32)
	sealer, err := crypto.NewSealer(key)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}

	user, err := store.CreateUser(ctx, "owner", "hash", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return store, sealer, user
}

func TestEnsureVAPIDKeysPersistenceAndEncryption(t *testing.T) {
	ctx := context.Background()
	store, sealer, _ := openNotifyTestSetup(t)

	svc1 := NewService(ServiceOptions{
		Store:      store,
		Sealer:     sealer,
		BaseURL:    "https://svila.example.com",
		Subscriber: "mailto:admin@svila.example.com",
	})
	if svc1.Ready() || svc1.PublicKey() != "" {
		t.Fatalf("expected uninitialized service before EnsureVAPIDKeys")
	}
	if svc1.subscriber != "admin@svila.example.com" {
		t.Fatalf("expected mailto: stripped once to avoid mailto:mailto:, got %q", svc1.subscriber)
	}

	if err := svc1.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatalf("EnsureVAPIDKeys 1: %v", err)
	}
	if !svc1.Ready() || svc1.PublicKey() == "" {
		t.Fatalf("expected initialized service after EnsureVAPIDKeys")
	}

	// Verify private key stored encrypted in app_secrets (not plaintext).
	encPriv, err := store.GetAppSecret(ctx, SecretVAPIDPrivateEnc)
	if err != nil {
		t.Fatalf("GetAppSecret priv: %v", err)
	}
	if strings.Contains(string(encPriv), svc1.vapidPrivate) {
		t.Fatalf("vapid private key must be encrypted at rest in app_secrets")
	}

	// Reload on a new Service instance -> identical keypair.
	svc2 := NewService(ServiceOptions{
		Store:   store,
		Sealer:  sealer,
		BaseURL: "https://svila.example.com",
	})
	if err := svc2.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatalf("EnsureVAPIDKeys 2: %v", err)
	}
	if svc2.PublicKey() != svc1.PublicKey() || svc2.vapidPrivate != svc1.vapidPrivate {
		t.Fatalf("expected stable VAPID keys across restarts")
	}

	// Wrong encryption key must fail instead of overwriting stored VAPID keys.
	wrongSealer, _ := crypto.NewSealer(bytes.Repeat([]byte{0x99}, 32))
	svcWrong := NewService(ServiceOptions{
		Store:  store,
		Sealer: wrongSealer,
	})
	if err := svcWrong.EnsureVAPIDKeys(ctx); err == nil {
		t.Fatalf("expected error decrypting VAPID private key with wrong ENCRYPTION_KEY")
	}
}

func TestSendToUserAndStaleSubscriptionPruning(t *testing.T) {
	ctx := context.Background()
	store, sealer, user := openNotifyTestSetup(t)

	var (
		mu       sync.Mutex
		received []capturedPush
	)
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, capturedPush{
			Path:            r.URL.Path,
			Authorization:   r.Header.Get("Authorization"),
			ContentEncoding: r.Header.Get("Content-Encoding"),
			ContentType:     r.Header.Get("Content-Type"),
			TTL:             r.Header.Get("TTL"),
			Urgency:         r.Header.Get("Urgency"),
			Body:            body,
		})
		mu.Unlock()

		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusCreated)
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/notfound":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer pushSrv.Close()

	svc := NewService(ServiceOptions{
		Store:      store,
		Sealer:     sealer,
		BaseURL:    "https://padel.example.com",
		HTTPClient: pushSrv.Client(),
	})
	if err := svc.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatalf("EnsureVAPIDKeys: %v", err)
	}

	p256, auth := generateTestBrowserSubscriptionKeys(t)
	if _, err := store.UpsertPushSubscription(ctx, user.ID, pushSrv.URL+"/ok", p256, auth); err != nil {
		t.Fatalf("upsert /ok: %v", err)
	}
	if _, err := store.UpsertPushSubscription(ctx, user.ID, pushSrv.URL+"/gone", p256, auth); err != nil {
		t.Fatalf("upsert /gone: %v", err)
	}

	res, err := svc.SendTest(ctx, user.ID)
	if err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if res.Sent != 1 || res.Removed != 1 || res.Failed != 0 {
		t.Fatalf("unexpected SendTest result: %+v", res)
	}

	// Verify 410 Gone subscription was pruned from SQLite while /ok remains.
	subs, err := store.ListPushSubscriptionsByUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("ListPushSubscriptionsByUser: %v", err)
	}
	if len(subs) != 1 || subs[0].Endpoint != pushSrv.URL+"/ok" {
		t.Fatalf("expected only /ok subscription remaining, got %+v", subs)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 push HTTP requests, got %d", len(received))
	}
	for _, req := range received {
		if !strings.HasPrefix(req.Authorization, "vapid t=") || !strings.Contains(req.Authorization, ", k="+svc.PublicKey()) {
			t.Fatalf("unexpected VAPID Authorization header: %q", req.Authorization)
		}
		if req.ContentEncoding != "aes128gcm" || req.ContentType != "application/octet-stream" {
			t.Fatalf("unexpected encryption headers: encoding=%q type=%q", req.ContentEncoding, req.ContentType)
		}
		if len(req.Body) == 0 || bytes.Contains(req.Body, []byte("Test push notification")) {
			t.Fatalf("expected non-empty encrypted push body, len=%d", len(req.Body))
		}
		// Decode JWT payload to check sub claim doesn't have mailto:mailto:
		parts := strings.Split(strings.TrimPrefix(req.Authorization, "vapid t="), ".")
		if len(parts) < 2 {
			t.Fatalf("invalid JWT in Authorization: %q", req.Authorization)
		}
		claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatalf("decode JWT claims: %v", err)
		}
		var claims map[string]any
		if err := json.Unmarshal(claimsRaw, &claims); err != nil {
			t.Fatalf("unmarshal JWT claims: %v", err)
		}
		if sub, _ := claims["sub"].(string); sub != "mailto:noreply@padel.example.com" {
			t.Fatalf("unexpected VAPID sub claim: %q", sub)
		}
	}
}

func TestSendTestWithoutSubscriptions(t *testing.T) {
	ctx := context.Background()
	store, sealer, user := openNotifyTestSetup(t)

	svc := NewService(ServiceOptions{Store: store, Sealer: sealer})
	if err := svc.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatalf("EnsureVAPIDKeys: %v", err)
	}
	if _, err := svc.SendTest(ctx, user.ID); err != ErrNoSubscriptions {
		t.Fatalf("expected ErrNoSubscriptions, got %v", err)
	}
}

func TestNotifyYouTubeProgressModesAndDeduplication(t *testing.T) {
	ctx := context.Background()
	store, sealer, user := openNotifyTestSetup(t)

	var (
		mu       sync.Mutex
		pushCnt  int
	)
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pushCnt++
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	svc := NewService(ServiceOptions{
		Store:      store,
		Sealer:     sealer,
		HTTPClient: pushSrv.Client(),
	})
	if err := svc.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatalf("EnsureVAPIDKeys: %v", err)
	}
	p256, auth := generateTestBrowserSubscriptionKeys(t)
	if _, err := store.UpsertPushSubscription(ctx, user.ID, pushSrv.URL+"/sub", p256, auth); err != nil {
		t.Fatalf("UpsertPushSubscription: %v", err)
	}

	resetCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		c := pushCnt
		pushCnt = 0
		return c
	}

	setMode := func(mode string) {
		st, err := store.GetUserSettings(ctx, user.ID)
		if err != nil {
			t.Fatalf("GetUserSettings: %v", err)
		}
		st.PushYouTubeMode = mode
		if err := store.UpdateUserSettings(ctx, st); err != nil {
			t.Fatalf("UpdateUserSettings: %v", err)
		}
	}

	baseJob := db.Job{
		ID:     "job-123",
		UserID: user.ID,
		Title:  "Padel Match",
		Status: db.JobStatusYouTubeProcessing,
	}

	// 1. mode='playable': pushes once on SD playable, NOT again when HD finishes.
	setMode("playable")
	svc.NotifyYouTubeProgress(ctx, baseJob, nil, jobs.YouTubeProcessing{Playable: false, HDReady: false})
	if n := resetCount(); n != 0 {
		t.Fatalf("expected 0 pushes while not playable, got %d", n)
	}
	svc.NotifyYouTubeProgress(ctx, baseJob, &jobs.YouTubeProcessing{Playable: false}, jobs.YouTubeProcessing{Playable: true})
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 push on playable transition, got %d", n)
	}
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-123", UserID: user.ID, Title: "Padel Match", Status: db.JobStatusCompleted},
		&jobs.YouTubeProcessing{Playable: true, HDReady: false},
		jobs.YouTubeProcessing{Playable: true, HDReady: true},
	)
	if n := resetCount(); n != 0 {
		t.Fatalf("expected 0 extra pushes when HD finishes in playable mode, got %d", n)
	}

	// 2. mode='hd_ready': skips SD-only, pushes once on HD; also handles non-HD 480p and 6h timeout.
	setMode("hd_ready")
	svc.NotifyYouTubeProgress(ctx, baseJob, &jobs.YouTubeProcessing{}, jobs.YouTubeProcessing{Playable: true})
	if n := resetCount(); n != 0 {
		t.Fatalf("expected 0 pushes for SD-only in hd_ready mode, got %d", n)
	}
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-123", UserID: user.ID, Title: "Padel Match", Status: db.JobStatusCompleted},
		&jobs.YouTubeProcessing{Playable: true},
		jobs.YouTubeProcessing{Playable: true, HDReady: true},
	)
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 push on HD ready in hd_ready mode, got %d", n)
	}
	// Non-HD 480p source completion should still notify once.
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-480", UserID: user.ID, Title: "Old Match", Status: db.JobStatusCompleted},
		&jobs.YouTubeProcessing{Playable: false},
		jobs.YouTubeProcessing{Playable: true, HDReady: false, SourceQuality: "480p"},
	)
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 push for completed 480p non-HD video, got %d", n)
	}
	// Timeout while playable in SD notifies once.
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-timeout", UserID: user.ID, Title: "Timeout Match", Status: db.JobStatusCompleted},
		&jobs.YouTubeProcessing{Playable: true, TimedOut: false},
		jobs.YouTubeProcessing{Playable: true, TimedOut: true},
	)
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 push on playable timeout in hd_ready mode, got %d", n)
	}

	// 3. mode='both': SD + HD sequential sends 2, simultaneous SD+HD jump sends 1.
	setMode("both")
	svc.NotifyYouTubeProgress(ctx, baseJob, &jobs.YouTubeProcessing{}, jobs.YouTubeProcessing{Playable: true})
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 SD push in both mode, got %d", n)
	}
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-123", UserID: user.ID, Title: "Padel Match", Status: db.JobStatusCompleted},
		&jobs.YouTubeProcessing{Playable: true},
		jobs.YouTubeProcessing{Playable: true, HDReady: true},
	)
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 HD push in both mode, got %d", n)
	}
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-jump", UserID: user.ID, Title: "Fast Match", Status: db.JobStatusCompleted},
		nil,
		jobs.YouTubeProcessing{Playable: true, HDReady: true},
	)
	if n := resetCount(); n != 1 {
		t.Fatalf("expected 1 combined push when SD+HD arrive together, got %d", n)
	}

	// Failed YouTube jobs are handled by NotifyJobFailed, not NotifyYouTubeProgress.
	svc.NotifyYouTubeProgress(ctx, db.Job{ID: "job-fail", UserID: user.ID, Status: db.JobStatusFailed},
		nil, jobs.YouTubeProcessing{Playable: true, HDReady: true})
	if n := resetCount(); n != 0 {
		t.Fatalf("expected 0 pushes from NotifyYouTubeProgress for failed job, got %d", n)
	}
}

func TestNotifyDownloadFailedAuthAndExpiryWarnings(t *testing.T) {
	ctx := context.Background()
	store, sealer, user := openNotifyTestSetup(t)

	var (
		mu       sync.Mutex
		requests int
	)
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	svc := NewService(ServiceOptions{
		Store:      store,
		Sealer:     sealer,
		HTTPClient: pushSrv.Client(),
		Now:        func() time.Time { return now },
	})
	if err := svc.EnsureVAPIDKeys(ctx); err != nil {
		t.Fatalf("EnsureVAPIDKeys: %v", err)
	}
	p256, auth := generateTestBrowserSubscriptionKeys(t)
	if _, err := store.UpsertPushSubscription(ctx, user.ID, pushSrv.URL+"/sub", p256, auth); err != nil {
		t.Fatalf("UpsertPushSubscription: %v", err)
	}

	outBytes := int64(52428800)
	svc.NotifyDownloadReady(ctx, db.Job{
		ID:          "job-dl",
		UserID:      user.ID,
		Title:       "Morning Padel",
		OutputBytes: &outBytes,
	})
	svc.NotifyJobFailed(ctx, db.Job{
		ID:      "job-disk",
		UserID:  user.ID,
		Title:   "Disk Full Match",
		Message: "low disk space on /data",
	})
	svc.NotifyJobFailed(ctx, db.Job{
		ID:              "job-missing",
		UserID:          user.ID,
		Title:           "Missing Parts Match",
		MissingSegments: `[{"index":2,"filename":"seg2.ts","url":"https://cdn/seg2.ts","error":"404"}]`,
	})
	svc.NotifyYouTubeAuthExpiredAsync(user.ID)
	if err := svc.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	mu.Lock()
	if requests != 4 {
		t.Fatalf("expected 4 push notifications (dl, disk, missing, auth), got %d", requests)
	}
	requests = 0
	mu.Unlock()

	// Day 5 connection -> no expiry warning.
	connDay5 := now.Add(-5 * 24 * time.Hour)
	if err := store.SaveYouTubeTokens(ctx, user.ID, []byte("enc-1"), connDay5, "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens day 5: %v", err)
	}
	warned, err := svc.CheckYouTubeExpiryWarnings(ctx)
	if err != nil || warned != 0 {
		t.Fatalf("expected 0 day-5 warnings, got warned=%d err=%v", warned, err)
	}

	// Day 6 connection -> sends warning once and deduplicates subsequent runs.
	connDay6 := now.Add(-(6*24*time.Hour + time.Hour))
	if err := store.SaveYouTubeTokens(ctx, user.ID, []byte("enc-2"), connDay6, "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens day 6: %v", err)
	}
	warned, err = svc.CheckYouTubeExpiryWarnings(ctx)
	if err != nil || warned != 1 {
		t.Fatalf("expected 1 day-6 warning, got warned=%d err=%v", warned, err)
	}
	warned, err = svc.CheckYouTubeExpiryWarnings(ctx)
	if err != nil || warned != 0 {
		t.Fatalf("expected 0 duplicate warnings on re-check, got warned=%d err=%v", warned, err)
	}

	// Reconnecting resets warned flag -> sends again if new token also ages >= 6 days.
	if err := store.SaveYouTubeTokens(ctx, user.ID, []byte("enc-3"), connDay6.Add(-time.Hour), "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens reconnect: %v", err)
	}
	warned, err = svc.CheckYouTubeExpiryWarnings(ctx)
	if err != nil || warned != 1 {
		t.Fatalf("expected 1 warning after reconnect reset, got warned=%d err=%v", warned, err)
	}

	// Disabling toggle suppresses warnings.
	st, _ := store.GetUserSettings(ctx, user.ID)
	st.YouTubeTestingModeWarn = false
	if err := store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatalf("UpdateUserSettings: %v", err)
	}
	if err := store.SaveYouTubeTokens(ctx, user.ID, []byte("enc-4"), connDay6.Add(-2*time.Hour), "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens toggle off: %v", err)
	}
	warned, err = svc.CheckYouTubeExpiryWarnings(ctx)
	if err != nil || warned != 0 {
		t.Fatalf("expected 0 warnings when youtube_testing_mode_warn=0, got warned=%d err=%v", warned, err)
	}

	mu.Lock()
	if requests != 2 {
		t.Fatalf("expected exactly 2 expiry warning HTTP requests, got %d", requests)
	}
	mu.Unlock()
}
