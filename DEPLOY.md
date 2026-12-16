# Deploying Svila Export

Svila Export runs as a single lightweight container (static Go binary + `ffmpeg`) storing its SQLite database (`app.db` in WAL mode) and job directories (`/data/jobs/<id>/`) on a persistent `/data` volume.

---

## 1. Prerequisites & Secret Generation

Generate a strong owner password and a strict 32-byte AES-256-GCM encryption key:

```bash
cp .env.example .env
openssl rand -base64 32   # paste into ENCRYPTION_KEY
openssl rand -base64 24   # paste into OWNER_PASSWORD
```

> [!WARNING]
> **Keep `ENCRYPTION_KEY` backed up securely.** Svila passwords, YouTube OAuth tokens, and the auto-generated Web Push VAPID private key are encrypted with `ENCRYPTION_KEY` before storage in SQLite. Changing it without clearing encrypted secrets will prevent decryption on boot.

Configure `.env`:

```dotenv
PORT=8080
BIND_ADDR=0.0.0.0
BASE_URL=https://svila.yourdomain.com
DATA_DIR=/data
TRUSTED_PROXIES=127.0.0.1/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16

OWNER_USERNAME=owner
OWNER_PASSWORD=<generated-password>
ENCRYPTION_KEY=<generated-32-byte-base64-key>

YOUTUBE_CLIENT_ID=<your-client-id>.apps.googleusercontent.com
YOUTUBE_CLIENT_SECRET=<your-client-secret>

# Optional initial Svila credentials (seeded once on first boot; editable in Settings)
SVILA_EMAIL=
SVILA_PASSWORD=
```

Note that `OWNER_USERNAME`, `OWNER_PASSWORD`, `SVILA_EMAIL`, and `SVILA_PASSWORD` are seeded **only on first boot when the `users` table is empty**. Afterward, SQLite is authoritative.

---

## 2. Google Cloud OAuth2 Setup (YouTube Uploads & Playlists)

