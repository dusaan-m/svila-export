# Svila Export

Self-hosted Go web application for browsing Svila.ai recordings, remuxing HLS streams into MP4s with `ffmpeg`, and uploading them to YouTube.

## Requirements

- Go 1.26+
- `templ`
- `ffmpeg` and `ffprobe` (both are provided by the FFmpeg package)

## Local Development

Copy `.env.example` to `.env` and set at least `ENCRYPTION_KEY` (e.g. `openssl rand -base64 32`), `OWNER_PASSWORD`, and `DATA_DIR=./data`.

```bash
cp .env.example .env
make generate
make test
make dev
```

Available `Makefile` targets:

- `make generate`: generate `templ` Go templates
- `make test`: run `go test -race -v ./...`
- `make dev`: generate templates and run `./cmd/server serve`
- `make build`: build a static binary at `bin/svila-export`

## CLI

`svila-export` supports three subcommands:

- `svila-export serve`: start the HTTP server (default when no subcommand is given)
- `svila-export reset-password --username <user> [--password <pw>] [--data-dir <dir>]`: reset a user's password and invalidate active sessions
- `svila-export healthcheck`: probe `/healthz` on `127.0.0.1:$PORT` (defaults to `8080`)

## Docker Compose

Copy `.env.example` to `.env`, set `ENCRYPTION_KEY`, `OWNER_PASSWORD`, `BASE_URL`, and optionally `YOUTUBE_CLIENT_ID` and `YOUTUBE_CLIENT_SECRET`, then start the container:

```bash
docker compose up -d --build
```

If using the bundled Cloudflare Tunnel service, set `CLOUDFLARE_TUNNEL_TOKEN` in `.env` and run:

```bash
docker compose --profile tunnel up -d --build
```

See [DEPLOY.md](DEPLOY.md) for production setup (Google OAuth, Cloudflare Tunnel, Hetzner VPS with Caddy), backups, and troubleshooting.
