package database

// Additive, idempotent schema. Source decisions and planning intents outlive
// queue/timeline retention and local entry removal.
const watchlistSchemaSQL = `
CREATE TABLE IF NOT EXISTS watchlist_works (
 id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 media_type TEXT NOT NULL, library_entry_id TEXT NOT NULL DEFAULT '',
 suppressed INTEGER NOT NULL DEFAULT 0, has_playback INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_watchlist_work_library ON watchlist_works(user_id,library_entry_id);
CREATE TABLE IF NOT EXISTS watchlist_identities (
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 media_type TEXT NOT NULL, provider TEXT NOT NULL, catalog_id TEXT NOT NULL,
 work_id TEXT NOT NULL REFERENCES watchlist_works(id),
 PRIMARY KEY(user_id,media_type,provider,catalog_id)
);
CREATE TABLE IF NOT EXISTS watchlist_origins (
 id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 scope_key TEXT NOT NULL, provider TEXT NOT NULL, connection_id TEXT NOT NULL,
 profile_id TEXT NOT NULL, source_entry_id TEXT NOT NULL, source_item_id TEXT NOT NULL DEFAULT '',
 work_id TEXT NOT NULL DEFAULT '', decision TEXT NOT NULL DEFAULT '',
 review_id TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL DEFAULT '{}',
 import_entry TEXT NOT NULL DEFAULT '{}', approved_entry TEXT NOT NULL DEFAULT '', diagnostic TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 UNIQUE(scope_key,source_entry_id)
);
CREATE INDEX IF NOT EXISTS idx_watchlist_origin_work ON watchlist_origins(work_id);
CREATE TABLE IF NOT EXISTS watchlist_rejections (
 scope_key TEXT NOT NULL, media_type TEXT NOT NULL, provider TEXT NOT NULL,
 catalog_id TEXT NOT NULL, PRIMARY KEY(scope_key,media_type,provider,catalog_id)
);
CREATE TABLE IF NOT EXISTS watchlist_intents (
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 tracker TEXT NOT NULL, media_type TEXT NOT NULL, target_id TEXT NOT NULL,
 work_id TEXT NOT NULL REFERENCES watchlist_works(id), event_id TEXT NOT NULL,
 PRIMARY KEY(user_id,tracker,media_type,target_id)
);
CREATE INDEX IF NOT EXISTS idx_watchlist_intent_work ON watchlist_intents(work_id);
CREATE INDEX IF NOT EXISTS idx_watchlist_intent_event ON watchlist_intents(event_id);
CREATE TABLE IF NOT EXISTS watchlist_scans (
 scope_key TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 fingerprint TEXT NOT NULL, cursor TEXT NOT NULL DEFAULT '', generation TEXT NOT NULL,
 lease TEXT NOT NULL DEFAULT '', lease_until INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS watchlist_scan_cursors (
 scope_key TEXT NOT NULL REFERENCES watchlist_scans(scope_key) ON DELETE CASCADE,
 generation TEXT NOT NULL, cursor_hash TEXT NOT NULL,
 PRIMARY KEY(scope_key,generation,cursor_hash)
);
-- A removed local entry is a user decision. Keep typed aliases as tombstones.
CREATE TRIGGER IF NOT EXISTS watchlist_local_removal AFTER DELETE ON library_entries
BEGIN
 UPDATE watchlist_works SET suppressed=1 WHERE user_id=OLD.user_id AND library_entry_id=OLD.id;
END;
`
