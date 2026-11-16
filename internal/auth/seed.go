package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
)

// SeedOwnerIfEmpty seeds the initial owner account and optional Svila credentials
// when the users table is empty. Subsequent boots do not overwrite DB state.
func SeedOwnerIfEmpty(ctx context.Context, store *db.Store, sealer *crypto.Sealer, cfg *config.Config) (bool, error) {
	count, err := store.CountUsers(ctx)
	if err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}

	username := strings.TrimSpace(cfg.OwnerUsername)
	if username == "" {
		return false, errors.New("OWNER_USERNAME must not be empty when seeding initial owner")
	}
	if cfg.OwnerPassword == "" {
		return false, errors.New("OWNER_PASSWORD is required on first boot when users table is empty")
	}

	hash, err := crypto.HashPassword(cfg.OwnerPassword)
	if err != nil {
		return false, fmt.Errorf("hash owner password: %w", err)
	}

	user, err := store.CreateUser(ctx, username, hash, true)
	if err != nil {
		return false, fmt.Errorf("seed owner user: %w", err)
	}

	if cfg.SvilaEmail != "" || cfg.SvilaPassword != "" {
		var svilaPassEnc []byte
		if cfg.SvilaPassword != "" {
			svilaPassEnc, err = sealer.EncryptString(cfg.SvilaPassword)
			if err != nil {
				return false, fmt.Errorf("encrypt initial svila password: %w", err)
			}
		}
		if err := store.SetInitialSvilaCredentials(ctx, user.ID, cfg.SvilaEmail, svilaPassEnc); err != nil {
			return false, fmt.Errorf("seed svila credentials: %w", err)
		}
	}

	return true, nil
}
