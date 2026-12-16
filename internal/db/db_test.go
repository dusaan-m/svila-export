package db

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestOpen_FilePragmasAndIdempotentMigrations(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "app.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open file db: %v", err)
	}

	var fk int
	if err := store.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("pragma foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	var jm string
	if err := store.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	if jm != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", jm)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open to verify goose migrations are idempotent
	store2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open file db: %v", err)
	}
	defer func() { _ = store2.Close() }()

	if err := store2.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestUsersSessionsAndPasswordReset(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open memory db: %v", err)
	}
	defer func() { _ = store.Close() }()

	n, err := store.CountUsers(ctx)
	if err != nil || n != 0 {
		t.Fatalf("expected 0 users, got %d, err=%v", n, err)
	}

	u, err := store.CreateUser(ctx, "owner", "hash-1", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if !u.IsOwner || u.Username != "owner" {
		t.Fatalf("unexpected user: %+v", u)
	}

	// Default user_settings created automatically
	st, err := store.GetUserSettings(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUserSettings: %v", err)
	}
	if st.DefaultTitleTemplate != "padel {dd}.{mm}.{yyyy}" || st.MinFreeDiskGB != 5 || st.DownloadConcurrency != 16 {
		t.Fatalf("unexpected default settings: %+v", st)
	}

	// Session creation & lookup
	now := time.Now().UTC()
	if _, err := store.CreateSession(ctx, "tok-valid", u.ID, "GoTest/1.0", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession valid: %v", err)
	}
	if _, err := store.CreateSession(ctx, "tok-expired", u.ID, "GoTest/1.0", now.Add(-time.Minute)); err != nil {
		t.Fatalf("CreateSession expired: %v", err)
	}

	sess, user, err := store.GetSessionWithUser(ctx, "tok-valid", now)
	if err != nil {
		t.Fatalf("GetSessionWithUser valid: %v", err)
	}
	if sess.UserID != u.ID || user.Username != "owner" {
		t.Fatalf("unexpected session/user: %+v / %+v", sess, user)
	}

	if _, _, err := store.GetSessionWithUser(ctx, "tok-expired", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired session, got %v", err)
	}

	// ResetUserPassword updates hash and invalidates all sessions for that user
	updated, err := store.ResetUserPassword(ctx, "owner", "hash-2")
	if err != nil {
		t.Fatalf("ResetUserPassword: %v", err)
	}
	if updated.PasswordHash != "hash-2" {
		t.Fatalf("expected updated hash-2, got %q", updated.PasswordHash)
	}
	if _, _, err := store.GetSessionWithUser(ctx, "tok-valid", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after password reset, got %v", err)
	}

	if _, err := store.ResetUserPassword(ctx, "nonexistent", "hash-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nonexistent user reset, got %v", err)
	}

	// Foreign key cascade on user deletion
	if _, err := store.CreateSession(ctx, "tok-cascade", u.ID, "UA", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession cascade: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM users WHERE id = ?`, u.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if _, err := store.GetUserSettings(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected user_settings cascaded delete, got %v", err)
	}
	if _, _, err := store.GetSessionWithUser(ctx, "tok-cascade", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected sessions cascaded delete, got %v", err)
	}
}

func TestSettingsAppSecretsAndJobs(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	u, err := store.CreateUser(ctx, "owner", "hash", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	if err := store.SetInitialSvilaCredentials(ctx, u.ID, "player@padel.club", []byte{1, 2, 3}); err != nil {
		t.Fatalf("SetInitialSvilaCredentials: %v", err)
	}

	st, err := store.GetUserSettings(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUserSettings: %v", err)
	}
	if st.SvilaEmail != "player@padel.club" || !bytes.Equal(st.SvilaPasswordEnc, []byte{1, 2, 3}) {
		t.Fatalf("unexpected initial svila creds: %+v", st)
	}

	st.DefaultTitleTemplate = "Club {dd}.{mm}"
	st.DefaultPrivacy = "unlisted"
	st.DefaultUploadEnabled = false
	st.MP4RetentionMode = "days"
	st.MP4RetentionDays = 7
	st.MinFreeDiskGB = 10
	st.DownloadConcurrency = 24
	st.DownloadMaxMbps = 500
	if err := store.UpdateUserSettings(ctx, st); err != nil {
		t.Fatalf("UpdateUserSettings: %v", err)
	}

	got, err := store.GetUserSettings(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUserSettings after update: %v", err)
	}
	if got.DefaultTitleTemplate != "Club {dd}.{mm}" || got.DefaultPrivacy != "unlisted" || got.DefaultUploadEnabled ||
		got.MP4RetentionMode != "days" || got.MP4RetentionDays != 7 || got.MinFreeDiskGB != 10 ||
		got.DownloadConcurrency != 24 || got.DownloadMaxMbps != 500 {
		t.Fatalf("updated settings mismatch: %+v", got)
	}

	// App secrets upsert
	if _, err := store.GetAppSecret(ctx, "vapid_public"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing secret, got %v", err)
	}
	if err := store.SetAppSecret(ctx, "vapid_public", []byte("pub-1")); err != nil {
		t.Fatalf("SetAppSecret 1: %v", err)
	}
	if err := store.SetAppSecret(ctx, "vapid_public", []byte("pub-2")); err != nil {
		t.Fatalf("SetAppSecret 2: %v", err)
	}
	sec, err := store.GetAppSecret(ctx, "vapid_public")
	if err != nil || !bytes.Equal(sec, []byte("pub-2")) {
		t.Fatalf("GetAppSecret got %q, err=%v", sec, err)
	}

	// Empty jobs list
	jobs, err := store.ListJobsByUser(ctx, u.ID, 50)
	if err != nil {
		t.Fatalf("ListJobsByUser: %v", err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected 0 jobs, got %d", len(jobs))
	}
}

func TestYouTubeTokenLifecycleAndListAllUserSettings(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	u1, err := store.CreateUser(ctx, "owner", "hash-1", true)
	if err != nil {
		t.Fatalf("CreateUser 1: %v", err)
	}
	u2, err := store.CreateUser(ctx, "other", "hash-2", false)
	if err != nil {
		t.Fatalf("CreateUser 2: %v", err)
	}

	// Verify 002 migration column youtube_auth_error defaults empty
	st1, err := store.GetUserSettings(ctx, u1.ID)
	if err != nil {
		t.Fatalf("GetUserSettings u1: %v", err)
	}
	if st1.YouTubeAuthError != "" {
		t.Fatalf("expected empty youtube_auth_error, got %q", st1.YouTubeAuthError)
	}

	// Set a default playlist ID and save initial YouTube tokens
	st1.DefaultPlaylistID = "PL_PREF_1"
	if err := store.UpdateUserSettings(ctx, st1); err != nil {
		t.Fatalf("UpdateUserSettings: %v", err)
	}
	connectedAt := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	if err := store.SaveYouTubeTokens(ctx, u1.ID, []byte("enc-v1"), connectedAt, "https://www.googleapis.com/auth/youtube.force-ssl"); err != nil {
		t.Fatalf("SaveYouTubeTokens: %v", err)
	}

	got, err := store.GetUserSettings(ctx, u1.ID)
	if err != nil {
		t.Fatalf("GetUserSettings after save: %v", err)
	}
	if !bytes.Equal(got.YouTubeTokensEnc, []byte("enc-v1")) || got.YouTubeConnectedAt == nil || !got.YouTubeConnectedAt.Equal(connectedAt) {
		t.Fatalf("unexpected saved tokens: %+v", got)
	}
	if got.YouTubeScopes != "https://www.googleapis.com/auth/youtube.force-ssl" || got.YouTubeAuthError != "" {
		t.Fatalf("unexpected scopes/auth error: %+v", got)
	}

	// Refresh token update must NOT modify youtube_connected_at
	if err := store.UpdateYouTubeTokensOnly(ctx, u1.ID, []byte("enc-v2")); err != nil {
		t.Fatalf("UpdateYouTubeTokensOnly: %v", err)
	}
	got, _ = store.GetUserSettings(ctx, u1.ID)
	if !bytes.Equal(got.YouTubeTokensEnc, []byte("enc-v2")) {
		t.Fatalf("expected enc-v2 after refresh, got %q", got.YouTubeTokensEnc)
	}
	if got.YouTubeConnectedAt == nil || !got.YouTubeConnectedAt.Equal(connectedAt) {
		t.Fatalf("expected youtube_connected_at preserved (%v), got %v", connectedAt, got.YouTubeConnectedAt)
	}

	// MarkYouTubeAuthError with clearTokens=true clears tokens and preserves default_playlist_id
	if err := store.MarkYouTubeAuthError(ctx, u1.ID, "invalid_grant expired", true); err != nil {
		t.Fatalf("MarkYouTubeAuthError: %v", err)
	}
	got, _ = store.GetUserSettings(ctx, u1.ID)
	if got.YouTubeAuthError != "invalid_grant expired" || len(got.YouTubeTokensEnc) != 0 || got.YouTubeConnectedAt != nil || got.YouTubeScopes != "" {
		t.Fatalf("expected cleared tokens and auth error, got %+v", got)
	}
	if got.DefaultPlaylistID != "PL_PREF_1" {
		t.Fatalf("expected default_playlist_id preserved, got %q", got.DefaultPlaylistID)
	}

	// Save again clears youtube_auth_error
	if err := store.SaveYouTubeTokens(ctx, u1.ID, []byte("enc-v3"), connectedAt.Add(24*time.Hour), "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens reconnect: %v", err)
	}
	got, _ = store.GetUserSettings(ctx, u1.ID)
	if got.YouTubeAuthError != "" || !bytes.Equal(got.YouTubeTokensEnc, []byte("enc-v3")) {
		t.Fatalf("expected auth error cleared on reconnect, got %+v", got)
	}

	// DisconnectYouTube clears tokens + error while preserving default_playlist_id
	if err := store.DisconnectYouTube(ctx, u1.ID); err != nil {
		t.Fatalf("DisconnectYouTube: %v", err)
	}
	got, _ = store.GetUserSettings(ctx, u1.ID)
	if len(got.YouTubeTokensEnc) != 0 || got.YouTubeConnectedAt != nil || got.YouTubeAuthError != "" || got.DefaultPlaylistID != "PL_PREF_1" {
		t.Fatalf("unexpected state after DisconnectYouTube: %+v", got)
	}

	// ListAllUserSettings returns both users
	all, err := store.ListAllUserSettings(ctx)
	if err != nil {
		t.Fatalf("ListAllUserSettings: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 user_settings rows, got %d (%v, %v)", len(all), u1.ID, u2.ID)
	}
}

func TestScopedPreferencesAndGuardedYouTubeWrites(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	user, err := store.CreateUser(ctx, "owner", "hash", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	connectedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	oldTokens := []byte("old-connection")
	if err := store.SaveYouTubeTokens(ctx, user.ID, oldTokens, connectedAt, "scope-old"); err != nil {
		t.Fatalf("SaveYouTubeTokens: %v", err)
	}
	staleSettings, err := store.GetUserSettings(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserSettings: %v", err)
	}

	if err := store.DisconnectYouTube(ctx, user.ID); err != nil {
		t.Fatalf("DisconnectYouTube: %v", err)
	}
	staleSettings.DefaultPlaylistID = "PL_PREFERENCE"
	if err := store.UpdateUserSettings(ctx, staleSettings); err != nil {
		t.Fatalf("UpdateUserSettings: %v", err)
	}
	settings, err := store.GetUserSettings(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserSettings after preferences update: %v", err)
	}
	if len(settings.YouTubeTokensEnc) != 0 || settings.YouTubeConnectedAt != nil || settings.YouTubeScopes != "" || settings.YouTubeAuthError != "" {
		t.Fatalf("stale preferences restored disconnected YouTube state: %+v", settings)
	}
	if settings.DefaultPlaylistID != "PL_PREFERENCE" {
		t.Fatalf("preference update was not saved: %q", settings.DefaultPlaylistID)
	}

	newTokens := []byte("new-connection")
	if err := store.SaveYouTubeTokens(ctx, user.ID, newTokens, connectedAt.Add(time.Hour), "scope-new"); err != nil {
		t.Fatalf("SaveYouTubeTokens reconnect: %v", err)
	}
	if updated, err := store.UpdateYouTubeTokensIfCurrent(ctx, user.ID, oldTokens, []byte("stale-refresh")); err != nil || updated {
		t.Fatalf("stale refresh should not update a reconnected account, updated=%v err=%v", updated, err)
	}
	if updated, err := store.MarkYouTubeAuthErrorIfCurrent(ctx, user.ID, oldTokens, "stale invalid_grant"); err != nil || updated {
		t.Fatalf("stale invalid_grant should not clear a reconnected account, updated=%v err=%v", updated, err)
	}
	settings, err = store.GetUserSettings(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserSettings after stale writes: %v", err)
	}
	if !bytes.Equal(settings.YouTubeTokensEnc, newTokens) || settings.YouTubeAuthError != "" || settings.YouTubeConnectedAt == nil || !settings.YouTubeConnectedAt.Equal(connectedAt.Add(time.Hour)) {
		t.Fatalf("stale OAuth write changed reconnected state: %+v", settings)
	}

	refreshedTokens := []byte("refreshed-connection")
	if updated, err := store.UpdateYouTubeTokensIfCurrent(ctx, user.ID, newTokens, refreshedTokens); err != nil || !updated {
		t.Fatalf("current refresh should update tokens, updated=%v err=%v", updated, err)
	}
	if updated, err := store.MarkYouTubeAuthErrorIfCurrent(ctx, user.ID, newTokens, "stale invalid_grant"); err != nil || updated {
		t.Fatalf("invalid_grant from before refresh should be ignored, updated=%v err=%v", updated, err)
	}
	if updated, err := store.MarkYouTubeAuthErrorIfCurrent(ctx, user.ID, refreshedTokens, "current invalid_grant"); err != nil || !updated {
		t.Fatalf("invalid_grant for current tokens should update state, updated=%v err=%v", updated, err)
	}
}

func TestPushSubscriptionsAndExpiryWarnedLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	u1, err := store.CreateUser(ctx, "owner", "hash-1", true)
	if err != nil {
		t.Fatalf("CreateUser 1: %v", err)
	}
	u2, err := store.CreateUser(ctx, "other", "hash-2", false)
	if err != nil {
		t.Fatalf("CreateUser 2: %v", err)
	}

	// Verify 003 migration column defaults empty
	st1, err := store.GetUserSettings(ctx, u1.ID)
	if err != nil {
		t.Fatalf("GetUserSettings u1: %v", err)
	}
	if st1.YouTubeExpiryWarnedFor != "" {
		t.Fatalf("expected empty youtube_expiry_warned_for, got %q", st1.YouTubeExpiryWarnedFor)
	}

	// Save tokens, mark expiry warned, and confirm reset on SaveYouTubeTokens and DisconnectYouTube.
	conn1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	if err := store.SaveYouTubeTokens(ctx, u1.ID, []byte("enc-1"), conn1, "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens: %v", err)
	}
	connKey := FormatTime(conn1)
	if err := store.MarkYouTubeExpiryWarned(ctx, u1.ID, connKey); err != nil {
		t.Fatalf("MarkYouTubeExpiryWarned: %v", err)
	}
	if err := store.MarkYouTubeExpiryWarned(ctx, "missing-user", connKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing user, got %v", err)
	}
	st1, _ = store.GetUserSettings(ctx, u1.ID)
	if st1.YouTubeExpiryWarnedFor != connKey {
		t.Fatalf("expected youtube_expiry_warned_for=%q, got %q", connKey, st1.YouTubeExpiryWarnedFor)
	}

	// Reconnecting YouTube resets youtube_expiry_warned_for
	if err := store.SaveYouTubeTokens(ctx, u1.ID, []byte("enc-2"), conn1.Add(48*time.Hour), "scope"); err != nil {
		t.Fatalf("SaveYouTubeTokens reconnect: %v", err)
	}
	st1, _ = store.GetUserSettings(ctx, u1.ID)
	if st1.YouTubeExpiryWarnedFor != "" {
		t.Fatalf("expected youtube_expiry_warned_for reset on reconnect, got %q", st1.YouTubeExpiryWarnedFor)
	}

	if err := store.MarkYouTubeExpiryWarned(ctx, u1.ID, "warn-key"); err != nil {
		t.Fatalf("MarkYouTubeExpiryWarned 2: %v", err)
	}
	if err := store.DisconnectYouTube(ctx, u1.ID); err != nil {
		t.Fatalf("DisconnectYouTube: %v", err)
	}
	st1, _ = store.GetUserSettings(ctx, u1.ID)
	if st1.YouTubeExpiryWarnedFor != "" {
		t.Fatalf("expected youtube_expiry_warned_for reset on disconnect, got %q", st1.YouTubeExpiryWarnedFor)
	}

	// Push subscriptions upsert, list, count, scoped delete, and delete by ID.
	sub1, err := store.UpsertPushSubscription(ctx, u1.ID, "https://push.example/ep1", "p256-1", "auth-1")
	if err != nil {
		t.Fatalf("UpsertPushSubscription 1: %v", err)
	}
	if sub1.ID == "" || sub1.UserID != u1.ID || sub1.Endpoint != "https://push.example/ep1" {
		t.Fatalf("unexpected sub1: %+v", sub1)
	}

	// Re-upserting same endpoint updates keys and keeps single row.
	sub1Updated, err := store.UpsertPushSubscription(ctx, u1.ID, "https://push.example/ep1", "p256-1b", "auth-1b")
	if err != nil {
		t.Fatalf("UpsertPushSubscription conflict update: %v", err)
	}
	if sub1Updated.P256dh != "p256-1b" || sub1Updated.Auth != "auth-1b" {
		t.Fatalf("expected updated keys, got %+v", sub1Updated)
	}

	sub2, err := store.UpsertPushSubscription(ctx, u1.ID, "https://push.example/ep2", "p256-2", "auth-2")
	if err != nil {
		t.Fatalf("UpsertPushSubscription 2: %v", err)
	}

	cnt, err := store.CountPushSubscriptionsByUser(ctx, u1.ID)
	if err != nil || cnt != 2 {
		t.Fatalf("CountPushSubscriptionsByUser got %d, err=%v", cnt, err)
	}
	list, err := store.ListPushSubscriptionsByUser(ctx, u1.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListPushSubscriptionsByUser got %d, err=%v", len(list), err)
	}

	// Cross-user DeletePushSubscriptionByEndpoint must not delete u1's subscription.
	deleted, err := store.DeletePushSubscriptionByEndpoint(ctx, u2.ID, "https://push.example/ep1")
	if err != nil || deleted {
		t.Fatalf("expected cross-user delete false, got deleted=%v err=%v", deleted, err)
	}

	// Owning user delete succeeds.
	deleted, err = store.DeletePushSubscriptionByEndpoint(ctx, u1.ID, "https://push.example/ep1")
	if err != nil || !deleted {
		t.Fatalf("expected owner delete true, got deleted=%v err=%v", deleted, err)
	}

	// DeletePushSubscriptionByID removes sub2.
	if err := store.DeletePushSubscriptionByID(ctx, sub2.ID); err != nil {
		t.Fatalf("DeletePushSubscriptionByID: %v", err)
	}
	cnt, err = store.CountPushSubscriptionsByUser(ctx, u1.ID)
	if err != nil || cnt != 0 {
		t.Fatalf("expected 0 remaining push subscriptions, got %d, err=%v", cnt, err)
	}
}
