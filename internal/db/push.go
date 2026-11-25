package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func (s *Store) UpsertPushSubscription(ctx context.Context, userID, endpoint, p256dh, authKey string) (*PushSubscription, error) {
	subID, err := newUUIDv7()
	if err != nil {
		return nil, err
	}
	nowStr := FormatTime(time.Now().UTC())

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO push_subscriptions (id, user_id, endpoint, p256dh, auth, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(endpoint) DO UPDATE SET
			user_id = excluded.user_id,
			p256dh = excluded.p256dh,
			auth = excluded.auth
	`, subID, userID, endpoint, p256dh, authKey, nowStr)
	if err != nil {
		return nil, fmt.Errorf("upsert push subscription: %w", err)
	}

	var sub PushSubscription
	var createdStr string
	err = s.db.QueryRowContext(ctx, `
		SELECT id, user_id, endpoint, p256dh, auth, created_at
		FROM push_subscriptions
		WHERE endpoint = ?
	`, endpoint).Scan(&sub.ID, &sub.UserID, &sub.Endpoint, &sub.P256dh, &sub.Auth, &createdStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("query upserted push subscription: %w", err)
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return nil, fmt.Errorf("parse push subscription created_at: %w", err)
	}
	sub.CreatedAt = createdAt
	return &sub, nil
}

func (s *Store) ListPushSubscriptionsByUser(ctx context.Context, userID string) ([]PushSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, user_id, endpoint, p256dh, auth, created_at
		FROM push_subscriptions
		WHERE user_id = ?
		ORDER BY created_at DESC, id DESC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("list push subscriptions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []PushSubscription
	for rows.Next() {
		var sub PushSubscription
		var createdStr string
		if err := rows.Scan(&sub.ID, &sub.UserID, &sub.Endpoint, &sub.P256dh, &sub.Auth, &createdStr); err != nil {
			return nil, fmt.Errorf("scan push subscription: %w", err)
		}
		createdAt, err := ParseTime(createdStr)
		if err != nil {
			return nil, fmt.Errorf("parse push subscription created_at: %w", err)
		}
		sub.CreatedAt = createdAt
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate push subscriptions: %w", err)
	}
	return out, nil
}

func (s *Store) CountPushSubscriptionsByUser(ctx context.Context, userID string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM push_subscriptions WHERE user_id = ?`, userID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count push subscriptions: %w", err)
	}
	return count, nil
}

func (s *Store) DeletePushSubscriptionByEndpoint(ctx context.Context, userID, endpoint string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM push_subscriptions
		WHERE user_id = ? AND endpoint = ?
	`, userID, endpoint)
	if err != nil {
		return false, fmt.Errorf("delete push subscription by endpoint: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected deleting push subscription: %w", err)
	}
	return n > 0, nil
}

func (s *Store) DeletePushSubscriptionByID(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete push subscription %q: %w", id, err)
	}
	return nil
}
