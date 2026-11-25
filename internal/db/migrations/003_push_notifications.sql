-- +goose Up
ALTER TABLE user_settings ADD COLUMN youtube_expiry_warned_for TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_push_subscriptions_user_id ON push_subscriptions(user_id);

-- +goose Down
DROP INDEX IF EXISTS idx_push_subscriptions_user_id;
ALTER TABLE user_settings DROP COLUMN youtube_expiry_warned_for;
