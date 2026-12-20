package database_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/outbox"
)

func openMigrationFixture(t *testing.T) (*database.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "migration.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`INSERT INTO users(id,username,display_name,role,enabled) VALUES('u','u','User','member',1)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db, path
}

func TestTimestampMigrationRetainsRetryOnEitherMixedDateAndRestart(t *testing.T) {
	const layout = "2006-01-02T15:04:05.000000000Z"
	for _, table := range []string{"sync_outbox", "sync_timeline"} {
		for _, variant := range []string{"legacy_created", "legacy_updated", "legacy_retry", "all_canonical", "null_retry", "empty_retry"} {
			t.Run(table+"/"+variant, func(t *testing.T) {
				db, path := openMigrationFixture(t)
				defer func() { _ = db.Close() }()
				past, retry := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)
				var created, updated, deadline any = past.Format(layout), past.Format(layout), retry.Format(layout)
				expected := sql.NullString{String: retry.Format(layout), Valid: true}
				switch variant {
				case "legacy_created":
					created = past
				case "legacy_updated":
					updated = past
				case "legacy_retry":
					deadline = retry.In(time.FixedZone("CET", 3600))
				case "null_retry":
					created, deadline, expected = past, nil, sql.NullString{}
				case "empty_retry":
					created, deadline, expected = past, "", sql.NullString{Valid: true}
				}
				query := `INSERT INTO ` + table + `(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,episode_number,status,retry_count,created_at,updated_at,next_retry_at)
					VALUES('event','key','u','myanimelist','edit_manga','mal:1','mal:1','Work',30,'pending',1,?,?,?)`
				if _, err := db.SQLDB().Exec(query, created, updated, deadline); err != nil {
					t.Fatal(err)
				}
				for startup := 1; startup <= 2; startup++ {
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					var err error
					db, err = database.Open(path)
					if err != nil {
						t.Fatal(err)
					}
					var retained sql.NullString
					if err := db.SQLDB().QueryRow(`SELECT CAST(next_retry_at AS TEXT) FROM ` + table + ` WHERE id='event'`).Scan(&retained); err != nil {
						t.Fatal(err)
					}
					if retained != expected {
						t.Fatalf("startup=%d retained=%+v want=%+v", startup, retained, expected)
					}
					if table == "sync_outbox" && expected.Valid && expected.String != "" {
						ready, err := outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
						if err != nil || len(ready) != 0 {
							t.Fatalf("future retry became ready: %v %v", ready, err)
						}
					}
				}
			})
		}
	}
}

func seedMigrationCursor(t *testing.T, db *database.DB, user, tracker, target, event, source, watched string) {
	t.Helper()
	var date any
	if watched != "" {
		date = watched
	}
	if _, err := db.SQLDB().Exec(`INSERT OR IGNORE INTO sync_playback_plans(event_id,user_id,tracker,target_id,source_key,watched_at,plan_json,applied)
		VALUES(?,?,?,?,?,?,?,1)`, event, user, tracker, target, source, date, `{"progress":30,"skip":false}`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`INSERT INTO sync_playback_cursors(user_id,tracker,target_id,event_id,source_key,watched_at) VALUES(?,?,?,?,?,?)`, user, tracker, target, event, source, date); err != nil {
		t.Fatal(err)
	}
}

