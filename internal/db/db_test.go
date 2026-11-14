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
}
