package database

// SchemaSQL contains the complete DDL relational schema for SQLite.
const SchemaSQL = `
-- 1. System Users
CREATE TABLE IF NOT EXISTS users (
    id            TEXT PRIMARY KEY,
    username      TEXT UNIQUE NOT NULL,
    display_name  TEXT NOT NULL,
    password_hash TEXT,
    role          TEXT NOT NULL DEFAULT 'member',
    plex_user     TEXT NOT NULL DEFAULT '',
    enabled       INTEGER NOT NULL DEFAULT 1,
    must_change_password INTEGER NOT NULL DEFAULT 0,
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 2. User Web Sessions
CREATE TABLE IF NOT EXISTS user_sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL,
    expires_at DATETIME NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_expires ON user_sessions(user_id, expires_at);

-- 3. Media Server Connections (Plex, Jellyfin)
CREATE TABLE IF NOT EXISTS user_connections (
    id               TEXT PRIMARY KEY,
    user_id          TEXT NOT NULL,
    server_type      TEXT NOT NULL,
    server_name      TEXT NOT NULL DEFAULT '',
    server_url       TEXT NOT NULL DEFAULT '',
    server_token     TEXT NOT NULL DEFAULT '',
    remote_user_id   TEXT NOT NULL DEFAULT '',
    remote_username  TEXT NOT NULL DEFAULT '',
    webhook_secret   TEXT UNIQUE NOT NULL,
    allowed_libs     TEXT NOT NULL DEFAULT '[]',
    is_active        INTEGER NOT NULL DEFAULT 1,
    created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE,
    UNIQUE(user_id, server_type, remote_user_id)
);

-- 4. Tracker Authorizations (AniList, MAL, Trakt, Simkl)
CREATE TABLE IF NOT EXISTS user_tracker_auth (
    id               TEXT PRIMARY KEY,
    user_id          TEXT NOT NULL,
    tracker          TEXT NOT NULL,
    tracker_username TEXT NOT NULL DEFAULT '',
    access_token     TEXT NOT NULL,
    refresh_token    TEXT,
    client_id        TEXT NOT NULL DEFAULT '',
    client_secret    TEXT NOT NULL DEFAULT '',
    redirect_uri     TEXT NOT NULL DEFAULT '',
    auth_error       TEXT NOT NULL DEFAULT '',
    token_type       TEXT NOT NULL DEFAULT 'Bearer',
    expires_at       DATETIME,
    is_enabled       INTEGER NOT NULL DEFAULT 1,
    sync_anime       INTEGER NOT NULL DEFAULT 1,
    sync_shows       INTEGER NOT NULL DEFAULT 1,
    sync_manga       INTEGER NOT NULL DEFAULT 1,
    created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE,
    UNIQUE(user_id, tracker)
);

-- 5. User Sync Settings
CREATE TABLE IF NOT EXISTS user_sync_settings (
    user_id                 TEXT PRIMARY KEY,
    auto_complete           INTEGER NOT NULL DEFAULT 1,
    auto_rewatch            INTEGER NOT NULL DEFAULT 1,
    auto_resume_abandoned   INTEGER NOT NULL DEFAULT 1,
    allow_rollback          INTEGER NOT NULL DEFAULT 0,
    mirror_series_in_anime  INTEGER NOT NULL DEFAULT 0,
    cache_posters_on_disk   INTEGER NOT NULL DEFAULT 1,
    backfill_previous_episodes INTEGER NOT NULL DEFAULT 0,
    trakt_episode_suggestions INTEGER NOT NULL DEFAULT 0,
    updated_at              DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- 6. Transactional Outbox Queue
CREATE TABLE IF NOT EXISTS sync_outbox (
    id               TEXT PRIMARY KEY,
    idempotency_key  TEXT NOT NULL,
    user_id          TEXT NOT NULL,
    tracker          TEXT NOT NULL,
    media_type       TEXT NOT NULL,
    media_item_id    TEXT NOT NULL,
    target_media_id  TEXT NOT NULL DEFAULT '',
    series_title     TEXT NOT NULL,
    year             INTEGER NOT NULL DEFAULT 0,
    season_number    INTEGER NOT NULL DEFAULT 1,
    episode_number   INTEGER NOT NULL,
    completion_check_required INTEGER NOT NULL DEFAULT 0,
    season_fully_watched      INTEGER NOT NULL DEFAULT 0,
    volume_number    INTEGER,
    status           TEXT NOT NULL DEFAULT 'pending',
    retry_count      INTEGER NOT NULL DEFAULT 0,
    max_retries      INTEGER NOT NULL DEFAULT 5,
    last_error       TEXT,
    next_retry_at    DATETIME,
    created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_outbox_idempotency_active
    ON sync_outbox(idempotency_key, tracker)
    WHERE status <> 'dead';
CREATE INDEX IF NOT EXISTS idx_outbox_process_queue
    ON sync_outbox(status, next_retry_at, created_at);
CREATE INDEX IF NOT EXISTS idx_outbox_user_stats
    ON sync_outbox(user_id, status);
CREATE INDEX IF NOT EXISTS idx_outbox_user_updated
    ON sync_outbox(user_id, updated_at DESC);

-- 6a. Durable timeline history, separate from the prunable worker queue.
CREATE TABLE IF NOT EXISTS sync_timeline (
    id               TEXT PRIMARY KEY,
    idempotency_key  TEXT NOT NULL,
    user_id          TEXT NOT NULL,
    tracker          TEXT NOT NULL,
    media_type       TEXT NOT NULL,
    media_item_id    TEXT NOT NULL,
    target_media_id  TEXT NOT NULL DEFAULT '',
    series_title     TEXT NOT NULL,
    year             INTEGER NOT NULL DEFAULT 0,
    season_number    INTEGER NOT NULL DEFAULT 1,
    episode_number   INTEGER NOT NULL,
    completion_check_required INTEGER NOT NULL DEFAULT 0,
    season_fully_watched      INTEGER NOT NULL DEFAULT 0,
    volume_number    INTEGER,
    status           TEXT NOT NULL,
    retry_count      INTEGER NOT NULL DEFAULT 0,
    max_retries      INTEGER NOT NULL DEFAULT 5,
    last_error       TEXT,
    next_retry_at    DATETIME,
    created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_sync_timeline_user_created
    ON sync_timeline(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_sync_timeline_user_updated
    ON sync_timeline(user_id, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_timeline_anime_sync_source ON sync_timeline(user_id,media_item_id)
    WHERE status='completed' AND tracker IN ('anilist','myanimelist','mal');
CREATE INDEX IF NOT EXISTS idx_timeline_reading_source ON sync_timeline(user_id,tracker,media_type,media_item_id,episode_number);
CREATE TABLE IF NOT EXISTS plex_connection_pins (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    pin_id INTEGER NOT NULL UNIQUE,
    expires_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS reading_snapshot_inputs (
    event_id TEXT PRIMARY KEY,
    input_json TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS reading_sync_boundaries (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tracker TEXT NOT NULL,
    target_media_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    confirmed_at TEXT NOT NULL,
    PRIMARY KEY(user_id,tracker,target_media_id)
);

CREATE TABLE IF NOT EXISTS sync_event_requests (
    event_id   TEXT PRIMARY KEY,
    request_id TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_sync_event_requests_request_id
    ON sync_event_requests(request_id);

CREATE TABLE IF NOT EXISTS scrobble_token_events (
    event_id   TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- The previous tracker progress captured before a successful write.
CREATE TABLE IF NOT EXISTS sync_progress_changes (
    event_id          TEXT PRIMARY KEY,
    previous_progress INTEGER NOT NULL,
    source            TEXT NOT NULL DEFAULT 'tracker',
    recorded_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Provider-specific state written by a successful sync, used for safe Undo.
CREATE TABLE IF NOT EXISTS sync_undo_snapshots (
    event_id        TEXT PRIMARY KEY,
    target_media_id TEXT NOT NULL,
    before_state    TEXT NOT NULL,
    after_state     TEXT NOT NULL,
    undone_at       DATETIME,
    undo_blocked_by TEXT NOT NULL DEFAULT ''
);

-- Explicit Undo must not be replayed by the next poll or full scan.
CREATE TABLE IF NOT EXISTS sync_undo_suppressions (
    user_id TEXT NOT NULL,
    tracker TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    event_id TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(user_id, tracker, idempotency_key)
);

CREATE TABLE IF NOT EXISTS sync_undo_member_suppressions (
    event_id            TEXT NOT NULL,
    user_id             TEXT NOT NULL,
    tracker             TEXT NOT NULL,
    source_connection   TEXT NOT NULL DEFAULT '',
    media_item_id       TEXT NOT NULL,
    season_number       INTEGER NOT NULL,
    episode_number      INTEGER NOT NULL,
    source_key          TEXT NOT NULL DEFAULT '',
    watched_at          TEXT NOT NULL DEFAULT '',
    created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(user_id, tracker, source_connection, media_item_id, season_number, episode_number, source_key, watched_at, event_id)
);
CREATE INDEX IF NOT EXISTS idx_sync_undo_member_event ON sync_undo_member_suppressions(event_id);
CREATE INDEX IF NOT EXISTS idx_sync_undo_member_lookup ON sync_undo_member_suppressions(user_id, tracker, media_item_id, season_number, episode_number);

-- Explicit library edits carry a requested status independent of automatic
-- scrobble completion and may lower progress.
CREATE TABLE IF NOT EXISTS sync_manual_corrections (
    event_id        TEXT PRIMARY KEY,
    correction_group_id TEXT NOT NULL,
    library_entry_id TEXT NOT NULL,
    desired_status  TEXT NOT NULL,
    before_status   TEXT NOT NULL,
    before_progress INTEGER NOT NULL,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Ratings are separate tasks so importing a score never changes progress.
CREATE TABLE IF NOT EXISTS sync_rating_changes (
    event_id          TEXT PRIMARY KEY,
    score             REAL NOT NULL CHECK (score >= 0 AND score <= 10),
    require_completed INTEGER NOT NULL DEFAULT 0,
    library_entry_id  TEXT NOT NULL DEFAULT '',
    correction_group_id TEXT NOT NULL DEFAULT '',
    before_score      REAL,
    created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_manual_corrections_library ON sync_manual_corrections(library_entry_id);
CREATE INDEX IF NOT EXISTS idx_rating_changes_library ON sync_rating_changes(library_entry_id);

-- Rating authority is independent of its numeric value: a manual clear wins too.
CREATE TABLE IF NOT EXISTS library_rating_sources (
    library_entry_id TEXT PRIMARY KEY REFERENCES library_entries(id) ON DELETE CASCADE,
    source TEXT NOT NULL CHECK (source IN ('dango', 'plex', 'jellyfin')),
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS sync_rating_sources (
    event_id TEXT PRIMARY KEY,
    before_source TEXT NOT NULL DEFAULT '',
    after_source TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS sync_rating_matches (
    event_id TEXT PRIMARY KEY
);

-- Display history is separate from the exact, provider-specific Undo scope.
CREATE TABLE IF NOT EXISTS sync_event_states (
    event_id TEXT PRIMARY KEY,
    before_state TEXT NOT NULL,
    after_state TEXT NOT NULL
);


-- IDs supplied together by an authenticated reader, kept for catalog fallback.
CREATE TABLE IF NOT EXISTS sync_playback_observations (
    event_id    TEXT PRIMARY KEY,
    source_key  TEXT NOT NULL,
    watched_at  TEXT,
    historical  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS sync_video_formats (
    event_id TEXT PRIMARY KEY,
    video_format TEXT NOT NULL CHECK(video_format IN ('movie', 'series'))
);

CREATE TABLE IF NOT EXISTS sync_video_occurrences (
    idempotency_key TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    source_work_id TEXT NOT NULL,
    source_year INTEGER NOT NULL DEFAULT 0,
    received_at TEXT NOT NULL,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Exact per-episode source evidence for historical season imports.
CREATE TABLE IF NOT EXISTS sync_history_batches (
    event_id TEXT PRIMARY KEY,
    episodes TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS source_playback_occurrences (
    source_key TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    connection_id TEXT NOT NULL,
    item_id TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '',
    watched_at TEXT NOT NULL,
    completed_at INTEGER,
    last_seen_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_source_playback_identity
    ON source_playback_occurrences(user_id, connection_id, item_id, completed_at, session_id);

CREATE TABLE IF NOT EXISTS sync_playback_plans (
    event_id    TEXT PRIMARY KEY,
    user_id     TEXT NOT NULL,
    tracker     TEXT NOT NULL,
    target_id   TEXT NOT NULL,
    source_key  TEXT NOT NULL DEFAULT '',
    watched_at  TEXT,
    plan_json   TEXT NOT NULL,
    applied     INTEGER NOT NULL DEFAULT 0,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_playback_plan_target ON sync_playback_plans(user_id, tracker, target_id);

CREATE TABLE IF NOT EXISTS sync_playback_cursors (
    user_id    TEXT NOT NULL,
    tracker    TEXT NOT NULL,
    target_id  TEXT NOT NULL,
    event_id   TEXT NOT NULL,
    source_key TEXT NOT NULL,
    watched_at TEXT,
    PRIMARY KEY(user_id, tracker, target_id)
);

-- IDs supplied together by an authenticated reader, kept for catalog fallback.
CREATE TABLE IF NOT EXISTS reading_id_pairs (
    user_id     TEXT NOT NULL,
    anilist_id  INTEGER NOT NULL,
    mal_id      INTEGER NOT NULL,
    PRIMARY KEY(user_id, anilist_id),
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Only catalog-confirmed links are reusable. Legacy reader assertions remain isolated.
CREATE TABLE IF NOT EXISTS verified_reading_links (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    format_class TEXT NOT NULL,
    anilist_id INTEGER NOT NULL,
    mal_id INTEGER NOT NULL,
    PRIMARY KEY(user_id, format_class, anilist_id)
);

-- Per-user novel catalog identity checks. Missing results expire so new
-- catalog listings can be discovered without searching on every chapter.
CREATE TABLE IF NOT EXISTS novel_catalog_lookups (
    user_id     TEXT NOT NULL,
    source_key  TEXT NOT NULL,
    tracker     TEXT NOT NULL,
    target_id   TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL,
    checked_at  DATETIME NOT NULL,
    PRIMARY KEY(user_id, source_key, tracker),
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- 7. Media Library Entries
CREATE TABLE IF NOT EXISTS anime_series_sources (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_id TEXT NOT NULL,
    PRIMARY KEY (user_id, source_id)
);

CREATE TABLE IF NOT EXISTS library_source_titles (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_id TEXT NOT NULL,
    video_format TEXT NOT NULL CHECK (video_format IN ('movie','series')),
    title TEXT NOT NULL,
    original_title TEXT NOT NULL,
    mal_id INTEGER,
    anilist_id INTEGER,
    PRIMARY KEY (user_id,source_id,video_format)
);

CREATE TABLE IF NOT EXISTS library_entries (
    id                TEXT PRIMARY KEY,
    user_id           TEXT NOT NULL,
    media_type        TEXT NOT NULL,
    title             TEXT NOT NULL,
    original_title    TEXT NOT NULL DEFAULT '',
    year              INTEGER,
    poster_url        TEXT NOT NULL DEFAULT '',
    poster_local_path TEXT NOT NULL DEFAULT '',
    total_episodes    INTEGER NOT NULL DEFAULT 0,
    total_volumes     INTEGER,
    progress          INTEGER NOT NULL DEFAULT 0,
    status            TEXT NOT NULL DEFAULT 'CURRENT',
    score             REAL CHECK (score >= 0 AND score <= 10),
    started_at        TEXT,
    finished_at       TEXT,
    repeats           INTEGER NOT NULL DEFAULT 0 CHECK (repeats >= 0),
    rewatching        INTEGER NOT NULL DEFAULT 0,
    tvdb_id           TEXT,
    tmdb_id           TEXT,
    imdb_id           TEXT,
    anilist_id        INTEGER,
    mal_id            INTEGER,
    kitsu_id          INTEGER, -- legacy column retained for existing SQLite databases
    last_watched_at   DATETIME,
    created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_library_user_type ON library_entries(user_id, media_type);
CREATE INDEX IF NOT EXISTS idx_library_user_status ON library_entries(user_id, status);
CREATE INDEX IF NOT EXISTS idx_library_user_watched ON library_entries(user_id, last_watched_at);
CREATE INDEX IF NOT EXISTS idx_anime_library_mal ON library_entries(mal_id,user_id) WHERE media_type='anime';
CREATE INDEX IF NOT EXISTS idx_anime_library_anilist ON library_entries(anilist_id,user_id) WHERE media_type='anime';
CREATE INDEX IF NOT EXISTS idx_anime_library_tvdb ON library_entries(tvdb_id,user_id) WHERE media_type='anime';

-- Rating scope is the native tracker entry, independently of episode mappings.
CREATE TABLE IF NOT EXISTS rating_policy_settings (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    scope TEXT NOT NULL,
    scope_key TEXT NOT NULL DEFAULT '',
    policy TEXT NOT NULL,
    PRIMARY KEY(user_id,scope,scope_key)
);
CREATE TABLE IF NOT EXISTS rating_groups (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tracker TEXT NOT NULL,
    media_type TEXT NOT NULL,
    target_id TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    manual_score REAL CHECK(manual_score>=0 AND manual_score<=10),
    selected_library_id TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL DEFAULT 0,
    remote_score REAL,
    UNIQUE(user_id,tracker,media_type,target_id)
);
CREATE TABLE IF NOT EXISTS rating_group_members (
    group_id TEXT NOT NULL REFERENCES rating_groups(id) ON DELETE CASCADE,
    library_id TEXT NOT NULL REFERENCES library_entries(id) ON DELETE CASCADE,
    weight REAL NOT NULL DEFAULT 1 CHECK(weight>0),
    explicit INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(group_id,library_id)
);
CREATE TABLE IF NOT EXISTS rating_explicit_edits (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    library_id TEXT NOT NULL REFERENCES library_entries(id) ON DELETE CASCADE,
    edit_key TEXT NOT NULL,
    score REAL NOT NULL CHECK(score>=0 AND score<=10),
    UNIQUE(user_id,edit_key)
);
CREATE INDEX IF NOT EXISTS idx_rating_edits_member ON rating_explicit_edits(user_id,library_id,seq);
CREATE TABLE IF NOT EXISTS rating_group_decisions (
    group_id TEXT NOT NULL REFERENCES rating_groups(id) ON DELETE CASCADE,
    fingerprint TEXT NOT NULL,
    score REAL NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(group_id,fingerprint)
);
CREATE TABLE IF NOT EXISTS rating_policy_events (
    event_id TEXT PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES rating_groups(id) ON DELETE CASCADE,
    fingerprint TEXT NOT NULL,
    requested REAL NOT NULL,
    desired REAL NOT NULL,
    remote REAL,
    state TEXT NOT NULL DEFAULT 'pending',
    reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_rating_policy_reviews ON rating_policy_events(state,group_id);
CREATE TABLE IF NOT EXISTS rating_local_parts (
    library_id TEXT PRIMARY KEY REFERENCES library_entries(id) ON DELETE CASCADE
);

-- 8. Global System Settings
CREATE TABLE IF NOT EXISTS system_settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 9. User Manual Overrides
CREATE TABLE IF NOT EXISTS user_overrides (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL,
    source_provider TEXT NOT NULL,
    source_id       TEXT NOT NULL,
    source_scope    TEXT NOT NULL DEFAULT '',
    target_provider TEXT NOT NULL,
    target_id       TEXT NOT NULL,
    action          TEXT NOT NULL DEFAULT 'map',
    src_start       INTEGER NOT NULL DEFAULT 1,
    src_end         INTEGER NOT NULL DEFAULT 2147483647,
    target_range    TEXT NOT NULL DEFAULT '1-',
    blocks_json     TEXT NOT NULL DEFAULT '',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_overrides_lookup ON user_overrides(user_id, source_provider, source_id);

-- 9b. Cached Automatic Match Identities (kept separate from Personal Overrides)
CREATE TABLE IF NOT EXISTS automatic_identity_cache (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL,
    source_provider TEXT NOT NULL,
    source_id       TEXT NOT NULL,
    media_type      TEXT NOT NULL DEFAULT '',
    source_season   INTEGER NOT NULL DEFAULT -1,
    target_provider TEXT NOT NULL,
    target_id       TEXT NOT NULL,
    src_start       INTEGER NOT NULL DEFAULT 1,
    src_end         INTEGER NOT NULL DEFAULT 2147483647,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_auto_identity_lookup ON automatic_identity_cache(user_id, source_provider, source_id, target_provider);

-- 10. Review Queue for Ambiguous Matches
CREATE TABLE IF NOT EXISTS user_reviews (
    id                    TEXT PRIMARY KEY,
    user_id               TEXT NOT NULL,
    series_title          TEXT NOT NULL,
    source_provider       TEXT NOT NULL,
    source_id             TEXT NOT NULL,
    source_scope          TEXT NOT NULL DEFAULT '',
    season                INTEGER NOT NULL DEFAULT 1,
    episode               INTEGER NOT NULL DEFAULT 1,
    target_provider       TEXT NOT NULL,
    target_id             TEXT NOT NULL,
    candidate_target_id   TEXT NOT NULL DEFAULT '',
    target_title          TEXT NOT NULL DEFAULT '',
    candidate_title       TEXT NOT NULL DEFAULT '',
    candidate_year        INTEGER NOT NULL DEFAULT 0,
    proposed_src_range    TEXT NOT NULL DEFAULT '1-',
    proposed_target_range TEXT NOT NULL DEFAULT '1-',
    target_range          TEXT NOT NULL DEFAULT '1-',
    confidence            REAL NOT NULL DEFAULT 0.0,
    status                TEXT NOT NULL DEFAULT 'pending',
    created_at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_reviews_user_status ON user_reviews(user_id, status);

-- Approved decisions awaiting durable resumption into the synchronization outbox.
CREATE TABLE IF NOT EXISTS sync_review_resumptions (
    review_id TEXT PRIMARY KEY REFERENCES user_reviews(id) ON DELETE CASCADE,
    next_attempt_at TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 11. User API Tokens (Manga / Reading / Webhook Scripts)
CREATE TABLE IF NOT EXISTS user_tokens (
    token_hash   TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL,
    name         TEXT NOT NULL DEFAULT 'Default Token',
    token_prefix TEXT NOT NULL,
    last_used_at DATETIME,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON user_tokens(user_id);

CREATE TABLE IF NOT EXISTS user_token_pins (
    pin_hash   TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    expires_at DATETIME NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_token_pins_user ON user_token_pins(user_id);
CREATE INDEX IF NOT EXISTS idx_token_pins_expires ON user_token_pins(expires_at);

-- Catalog episode totals are shared between users and survive daemon rebuilds.
CREATE TABLE IF NOT EXISTS catalog_episode_counts (
    provider TEXT NOT NULL,
    media_id TEXT NOT NULL,
    total_episodes INTEGER NOT NULL DEFAULT 0,
    release_status TEXT NOT NULL DEFAULT '',
    checked_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(provider, media_id)
);

-- Persistent poster bytes. Metadata refreshes do not invalidate the image key.
CREATE TABLE IF NOT EXISTS poster_images (
    cache_key TEXT PRIMARY KEY,
    content_type TEXT NOT NULL,
    image_data BLOB NOT NULL,
    last_used_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_poster_images_last_used ON poster_images(last_used_at);
`
