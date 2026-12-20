# Dango — Universal Media Sync Daemon

[![Go Version](https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat&logo=go)](https://golang.org)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![CGO Free](https://img.shields.io/badge/CGO-Disabled%20(Pure%20Go)-green)](#build-and-run-locally)

**Dango** is a pure Go (`CGO_ENABLED=0`) sync daemon for watch history, reading progress, ratings, and watchlists across local media servers (**Plex**, **Jellyfin**, and **Silo**) or external clients and trackers (**AniList**, **MyAnimeList**, **Trakt.tv**, and **Simkl**).

It uses a transactional outbox engine, reversible `Undo` snapshots, an embedded web UI with zero Node.js runtime dependencies, and three SQLite WAL stores (`dango.db`, `mappings.db`, and `catalog_cache.db`).

---

## Key Features

- **Media Sources**:
  - **Plex Media Server**: OAuth PIN flow, local/remote discovery, per-library routing, webhooks, Poll/Full Scan, ratings, and watchlists.
  - **Jellyfin**: API key + selected profile, webhooks, Poll/Full Scan, personal ratings, and poster proxy. *(Favorites watchlist sync is intentionally disabled.)*
  - **Silo**: Native API v2 integration, Poll/Full Scan, per-library routing, posters, and opt-in watchlists.
  - **Scrobble API**: `POST /api/v1/scrobble` (and legacy `/api/v1/scrobble/reading`) authenticated with Personal API Tokens (`dango_tok_...`).
- **Supported Trackers**:
  - **AniList** (Anime, Manga, and Light Novels — `Client ID` + `Client Secret`)
  - **MyAnimeList** (Anime, Manga, and Light Novels — OAuth PKCE with `Client ID` only, `App Type: other`)
  - **Trakt.tv** (TV Series, Movies, Anime, Ratings, Watchlists, Undo — OAuth PKCE with `Client ID` only)
  - **Simkl** (Anime, TV Series, Movies, Ratings, Watchlists, Undo — OAuth PKCE with `Client ID` only)
- **Reliable, Idempotent Sync Engine**:
  - Persistent outbox queue with exponential backoff, Dead-Letter Queue (DLQ), and Review Queue for ambiguous mappings.
  - Local library state (`library_entries`) advances **only after real confirmation** from at least one tracker (never optimistically on `202 Accepted`).
  - Anti-duplicate Trakt conflict handling and safe repeat-date rules for rewatches and rereads.
- **Overrides & AniBridge v3 JSON**:
  - Strict resolution priority: **Personal Overrides → Community Mappings (`mappings.db`) → Automatic Match Cache**.
  - Hybrid Simple/Advanced editor supporting multi-block ranges, `skip`/`ignore` rules, ratios (`|`), and AniBridge v3 JSON import/export.
- **Operations & Web UI**:
  - **Database Backups** (`Settings → System & Security`): consistent SQLite WAL snapshots via `VACUUM INTO` with SHA-256 verification and automatic `pre-restore` safety backups.
  - **Live Logs via SSE** (`GET /api/v1/logs/stream`): real-time log streaming in the **Logs** tab.
  - **Update Checker** (`Settings → About`): cached release check against GitHub Releases.
  - **Per-User Preferences**: theme and UI language (`en`, `es`, `ca`) stored per account in SQLite.
  - **Subpath Reverse Proxy Support**: `DANGO_BASE_PATH` (or `-base-path`) for serving under a URL prefix such as `/dango`.
- **Efficient SQLite WAL Storage**:
  - **`dango.db`**: Users, SHA-256 API tokens, AES-256-GCM encrypted OAuth credentials, library entries, outbox, undo snapshots, and overrides.
  - **`mappings.db`**: Streaming disk-backed index built from community mapping JSON datasets without loading entire datasets into RAM.
  - **`catalog_cache.db`**: Shared catalog metadata cache (30 days for finished works, 6 hours for releasing/active works) and cached poster blobs, preserved across `mappings.db` rebuilds.
- **Security Boundary for API Tokens**:
  - In production (`DANGO_DEV_MODE=false`), Personal API Tokens may only send scrobbles/webhooks and perform allowed reads. Configuration, routing, overrides, backups, and account mutations require an authenticated web session.

---

## Docker Deployment

Copy `.env.example` to `.env` and set a strong, stable `DANGO_SECRET_KEY`:

```yaml
services:
  dango:
    image: ghcr.io/dango-service/dango:latest
    container_name: dango
    restart: unless-stopped
    ports:
      - "8787:8787"
    environment:
      - DANGO_PORT=8787
      - DANGO_DB_PATH=/data/dango.db
      - DANGO_DATA_DIR=/data
      - DANGO_SECRET_KEY=${DANGO_SECRET_KEY:?Set DANGO_SECRET_KEY in .env}
      - DANGO_DEV_MODE=false
      - DANGO_DEBUG=false
    volumes:
      - dango-data:/data

volumes:
  dango-data:
    driver: local
```

> [!IMPORTANT]
> Always keep the same `DANGO_SECRET_KEY` while reusing `/data`. Changing it without re-encrypting prevents decrypting stored OAuth credentials.

---

## Build and Run Locally

Requirements: **Go 1.26+** (no C dependencies / CGO).

```bash
CGO_ENABLED=0 go build -mod=vendor -trimpath -ldflags="-s -w" -o dango ./cmd/dango
./dango -port 8787 -data ./data -db ./data/dango.db
```

### Flags and Environment Variables

| Flag | Environment Variable | Default | Description |
| :--- | :--- | :--- | :--- |
| `-port` | `DANGO_PORT` | `8787` | HTTP server port |
| `-data` | `DANGO_DATA_DIR` | `./data` | Root data directory (`mappings.db`, `catalog_cache.db`, `backups/`) |
| `-db` | `DANGO_DB_PATH` | `./dango.db` | Path to main SQLite database |
| `-secret-key` | `DANGO_SECRET_KEY` | `dango-default-...` | Passphrase for AES-256-GCM encryption at rest |
| `-base-path` | `DANGO_BASE_PATH` | `""` | Optional URL subpath prefix for reverse proxies (e.g. `/dango`) |
| `-dev-mode` | `DANGO_DEV_MODE` | `false` | Allow Personal API Tokens to modify settings (development only) |
| `-debug` | `DANGO_DEBUG` | `false` | Enable verbose debug logging |

---

## Testing and Verification

```bash
go test -mod=vendor -count=1 ./...
go vet -mod=vendor ./...
```

---

## License

Licensed under the [MIT](LICENSE) license.
