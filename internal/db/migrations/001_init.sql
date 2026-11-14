-- +goose Up
CREATE TABLE users (
    id              TEXT PRIMARY KEY,
    username        TEXT NOT NULL UNIQUE,
    password_hash   TEXT NOT NULL,
    is_owner        INTEGER NOT NULL DEFAULT 0,
    created_at      TEXT NOT NULL
);

CREATE TABLE sessions (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    user_agent      TEXT,
    created_at      TEXT NOT NULL,
    expires_at      TEXT NOT NULL
);

CREATE INDEX idx_sessions_user_id ON sessions(user_id);
CREATE INDEX idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE user_settings (
    user_id                    TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    svila_email                TEXT NOT NULL DEFAULT '',
    svila_password_enc         BLOB,
    youtube_tokens_enc         BLOB,
    youtube_connected_at       TEXT,
    youtube_scopes             TEXT NOT NULL DEFAULT '',
    youtube_testing_mode_warn  INTEGER NOT NULL DEFAULT 1,
    default_title_template     TEXT NOT NULL DEFAULT 'padel {dd}.{mm}.{yyyy}',
    default_description        TEXT NOT NULL DEFAULT 'Padel match.',
    default_privacy            TEXT NOT NULL DEFAULT 'private',
    default_playlist_id        TEXT NOT NULL DEFAULT '',
    default_upload_enabled     INTEGER NOT NULL DEFAULT 1,
    push_youtube_mode          TEXT NOT NULL DEFAULT 'playable',
    mp4_retention_mode         TEXT NOT NULL DEFAULT 'keep',
    mp4_retention_days         INTEGER NOT NULL DEFAULT 14,
    min_free_disk_gb           INTEGER NOT NULL DEFAULT 5,
    download_concurrency       INTEGER NOT NULL DEFAULT 16,
    download_max_mbps          INTEGER NOT NULL DEFAULT 700,
    updated_at                 TEXT NOT NULL
);

CREATE TABLE app_secrets (
    key             TEXT PRIMARY KEY,
    value           BLOB NOT NULL
);

CREATE TABLE push_subscriptions (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    endpoint        TEXT NOT NULL UNIQUE,
    p256dh          TEXT NOT NULL,
    auth            TEXT NOT NULL,
    created_at      TEXT NOT NULL
);

CREATE TABLE jobs (
    id                  TEXT PRIMARY KEY,
    user_id             TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_url          TEXT NOT NULL,
    svila_video_id      TEXT NOT NULL,
    playlist_url        TEXT,
    match_date          TEXT,
    svila_meta_json     TEXT,

    title               TEXT NOT NULL DEFAULT '',
    description         TEXT NOT NULL DEFAULT '',
    privacy_status      TEXT NOT NULL DEFAULT 'private',
    target_playlist_id  TEXT NOT NULL DEFAULT '',
    upload_enabled      INTEGER NOT NULL DEFAULT 1,

    status              TEXT NOT NULL,
    queue_position      INTEGER,
    message             TEXT NOT NULL DEFAULT '',
    progress_json       TEXT NOT NULL DEFAULT '{}',
    missing_segments    TEXT,
    skipped_segments    TEXT,

    duration_seconds    REAL,
    segment_count       INTEGER,
    output_bytes        INTEGER,
    segments_state      TEXT NOT NULL DEFAULT 'pending',
    mp4_state           TEXT NOT NULL DEFAULT 'pending',
    mp4_deleted_at      TEXT,

    youtube_video_id    TEXT,
    youtube_url         TEXT,
    playlist_added      INTEGER NOT NULL DEFAULT 0,
    playlist_error      TEXT NOT NULL DEFAULT '',
    yt_processing_json  TEXT,

    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL,
    completed_at        TEXT
);

CREATE INDEX idx_jobs_user_created ON jobs(user_id, created_at DESC);
CREATE INDEX idx_jobs_user_svila_id ON jobs(user_id, svila_video_id);
CREATE INDEX idx_jobs_status ON jobs(status);

-- +goose Down
DROP INDEX IF EXISTS idx_jobs_status;
DROP INDEX IF EXISTS idx_jobs_user_svila_id;
DROP INDEX IF EXISTS idx_jobs_user_created;
DROP TABLE IF EXISTS jobs;
DROP TABLE IF EXISTS push_subscriptions;
DROP TABLE IF EXISTS app_secrets;
DROP TABLE IF EXISTS user_settings;
DROP INDEX IF EXISTS idx_sessions_expires_at;
DROP INDEX IF EXISTS idx_sessions_user_id;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS users;
