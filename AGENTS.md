# AGENTS.md — Strict Guidelines for AI Agents and Contributors

This repository contains **Dango (`v0.1.0`)**, a pure Go (`CGO_ENABLED=0`) daemon that synchronizes watch history, reading progress, ratings, and watchlists between local sources (**Plex**, **Jellyfin**, **Silo**, **Webhooks / Scrobble API**) and trackers (**AniList**, **MyAnimeList**, **Trakt**, **Simkl**).

Before editing code or answering questions about this project, follow **all** rules in this document.

---

## 1. Storage Architecture (Three SQLite WAL Databases)

Databases live under `DANGO_DATA_DIR` / `DANGO_DB_PATH` and use `modernc.org/sqlite`:

1. **`dango.db` (`internal/database`)**: Users, SHA-256 API tokens (`user_tokens`), AES-256-GCM encrypted OAuth credentials (`tracker_auths`, `user_connections`), user settings/rules (`user_sync_settings`, `user_settings`), sync routing, local library (`library_entries`), transactional outbox (`sync_outbox`), reversible snapshots (`sync_undo_snapshots`), cursors/plans (`sync_playback_plans`, `sync_playback_cursors`), manual reviews, overrides, automatic match cache, and cached poster blobs.
2. **`mappings.db` (`internal/mappings/sqlite_store.go`)**: Streaming-built SQLite index generated from downloaded JSON files in `data/mappings/` (never keeping the entire multi-MB JSON in RAM).
   - **Never** load full mapping dictionaries into RAM or introduce unvalidated unofficial datasets.
   - When no safe season/episode conversion exists or IDs/titles are ambiguous, **route to review (`ErrNeedsReview`) or fail explicitly** — never guess.
3. **`catalog_cache.db` (`internal/catalogcache`)**: Shared SQLite cache of external catalog metadata (episode counts, status `FINISHED`/`RELEASING`, movie/show format, `adult` flag, cross-IDs, and `poster_images` blobs).
   - TTL for `FINISHED` works: 30 days; releasing/active works: 6 hours.
   - Independent from `mappings.db`: rebuilding `mappings.db` never deletes `catalog_cache.db`.

---

## 2. Sync Engine Invariants

Never break these guarantees:

- **Confirmed local library (`library_entries`), never optimistic**:
  - Returning `202 Accepted` on `/api/v1/scrobble` or queuing tasks during a scan (`full`/`poll`) must **not** advance progress or create rows in `library_entries`.
  - `library_entries` updates only after **at least one tracker confirms** the write (`internal/sync/library_confirm.go`, `mal`, `anilist`).
- **Adult privacy policy (`PrivateAdultAnime`, `PrivateAdultReading`)**:
  - When adult privacy is enabled and a work cannot be verified via AniList/catalog identity, or is adult without an allowed route, resolve it as `outbox.ErrSuperseded` (never leak to MAL/Trakt/Simkl or burn 5 retries into DLQ).
- **Episode/chapter bounds**:
  - If a catalog knows `TotalEpisodes` / `TotalChapters` and received progress exceeds it (`ExceedsKnownAnimeTotal`), suppress it (`outbox.ErrSuperseded`). For MAL, refresh the live catalog before suppressing cached counts.
- **Ratings**:
  - `0` or empty score means **delete / clear rating**, never send `0` to a tracker.
  - A `"global"` policy must not block trackers without native policies using `ErrNotSupported`.
- **Watchlists (`plan_anime`, `plan_show`, `plan_movie`)**:
  - Jellyfin Favorites watchlist sync stays disabled by design (`SupportsWatchlist: false`).
  - Enabling `rules.WatchlistSync` inherits dynamic routes without overwriting or destroying the user's `watchlist_policies` table.
  - Trakt and Simkl support planning and Undo for anime, series, and movies.
- **Reversibility and retries (Outbox + Undo)**:
  - No tracker write may lose its `Before`/`After` snapshot or duplicate plays when retrying after a network error.

---

## 3. Security and Development Mode (`DANGO_DEV_MODE`)

- **Personal API Tokens** (`Authorization: Bearer dango_tok_...`, `authKindAPIToken`) are intended for clients/readers/scrobblers (`POST /api/v1/scrobble`, `/api/v1/scrobble/reading`, webhooks, and allowed reads).
- In **production** (`DANGO_DEV_MODE=false`, default), API tokens are **forbidden (`403 Forbidden`)** from modifying sync settings, rules, routing, connections, integrations, backups, or rating/watchlist policies. Only an authenticated web session (`authKindSession`) may change configuration.
- Development mode (`DANGO_DEV_MODE=true` or `-dev-mode`) relaxes this restriction strictly for controlled test environments. Never enable it by default in `Dockerfile`, `docker-compose.yml`, or `.env.example`.

---

## 4. Code and Test Conventions

- **Vendored dependencies**: Always use `-mod=vendor`.
- **No real network calls in tests**: Every suite under `internal/` must use `httptest.Server` and temp databases (`t.TempDir()`).
- **Before finishing any change**:
  1. Run the full suite uncached: `go test -mod=vendor -count=1 ./...`
  2. Verify static build: `go build -mod=vendor -o /dev/null ./cmd/dango` (on Windows `-o NUL` or a temp file removed afterward).
  3. Do not leave `.db` files, binaries, or temp scripts in the repository root.
- **Public API documentation**: Maintained outside this repository in a separate site; do not embed long end-user endpoint guides or `WEBHOOKS.md` here.
