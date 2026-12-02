package db

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (s *Store) DismissRecommendation(ctx context.Context, userID, svilaVideoID string, now time.Time) error {
	videoID := strings.TrimSpace(svilaVideoID)
	if videoID == "" {
		return fmt.Errorf("svila video ID is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dismissed_recommendations (user_id, svila_video_id, dismissed_at)
		VALUES (?, ?, ?)
		ON CONFLICT(user_id, svila_video_id) DO UPDATE SET dismissed_at = excluded.dismissed_at
	`, userID, videoID, FormatTime(now))
	if err != nil {
		return fmt.Errorf("dismiss recommendation %q: %w", videoID, err)
	}
	return nil
}

func (s *Store) ListDismissedRecommendations(ctx context.Context, userID string, videoIDs []string) (map[string]bool, error) {
	seen := make(map[string]struct{}, len(videoIDs))
	unique := make([]string, 0, len(videoIDs))
	for _, raw := range videoIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return map[string]bool{}, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")
	args := make([]any, 0, len(unique)+1)
	args = append(args, userID)
	for _, id := range unique {
		args = append(args, id)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT svila_video_id FROM dismissed_recommendations WHERE user_id = ? AND svila_video_id IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list dismissed recommendations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan dismissed recommendation: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dismissed recommendations: %w", err)
	}
	return out, nil
}
