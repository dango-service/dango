package database_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
)

func TestOldMemberSuppressionSchemaMigrationAndSecondStart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migration.db")

	// 1. Create a database with the v1 member suppressions table (without source_connection)
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	const v1Schema = `
CREATE TABLE sync_undo_member_suppressions (
    event_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    tracker TEXT NOT NULL,
    media_item_id TEXT NOT NULL,
    season_number INTEGER NOT NULL,
    episode_number INTEGER NOT NULL,
    source_key TEXT NOT NULL DEFAULT '',
    watched_at TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(user_id, tracker, media_item_id, season_number, episode_number, source_key, watched_at, event_id)
);
CREATE TABLE sync_playback_observations (
    event_id TEXT PRIMARY KEY,
    source_key TEXT NOT NULL,
    watched_at TEXT,
    historical INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := old.Exec(v1Schema); err != nil {
		t.Fatal(err)
	}

	// Insert row 1: with explicit source_key
	if _, err := old.Exec(`INSERT INTO sync_undo_member_suppressions
		(event_id, user_id, tracker, media_item_id, season_number, episode_number, source_key, watched_at)
		VALUES ('ev-1', 'u-1', 'trakt', 'tvdb:100', 2, 1, 'plex:conn-a:ep1:occurrence', '2026-11-20T10:01:00Z')`); err != nil {
		t.Fatal(err)
	}

	// Insert row 2: legacy row with empty source_key, but observation has parent source_key
	if _, err := old.Exec(`INSERT INTO sync_playback_observations (event_id, source_key, watched_at)
		VALUES ('ev-2', 'plex:conn-b:ep3:same-occurrence', '2026-11-20T10:03:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO sync_undo_member_suppressions
		(event_id, user_id, tracker, media_item_id, season_number, episode_number, source_key, watched_at)
		VALUES ('ev-2', 'u-1', 'trakt', 'tvdb:100', 2, 2, '', '2026-11-20T10:02:00Z')`); err != nil {
		t.Fatal(err)
	}

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Open with current database.Open (triggers migration)
	db1, err := database.Open(path)
	if err != nil {
		t.Fatalf("database.Open failed on old schema: %v", err)
	}

	// Verify row 1: source_key matched with matching watched_at
	t1, _ := time.Parse(time.RFC3339, "2026-11-20T10:01:00Z")
	suppressed, err := db1.IsHistoryMemberSuppressed(ctx, "u-1", "trakt", "tvdb:100", 2, 1, "plex:conn-a:ep1:occurrence", &t1)
	if err != nil {
		db1.Close()
		t.Fatalf("query failed on migrated schema: %v", err)
	}
	if !suppressed {
		db1.Close()
		t.Fatal("expected row 1 to be suppressed")
	}

	// Verify row 1 connection isolation: different connection must NOT match
	diffConnSuppressed, err := db1.IsHistoryMemberSuppressed(ctx, "u-1", "trakt", "tvdb:100", 2, 1, "plex:conn-other:ep1:occurrence", &t1)
	if err != nil {
		db1.Close()
		t.Fatal(err)
	}
	if diffConnSuppressed {
		db1.Close()
		t.Fatal("suppression unexpectedly matched different connection")
	}

	// Verify row 2: empty source_key, recovered connection from playback observation
	// Same connection conn-b matches with exact date
	t2, _ := time.Parse(time.RFC3339, "2026-11-20T10:02:00Z")
	row2Suppressed, err := db1.IsHistoryMemberSuppressed(ctx, "u-1", "trakt", "tvdb:100", 2, 2, "plex:conn-b:ep2:new-scan", &t2)
	if err != nil {
		t.Fatal(err)
	}
	if !row2Suppressed {
		t.Fatal("expected row 2 to be suppressed via recovered connection")
	}

	var count int
	if err := db1.SQLDB().QueryRow(`SELECT count(*) FROM sync_undo_member_suppressions WHERE event_id = 'ev-2' AND source_connection = 'plex:conn-b'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected row 2 to have source_connection 'plex:conn-b', count=%d, err=%v", count, err)
	}

	// Close db1
	if err := db1.Close(); err != nil {
		t.Fatal(err)
	}

	// 3. Second start on the already-migrated database: must succeed idempotently
	db2, err := database.Open(path)
	if err != nil {
		t.Fatalf("second startup failed on migrated database: %v", err)
	}
	defer db2.Close()

	// Verify rows are still intact after second startup
	var total int
	if err := db2.SQLDB().QueryRow(`SELECT count(*) FROM sync_undo_member_suppressions`).Scan(&total); err != nil || total != 2 {
		t.Fatalf("expected 2 suppression rows after second startup, got %d, err=%v", total, err)
	}

	// 4. Open clean database: must succeed
	cleanPath := filepath.Join(t.TempDir(), "clean.db")
	cleanDB, err := database.Open(cleanPath)
	if err != nil {
		t.Fatalf("clean database.Open failed: %v", err)
	}
	defer cleanDB.Close()

	// Verify clean DB has source_connection column
	var cleanColCount int
	if err := cleanDB.SQLDB().QueryRow(`SELECT count(*) FROM pragma_table_info('sync_undo_member_suppressions') WHERE name='source_connection'`).Scan(&cleanColCount); err != nil || cleanColCount != 1 {
		t.Fatalf("clean DB missing source_connection column: %v", err)
	}
}