1. Open [Google Cloud Console](https://console.cloud.google.com/) and create or select a project.
2. Enable the **YouTube Data API v3**.
3. Configure the **OAuth consent screen**:
   - Choose **External** (for personal use, **Testing** mode works without Google app verification; add your Google account under **Test users**).
   - Add scope `https://www.googleapis.com/auth/youtube.force-ssl`.
4. Create **Credentials -> OAuth client ID -> Web application**:
   - **Authorized redirect URI:** `https://svila.yourdomain.com/api/youtube/callback` (must match `${BASE_URL}/api/youtube/callback` exactly).
   - Copy the **Client ID** and **Client Secret** into `.env` (`YOUTUBE_CLIENT_ID`, `YOUTUBE_CLIENT_SECRET`).

> [!NOTE]
> Google OAuth apps left in **Testing** mode expire refresh tokens after **7 days**. Svila Export alerts you in the UI and via Web Push at day 6 (configurable via **Warn at day 6 for Google Testing-mode expiry** in Settings) and alerts immediately on `invalid_grant`.

---

## 3. Option A — Self-Hosting Behind Cloudflare Tunnel

Recommended for running at home or on a private machine without opening inbound firewall ports.

### Setup

1. In the **Cloudflare Zero Trust** dashboard, go to **Networks -> Tunnels -> Create a tunnel** (`Cloudflared`).
2. Copy the tunnel token into `.env`:
   ```dotenv
   CLOUDFLARE_TUNNEL_TOKEN=<your-tunnel-token>
   ```
3. In the tunnel's **Public Hostname** settings, add:
   - **Hostname:** `svila.yourdomain.com` (matching `BASE_URL`)
   - **Service Type:** `HTTP`
   - **URL:** `svila-export:8080`
4. Start both containers using the `tunnel` Compose profile:
   ```bash
   docker compose --profile tunnel up -d --build
   ```

### Verification Checklist Behind Cloudflare Tunnel

- [ ] **Healthcheck:** `docker compose ps` reports `svila-export` as `(healthy)`.
- [ ] **HTTPS & `Secure` Cookie:** Log in at `https://svila.yourdomain.com/login` and confirm DevTools shows the `svila_session` cookie marked `HttpOnly`, `SameSite=Lax`, and `Secure`.
- [ ] **Real Client IP & Rate Limit:** Check container logs (`docker compose logs -f svila-export`) for `client_ip` matching your public IP (via `CF-Connecting-IP`), not the Docker bridge IP.
- [ ] **Live SSE Updates (`/api/events`):** Start a transfer and verify progress bars & stage pills update smoothly in real time without needing page reloads.
- [ ] **In-Browser MP4 Seeking:** Toggle **Preview MP4** on a completed job and seek across the timeline (verifies HTTP `206 Partial Content` Range support through the tunnel).
- [ ] **PWA & Web Push:** Install the PWA on Android/Desktop/iOS, open **Settings -> YouTube & Notifications**, toggle **Enable Notifications**, and click **Send test notification**.
- [ ] **Android Share Sheet:** Share a link from the Svila app to **Svila Export** and confirm the URL pre-fills on `/`.

> [!TIP]
> If you put Cloudflare Access in front of your hostname, keep `/manifest.json`, `/sw.js`, `/static/icons/*`, and `/healthz` reachable or rely on Svila Export's built-in rate-limited cookie login so PWA installation and service worker updates work reliably.

---

## 4. Option B — Hetzner VPS + Caddy

Recommended for fast, always-on transfers in Europe (low latency to Svila CDN + YouTube).

### 1. Host Preparation & Firewall (UFW)

```bash
sudo apt-get update && sudo apt-get install -y docker.io docker-compose-v2 caddy
sudo ufw allow OpenSSH
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw enable
```

Bind Svila Export exclusively to loopback in `.env` so Caddy handles all external HTTPS traffic:

```dotenv
BIND_ADDR=127.0.0.1
PORT=8080
BASE_URL=https://svila.yourdomain.com
```

Start the container:

```bash
docker compose up -d --build
```

### 2. Caddyfile (`/etc/caddy/Caddyfile`)

```caddyfile
svila.yourdomain.com {
    encode zstd gzip

    # SSE event stream: disable response buffering so progress updates flush immediately
    handle /api/events* {
        reverse_proxy 127.0.0.1:8080 {
            flush_interval -1
        }
    }

    reverse_proxy 127.0.0.1:8080
}
```

Reload Caddy and inspect status:

```bash
sudo systemctl reload caddy
sudo systemctl status caddy
```

Caddy automatically provisions Let's Encrypt TLS certificates, sets `X-Forwarded-For` and `X-Forwarded-Proto: https` (trusted automatically via default `TRUSTED_PROXIES`), and serves HTTP/2 + HTTP/3.

---

## 5. Operations, Backups & Recovery

### Updating

```bash
git pull
docker compose up -d --build
```

If an active download, assembly, or YouTube upload was interrupted during restart:
- `resolving`, `downloading`, and `assembling` jobs automatically return to the front of the FIFO queue (reusing already-downloaded `.ts` segments).
- `uploading` jobs with a valid `match.mp4` (confirmed by `ffprobe` to contain video and have a plausible duration) safely transition to `ready` (*"Upload interrupted by server restart — tap Retry upload if it didn't finish on YouTube"*) to prevent duplicate uploads. Corrupt files are rejected and the job is marked failed.
- `youtube_processing` jobs automatically resume SD/HD polling.

### Password Recovery CLI

Reset a user's Argon2id password hash and invalidate all active sessions:

```bash
docker compose exec svila-export svila-export reset-password --username owner
```

Or non-interactively:

```bash
docker compose exec svila-export svila-export reset-password --username owner --password "new-long-random-password"
```

### SQLite Backups

Because SQLite runs in WAL mode, always back up cleanly either by stopping the container briefly or using SQLite's online `.backup` API:

```bash
# Option 1: Online consistent backup (requires sqlite3 on host)
sqlite3 ./data/app.db ".backup './backup-app-$(date +%F).db'"

# Option 2: Cold copy
docker compose stop svila-export
cp ./data/app.db ./backup-app-$(date +%F).db
docker compose start svila-export
```

Back up `.env` alongside `app.db` so `ENCRYPTION_KEY` is preserved.

---

## 6. Troubleshooting

- **Push notifications toggle disabled / "requires HTTPS":**
  - Web Push requires a secure (`https://`) origin and an active Service Worker. On **iOS / iPadOS (16.4+)**, Safari only exposes `PushManager` after you tap **Share -> Add to Home Screen** and open Svila Export from the Home Screen icon.
- **YouTube authorization keeps expiring every 7 days:**
  - Google Cloud OAuth apps in **Testing** mode issue 7-day refresh tokens. Reconnect from **Settings -> YouTube & Notifications**, or publish your Google Cloud OAuth app to **Production** (no longer capped at 7 days, though Google shows an unverified warning unless verified).
- **Transfers fail with `low disk space on /data`:**
  - Check **Settings -> Storage & Download** to view live volume usage, delete individual local MP4 files with **Delete MP4**, switch **MP4 retention** to `Delete after YouTube upload` or `Delete after N days`, or adjust **Min free disk guard (GB)** (default `5`).
- **Missing HLS segments on Svila:**
  - Failed transfers retain partial `.ts` segments on disk. Click **Retry** to re-fetch missing chunks or **Skip missing parts** to assemble the rest into an MP4.
