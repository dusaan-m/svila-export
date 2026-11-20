package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
)

func TestRunResetPassword(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "app.db")

	store, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	oldHash, err := crypto.HashPassword("old-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	user, err := store.CreateUser(ctx, "owner", oldHash, true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := store.CreateSession(ctx, "active-tok-hash", user.ID, "TestAgent", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	if err := runResetPassword([]string{"--data-dir", dataDir, "--username", "owner", "--password", "new-secret-pw"}); err != nil {
		t.Fatalf("runResetPassword: %v", err)
	}

	reopened, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	updated, err := reopened.GetUserByUsername(ctx, "owner")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	if ok, err := crypto.VerifyPassword("new-secret-pw", updated.PasswordHash); err != nil || !ok {
		t.Fatalf("expected new password to verify, ok=%v err=%v", ok, err)
	}
	if _, _, err := reopened.GetSessionWithUser(ctx, "active-tok-hash", time.Now().UTC()); err != db.ErrNotFound {
		t.Fatalf("expected active session invalidated, got err=%v", err)
	}

	if err := runResetPassword([]string{"--data-dir", dataDir, "--username", "missing", "--password", "pw"}); err == nil {
		t.Fatal("expected error resetting nonexistent user")
	}
}

func TestCheckHealthURL(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer okSrv.Close()

	if err := checkHealthURL(okSrv.URL); err != nil {
		t.Fatalf("expected 200 healthcheck to succeed, got %v", err)
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	if err := checkHealthURL(failSrv.URL); err == nil {
		t.Fatal("expected 503 healthcheck to fail")
	}
}
