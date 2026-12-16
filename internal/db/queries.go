package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func newUUIDv7() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generate UUIDv7: %w", err)
	}
	return id.String(), nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count users: %w", err)
	}
	return count, nil
}

func (s *Store) CreateUser(ctx context.Context, username, passwordHash string, isOwner bool) (*User, error) {
	userID, err := newUUIDv7()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	nowStr := FormatTime(now)

	err = s.withTx(ctx, "create user", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users (id, username, password_hash, is_owner, created_at) VALUES (?, ?, ?, ?, ?)`,
			userID, username, passwordHash, boolToInt(isOwner), nowStr,
		); err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_settings (user_id, updated_at) VALUES (?, ?)`,
			userID, nowStr,
		); err != nil {
			return fmt.Errorf("insert default user_settings: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &User{
		ID:           userID,
		Username:     username,
		PasswordHash: passwordHash,
		IsOwner:      isOwner,
		CreatedAt:    now,
	}, nil
}

func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, is_owner, created_at FROM users WHERE id = ?`,
		id,
	))
}

func (s *Store) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, is_owner, created_at FROM users WHERE username = ?`,
		username,
	))
}

func (s *Store) scanUser(row *sql.Row) (*User, error) {
	var u User
	var isOwner int
	var createdStr string
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &isOwner, &createdStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("scan user: %w", err)
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return nil, fmt.Errorf("parse user created_at: %w", err)
	}
	u.IsOwner = isOwner == 1
	u.CreatedAt = createdAt
	return &u, nil
}

