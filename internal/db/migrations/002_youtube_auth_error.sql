-- +goose Up
ALTER TABLE user_settings ADD COLUMN youtube_auth_error TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE user_settings DROP COLUMN youtube_auth_error;