func TestCursorAliasMigrationLatestAmbiguousAndIdempotent(t *testing.T) {
	old, newer := "2026-11-24T12:00:00Z", "2026-11-25T12:00:00Z"
	for _, tc := range []struct {
		name, legacyDate, canonicalDate    string
		sameEvent, onlyAlias, chooseLegacy bool
		rows                               int
	}{
		{name: "alias_newer", legacyDate: newer, canonicalDate: old, chooseLegacy: true, rows: 1},
		{name: "canonical_newer", legacyDate: old, canonicalDate: newer, rows: 1},
		{name: "subsecond_offset", legacyDate: "2026-11-25T13:00:00.000000002+01:00", canonicalDate: "2026-11-25T12:00:00.000000001Z", chooseLegacy: true, rows: 1},
		{name: "equal_dates_distinct_events", legacyDate: newer, canonicalDate: newer, rows: 2},
		{name: "both_unknown", rows: 2},
		{name: "alias_unknown", canonicalDate: newer, rows: 2},
		{name: "canonical_unknown", legacyDate: newer, rows: 2},
		{name: "invalid_date", legacyDate: "unparseable", canonicalDate: newer, rows: 2},
		{name: "same_occurrence", legacyDate: newer, canonicalDate: newer, sameEvent: true, rows: 1},
		{name: "enrich_same_occurrence", legacyDate: newer, sameEvent: true, chooseLegacy: true, rows: 1},
		{name: "only_alias", legacyDate: newer, onlyAlias: true, chooseLegacy: true, rows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, path := openMigrationFixture(t)
			defer func() { _ = db.Close() }()
			legacyEvent, legacySource := "alias-event", "alias-source"
			if tc.sameEvent {
				legacyEvent, legacySource = "canonical-event", "canonical-source"
			}
			if !tc.onlyAlias {
				seedMigrationCursor(t, db, "u", "myanimelist", "manga:mal:1", "canonical-event", "canonical-source", tc.canonicalDate)
			}
			seedMigrationCursor(t, db, "u", " MAL ", "manga:mal:1", legacyEvent, legacySource, tc.legacyDate)
			// Separate user and target must not participate in this collision.
			seedMigrationCursor(t, db, "other-user", "mal", "manga:mal:1", "other-user-event", "other-user-source", old)
			seedMigrationCursor(t, db, "u", "mal", "manga:mal:2", "other-target-event", "other-target-source", old)
			wantEvent, wantSource, wantDate := "canonical-event", "canonical-source", tc.canonicalDate
			if tc.chooseLegacy {
				wantEvent, wantSource, wantDate = legacyEvent, legacySource, tc.legacyDate
			}
			for startup := 1; startup <= 2; startup++ {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				db, err = database.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				var event, source string
				var date sql.NullString
				if err := db.SQLDB().QueryRow(`SELECT event_id,source_key,watched_at FROM sync_playback_cursors WHERE user_id='u' AND tracker='myanimelist' AND target_id='manga:mal:1'`).Scan(&event, &source, &date); err != nil {
					t.Fatal(err)
				}
				if event != wantEvent || source != wantSource || date.String != wantDate {
					t.Fatalf("startup=%d cursor=(%s,%s,%v) want=(%s,%s,%s)", startup, event, source, date, wantEvent, wantSource, wantDate)
				}
				var count int
				if err := db.SQLDB().QueryRow(`SELECT COUNT(*) FROM sync_playback_cursors WHERE user_id='u' AND target_id='manga:mal:1'`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != tc.rows {
					t.Fatalf("cursor evidence rows=%d want=%d", count, tc.rows)
				}
				for _, check := range []struct{ user, target, want string }{{"other-user", "manga:mal:1", "other-user-event"}, {"u", "manga:mal:2", "other-target-event"}} {
					if err := db.SQLDB().QueryRow(`SELECT event_id FROM sync_playback_cursors WHERE user_id=? AND tracker='myanimelist' AND target_id=?`, check.user, check.target).Scan(&event); err != nil || event != check.want {
						t.Fatalf("unrelated cursor changed: %s %v", event, err)
					}
				}
				if err := db.SQLDB().QueryRow(`SELECT COUNT(*) FROM sync_playback_plans WHERE applied=1 AND plan_json=?`, `{"progress":30,"skip":false}`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				wantPlans := 4
				if tc.onlyAlias || tc.sameEvent {
					wantPlans = 3
				}
				if count != wantPlans {
					t.Fatalf("plans lost or mutated: %d want=%d", count, wantPlans)
				}
			}
		})
	}
}

func TestCursorAliasMigrationRollsBackIfAliasCleanupFails(t *testing.T) {
	db, path := openMigrationFixture(t)
	seedMigrationCursor(t, db, "u", "myanimelist", "manga:mal:1", "old", "old-source", "2026-11-24T12:00:00Z")
	seedMigrationCursor(t, db, "u", "mal", "manga:mal:1", "new", "new-source", "2026-11-25T12:00:00Z")
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER deny_cursor_cleanup BEFORE DELETE ON sync_playback_cursors WHEN OLD.tracker='mal'
		BEGIN SELECT RAISE(ABORT,'audit cursor cleanup denied'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	failed, err := database.Open(path)
	if failed != nil {
		failed.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "audit cursor cleanup denied") {
		t.Fatalf("migration failure was not propagated: %v", err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, tracker := range []string{"mal", "myanimelist"} {
		var event string
		if err := raw.QueryRow(`SELECT event_id FROM sync_playback_cursors WHERE tracker=?`, tracker).Scan(&event); err != nil {
			t.Fatal(err)
		}
		want := "old"
		if tracker == "mal" {
			want = "new"
		}
		if event != want {
			t.Fatalf("partial cursor migration persisted: %s -> %s", tracker, event)
		}
	}
	if _, err := raw.Exec(`DROP TRIGGER deny_cursor_cleanup`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var retained string
	if err := db.SQLDB().QueryRow(`SELECT event_id FROM sync_playback_cursors WHERE tracker='myanimelist'`).Scan(&retained); err != nil || retained != "new" {
		t.Fatalf("migration did not recover on retry: %s %v", retained, err)
	}
}