func (s *Store) ResetUserPassword(ctx context.Context, username, newPasswordHash string) (*User, error) {
	var user User
	err := s.withTx(ctx, "reset password", func(tx *sql.Tx) error {
		var isOwner int
		var createdStr string
		err := tx.QueryRowContext(ctx,
			`SELECT id, username, is_owner, created_at FROM users WHERE username = ?`,
			username,
		).Scan(&user.ID, &user.Username, &isOwner, &createdStr)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lookup user for reset: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET password_hash = ? WHERE id = ?`,
			newPasswordHash, user.ID,
		); err != nil {
			return fmt.Errorf("update password hash: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, user.ID); err != nil {
			return fmt.Errorf("delete user sessions: %w", err)
		}

		createdAt, err := ParseTime(createdStr)
		if err != nil {
			return fmt.Errorf("parse user created_at: %w", err)
		}
		user.PasswordHash = newPasswordHash
		user.IsOwner = isOwner == 1
		user.CreatedAt = createdAt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *Store) CreateSession(ctx context.Context, tokenHash, userID, userAgent string, expiresAt time.Time) (*Session, error) {
	now := time.Now().UTC()
	exp := expiresAt.UTC()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, user_id, user_agent, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash, userID, userAgent, FormatTime(now), FormatTime(exp),
	)
	if err != nil {
		return nil, fmt.Errorf("insert session: %w", err)
	}
	return &Session{
		ID:        tokenHash,
		UserID:    userID,
		UserAgent: userAgent,
		CreatedAt: now,
		ExpiresAt: exp,
	}, nil
}

func (s *Store) GetSessionWithUser(ctx context.Context, tokenHash string, now time.Time) (*Session, *User, error) {
	var sess Session
	var user User
	var userAgent sql.NullString
	var sessCreatedStr, sessExpiresStr string
	var isOwner int
	var userCreatedStr string

	err := s.db.QueryRowContext(ctx, `
		SELECT
			s.id, s.user_id, s.user_agent, s.created_at, s.expires_at,
			u.id, u.username, u.password_hash, u.is_owner, u.created_at
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.id = ? AND s.expires_at > ?
	`, tokenHash, FormatTime(now)).Scan(
		&sess.ID, &sess.UserID, &userAgent, &sessCreatedStr, &sessExpiresStr,
		&user.ID, &user.Username, &user.PasswordHash, &isOwner, &userCreatedStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("query session with user: %w", err)
	}

	sessCreated, err := ParseTime(sessCreatedStr)
	if err != nil {
		return nil, nil, fmt.Errorf("parse session created_at: %w", err)
	}
	sessExpires, err := ParseTime(sessExpiresStr)
	if err != nil {
		return nil, nil, fmt.Errorf("parse session expires_at: %w", err)
	}
	userCreated, err := ParseTime(userCreatedStr)
	if err != nil {
		return nil, nil, fmt.Errorf("parse user created_at: %w", err)
	}

	sess.UserAgent = userAgent.String
	sess.CreatedAt = sessCreated
	sess.ExpiresAt = sessExpires
	user.IsOwner = isOwner == 1
	user.CreatedAt = userCreated

	return &sess, &user, nil
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, tokenHash); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

func (s *Store) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, FormatTime(now))
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected deleting expired sessions: %w", err)
	}
	return n, nil
}

const userSettingsSelectCols = `
	user_id, svila_email, svila_password_enc, youtube_tokens_enc,
	youtube_connected_at, youtube_scopes, youtube_auth_error, youtube_testing_mode_warn,
	youtube_expiry_warned_for, default_title_template, default_description, default_privacy,
	default_playlist_id, default_upload_enabled, push_youtube_mode,
	mp4_retention_mode, mp4_retention_days, min_free_disk_gb,
	download_concurrency, download_max_mbps, updated_at
`

func scanUserSettings(scanner rowScanner) (UserSettings, error) {
	var st UserSettings
	var ytConnectedAt sql.NullString
	var ytWarn, uploadEnabled int
	var updatedStr string

	err := scanner.Scan(
		&st.UserID, &st.SvilaEmail, &st.SvilaPasswordEnc, &st.YouTubeTokensEnc,
		&ytConnectedAt, &st.YouTubeScopes, &st.YouTubeAuthError, &ytWarn,
		&st.YouTubeExpiryWarnedFor, &st.DefaultTitleTemplate, &st.DefaultDescription, &st.DefaultPrivacy,
		&st.DefaultPlaylistID, &uploadEnabled, &st.PushYouTubeMode,
		&st.MP4RetentionMode, &st.MP4RetentionDays, &st.MinFreeDiskGB,
		&st.DownloadConcurrency, &st.DownloadMaxMbps, &updatedStr,
	)
	if err != nil {
		return UserSettings{}, err
	}

	st.YouTubeConnectedAt, err = parseOptionalTime(ytConnectedAt, "youtube_connected_at")
	if err != nil {
		return UserSettings{}, err
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return UserSettings{}, fmt.Errorf("parse user_settings updated_at: %w", err)
	}

	st.YouTubeTestingModeWarn = ytWarn == 1
	st.DefaultUploadEnabled = uploadEnabled == 1
	st.UpdatedAt = updatedAt
	return st, nil
}

func (s *Store) GetUserSettings(ctx context.Context, userID string) (*UserSettings, error) {
	st, err := scanUserSettings(s.db.QueryRowContext(ctx,
		`SELECT `+userSettingsSelectCols+` FROM user_settings WHERE user_id = ?`,
		userID,
	))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("query user_settings: %w", err)
	}
	return &st, nil
}

func (s *Store) ListAllUserSettings(ctx context.Context) ([]UserSettings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userSettingsSelectCols+` FROM user_settings ORDER BY user_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list user_settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []UserSettings
	for rows.Next() {
		st, err := scanUserSettings(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user_settings: %w", err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user_settings: %w", err)
	}
	return out, nil
}

// UpdateUserSettings only writes user-editable fields. OAuth state has its own lifecycle.
func (s *Store) UpdateUserSettings(ctx context.Context, st *UserSettings) error {
	now := time.Now().UTC()
	err := s.execExpectRow(ctx, "update user preferences", `
		UPDATE user_settings SET
			svila_email = ?,
			svila_password_enc = ?,
			youtube_testing_mode_warn = ?,
			default_title_template = ?,
			default_description = ?,
			default_privacy = ?,
			default_playlist_id = ?,
			default_upload_enabled = ?,
			push_youtube_mode = ?,
			mp4_retention_mode = ?,
			mp4_retention_days = ?,
			min_free_disk_gb = ?,
			download_concurrency = ?,
			download_max_mbps = ?,
			updated_at = ?
		WHERE user_id = ?
	`,
		st.SvilaEmail,
		st.SvilaPasswordEnc,
		boolToInt(st.YouTubeTestingModeWarn),
		st.DefaultTitleTemplate,
		st.DefaultDescription,
		st.DefaultPrivacy,
		st.DefaultPlaylistID,
		boolToInt(st.DefaultUploadEnabled),
		st.PushYouTubeMode,
		st.MP4RetentionMode,
		st.MP4RetentionDays,
		st.MinFreeDiskGB,
		st.DownloadConcurrency,
		st.DownloadMaxMbps,
		FormatTime(now),
		st.UserID,
	)
	if err != nil {
		return err
	}
	st.UpdatedAt = now
	return nil
}

func (s *Store) SaveYouTubeTokens(ctx context.Context, userID string, tokensEnc []byte, connectedAt time.Time, scopes string) error {
	now := time.Now().UTC()
	return s.execExpectRow(ctx, "save youtube tokens", `
		UPDATE user_settings
		SET youtube_tokens_enc = ?,
			youtube_connected_at = ?,
			youtube_scopes = ?,
			youtube_auth_error = '',
			youtube_expiry_warned_for = '',
			updated_at = ?
		WHERE user_id = ?
	`, tokensEnc, FormatTime(connectedAt.UTC()), scopes, FormatTime(now), userID)
}

// UpdateYouTubeTokensOnly updates encrypted OAuth tokens after an access-token refresh
// without modifying youtube_connected_at.
func (s *Store) UpdateYouTubeTokensOnly(ctx context.Context, userID string, tokensEnc []byte) error {
	now := time.Now().UTC()
	return s.execExpectRow(ctx, "update refreshed youtube tokens", `
		UPDATE user_settings
		SET youtube_tokens_enc = ?,
			youtube_auth_error = '',
			updated_at = ?
		WHERE user_id = ?
	`, tokensEnc, FormatTime(now), userID)
}

func (s *Store) UpdateYouTubeTokensIfCurrent(ctx context.Context, userID string, expectedTokensEnc, tokensEnc []byte) (bool, error) {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE user_settings
		SET youtube_tokens_enc = ?,
			youtube_auth_error = '',
			updated_at = ?
		WHERE user_id = ? AND youtube_tokens_enc = ?
	`, tokensEnc, FormatTime(now), userID, expectedTokensEnc)
	if err != nil {
		return false, fmt.Errorf("update refreshed youtube tokens: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected update refreshed youtube tokens: %w", err)
	}
	return n > 0, nil
}

func (s *Store) MarkYouTubeAuthError(ctx context.Context, userID, authErr string, clearTokens bool) error {
	now := time.Now().UTC()
	if clearTokens {
		return s.execExpectRow(ctx, "mark youtube auth error", `
			UPDATE user_settings
			SET youtube_auth_error = ?,
				youtube_tokens_enc = NULL,
				youtube_connected_at = NULL,
				youtube_scopes = '',
				updated_at = ?
			WHERE user_id = ?
		`, authErr, FormatTime(now), userID)
	}
	return s.execExpectRow(ctx, "mark youtube auth error", `
		UPDATE user_settings
		SET youtube_auth_error = ?,
			updated_at = ?
		WHERE user_id = ?
	`, authErr, FormatTime(now), userID)
}

func (s *Store) MarkYouTubeAuthErrorIfCurrent(ctx context.Context, userID string, expectedTokensEnc []byte, authErr string) (bool, error) {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE user_settings
		SET youtube_auth_error = ?,
			youtube_tokens_enc = NULL,
			youtube_connected_at = NULL,
			youtube_scopes = '',
			updated_at = ?
		WHERE user_id = ? AND youtube_tokens_enc = ?
	`, authErr, FormatTime(now), userID, expectedTokensEnc)
	if err != nil {
		return false, fmt.Errorf("mark youtube auth error: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected mark youtube auth error: %w", err)
	}
	return n > 0, nil
}

func (s *Store) DisconnectYouTube(ctx context.Context, userID string) error {
	now := time.Now().UTC()
	return s.execExpectRow(ctx, "disconnect youtube", `
		UPDATE user_settings
		SET youtube_tokens_enc = NULL,
			youtube_connected_at = NULL,
			youtube_scopes = '',
			youtube_auth_error = '',
			youtube_expiry_warned_for = '',
			updated_at = ?
		WHERE user_id = ?
	`, FormatTime(now), userID)
}

func (s *Store) MarkYouTubeExpiryWarned(ctx context.Context, userID, connectedAtKey string) error {
	now := time.Now().UTC()
	return s.execExpectRow(ctx, "mark youtube expiry warned", `
		UPDATE user_settings
		SET youtube_expiry_warned_for = ?,
			updated_at = ?
		WHERE user_id = ?
	`, connectedAtKey, FormatTime(now), userID)
}

func (s *Store) SetInitialSvilaCredentials(ctx context.Context, userID, email string, passwordEnc []byte) error {
	now := time.Now().UTC()
	return s.execExpectRow(ctx, "set initial svila credentials", `
		UPDATE user_settings
		SET svila_email = ?, svila_password_enc = ?, updated_at = ?
		WHERE user_id = ?
	`, email, passwordEnc, FormatTime(now), userID)
}

func (s *Store) GetAppSecret(ctx context.Context, key string) ([]byte, error) {
	var val []byte
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE key = ?`, key).Scan(&val)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get app_secret %q: %w", key, err)
	}
	return val, nil
}

func (s *Store) SetAppSecret(ctx context.Context, key string, value []byte) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO app_secrets (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("set app_secret %q: %w", key, err)
	}
	return nil
}
