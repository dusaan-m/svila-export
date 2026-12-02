-- +goose Up
CREATE TABLE dismissed_recommendations (
    user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    svila_video_id TEXT NOT NULL,
    dismissed_at   TEXT NOT NULL,
    PRIMARY KEY (user_id, svila_video_id)
);

CREATE INDEX idx_dismissed_recommendations_user ON dismissed_recommendations(user_id);

-- +goose Down
DROP INDEX IF EXISTS idx_dismissed_recommendations_user;
DROP TABLE IF EXISTS dismissed_recommendations;