func TestRepairLegacyParentKeyFallbackInV2SchemaAndIdempotency(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "repair_v2.db")

	dbInit, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	// Set up event in timeline, observations, history_batches, and undo_suppressions
	// Event 1: batch S2E1-3, parent is E3 (2, 3), parent observation key "plex:conn-a:ep3:occ"
	_, err = dbInit.SQLDB().Exec(`
INSERT INTO users (id, username, display_name) VALUES ('u-1', 'testuser', 'Test');
INSERT INTO sync_timeline (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status)
VALUES ('ev-batch-1', 'key-1', 'u-1', 'trakt', 'show', 'tvdb:100', 'trakt:40', 'Test', 2, 3, 'undone');
INSERT INTO sync_undo_suppressions (user_id, tracker, idempotency_key, event_id)
VALUES ('u-1', 'trakt', 'key-1', 'ev-batch-1');
INSERT INTO sync_playback_observations (event_id, source_key, watched_at, historical)
VALUES ('ev-batch-1', 'plex:conn-a:ep3:occ', '2026-11-20T10:03:00Z', 1);
INSERT INTO sync_history_batches (event_id, episodes)
VALUES ('ev-batch-1', '[{"season":2,"number":1},{"season":2,"number":2},{"season":2,"number":3}]');

-- Simulate erroneous v1 fallback rows already residing in v2 table:
INSERT INTO sync_undo_member_suppressions (event_id, user_id, tracker, source_connection, media_item_id, season_number, episode_number, source_key, watched_at)
VALUES ('ev-batch-1', 'u-1', 'trakt', 'plex:conn-a', 'tvdb:100', 2, 1, 'plex:conn-a:ep3:occ', 'undated'),
       ('ev-batch-1', 'u-1', 'trakt', 'plex:conn-a', 'tvdb:100', 2, 2, 'plex:conn-a:ep3:occ', 'undated'),
       ('ev-batch-1', 'u-1', 'trakt', 'plex:conn-a', 'tvdb:100', 2, 3, 'plex:conn-a:ep3:occ', 'undated');

-- Event 2: valid modern batch where member has its OWN legitimate key (not parent's key)
INSERT INTO sync_timeline (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status)
VALUES ('ev-batch-2', 'key-2', 'u-1', 'trakt', 'show', 'tvdb:200', 'trakt:50', 'Test2', 1, 2, 'undone');
INSERT INTO sync_undo_suppressions (user_id, tracker, idempotency_key, event_id)
VALUES ('u-1', 'trakt', 'key-2', 'ev-batch-2');
INSERT INTO sync_playback_observations (event_id, source_key, watched_at, historical)
VALUES ('ev-batch-2', 'plex:conn-a:parent-ep2', '2026-11-20T10:02:00Z', 1);
INSERT INTO sync_history_batches (event_id, episodes)
VALUES ('ev-batch-2', '[{"season":1,"number":1,"source_key":"plex:conn-a:member-ep1"},{"season":1,"number":2,"source_key":"plex:conn-a:parent-ep2"}]');
INSERT INTO sync_undo_member_suppressions (event_id, user_id, tracker, source_connection, media_item_id, season_number, episode_number, source_key, watched_at)
VALUES ('ev-batch-2', 'u-1', 'trakt', 'plex:conn-a', 'tvdb:200', 1, 1, 'plex:conn-a:member-ep1', 'undated'),
       ('ev-batch-2', 'u-1', 'trakt', 'plex:conn-a', 'tvdb:200', 1, 2, 'plex:conn-a:parent-ep2', 'undated');
`)
	if err != nil {
		dbInit.Close()
		t.Fatal(err)
	}
	if err := dbInit.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Open database: triggers repairLegacyParentKeyFallback on existing v2 table
	reopenedDB, err := database.Open(path)
	if err != nil {
		t.Fatalf("database.Open failed on v2 table needing repair: %v", err)
	}

	// Verify E1 and E2 of Event 1 were repaired to source_key = ""
	var sKey1, sKey2, sKey3 string
	if err := reopenedDB.SQLDB().QueryRow(`SELECT source_key FROM sync_undo_member_suppressions WHERE event_id='ev-batch-1' AND season_number=2 AND episode_number=1`).Scan(&sKey1); err != nil {
		reopenedDB.Close()
		t.Fatal(err)
	}
	if sKey1 != "" {
		reopenedDB.Close()
		t.Fatalf("expected E1 source_key to be empty (repaired), got %q", sKey1)
	}
	if err := reopenedDB.SQLDB().QueryRow(`SELECT source_key FROM sync_undo_member_suppressions WHERE event_id='ev-batch-1' AND season_number=2 AND episode_number=2`).Scan(&sKey2); err != nil {
		reopenedDB.Close()
		t.Fatal(err)
	}
	if sKey2 != "" {
		reopenedDB.Close()
		t.Fatalf("expected E2 source_key to be empty (repaired), got %q", sKey2)
	}
	if err := reopenedDB.SQLDB().QueryRow(`SELECT source_key FROM sync_undo_member_suppressions WHERE event_id='ev-batch-1' AND season_number=2 AND episode_number=3`).Scan(&sKey3); err != nil {
		reopenedDB.Close()
		t.Fatal(err)
	}
	if sKey3 != "plex:conn-a:ep3:occ" {
		reopenedDB.Close()
		t.Fatalf("expected E3 parent source_key to be preserved, got %q", sKey3)
	}

	// Verify Event 2 valid keys were completely preserved
	var validKey1, validKey2 string
	if err := reopenedDB.SQLDB().QueryRow(`SELECT source_key FROM sync_undo_member_suppressions WHERE event_id='ev-batch-2' AND season_number=1 AND episode_number=1`).Scan(&validKey1); err != nil {
		reopenedDB.Close()
		t.Fatal(err)
	}
	if validKey1 != "plex:conn-a:member-ep1" {
		reopenedDB.Close()
		t.Fatalf("expected valid member key to be preserved, got %q", validKey1)
	}
	if err := reopenedDB.SQLDB().QueryRow(`SELECT source_key FROM sync_undo_member_suppressions WHERE event_id='ev-batch-2' AND season_number=1 AND episode_number=2`).Scan(&validKey2); err != nil {
		reopenedDB.Close()
		t.Fatal(err)
	}
	if validKey2 != "plex:conn-a:parent-ep2" {
		reopenedDB.Close()
		t.Fatalf("expected valid parent key to be preserved, got %q", validKey2)
	}

	// Verify IsHistoryMemberSuppressed matches E1 with any conn-a sourceKey
	suppressed, err := reopenedDB.IsHistoryMemberSuppressed(ctx, "u-1", "trakt", "tvdb:100", 2, 1, "plex:conn-a:ep1:actual", nil)
	if err != nil || !suppressed {
		reopenedDB.Close()
		t.Fatalf("repaired E1 must match via connection scope, suppressed=%v err=%v", suppressed, err)
	}

	if err := reopenedDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Second startup: idempotency check
	secondDB, err := database.Open(path)
	if err != nil {
		t.Fatalf("second open failed: %v", err)
	}
	defer secondDB.Close()

	var totalRows int
	if err := secondDB.SQLDB().QueryRow(`SELECT count(*) FROM sync_undo_member_suppressions`).Scan(&totalRows); err != nil || totalRows != 5 {
		t.Fatalf("expected 5 total suppression rows after second startup, got %d, err=%v", totalRows, err)
	}
}
