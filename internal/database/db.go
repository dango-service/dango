package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

// DB wraps the SQLite sql.DB handle and provides domain query methods.
type DB struct {
	db *sql.DB
}

// Open creates and configures a SQLite connection pool with WAL and foreign keys.
func Open(dbPath string) (*DB, error) {
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("dango: open sqlite: %w", err)
	}

	// Single writer limit to prevent database locked errors on SQLite
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA cache_size = -8000;",
	}

	for _, pragma := range pragmas {
		if _, err := sqlDB.Exec(pragma); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: exec pragma %q: %w", pragma, err)
		}
	}

	// Apply schema migrations
	if _, err := sqlDB.Exec(SchemaSQL); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: apply schema: %w", err)
	}
	if _, err := sqlDB.Exec(watchlistSchemaSQL); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: apply watchlist schema: %w", err)
	}
	if err := migrateUndoMemberSuppressions(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := migrateLibraryScore(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := migrateLibraryEditionIdentity(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := migrateLibraryPlayback(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := migrateExplicitRatingEdits(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	userColumns, err := sqlDB.Query(`PRAGMA table_info(users)`)
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect users schema: %w", err)
	}
	mustChangeColumnExists := false
	for userColumns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := userColumns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			userColumns.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: scan users schema: %w", err)
		}
		if name == "must_change_password" {
			mustChangeColumnExists = true
		}
	}
	if err := userColumns.Err(); err != nil {
		userColumns.Close()
		sqlDB.Close()
		return nil, fmt.Errorf("dango: iterate users schema: %w", err)
	}
	if err := userColumns.Close(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: close users schema inspection: %w", err)
	}
	if !mustChangeColumnExists {
		// Migrate old shared-password accounts once, in the same transaction as
		// the column addition so a restart cannot leave the migration half-done.
		tx, err := sqlDB.Begin()
		if err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: begin user password migration: %w", err)
		}
		if _, err := tx.Exec(`ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0`); err != nil {
			tx.Rollback()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: add users must_change_password column: %w", err)
		}
		// Existing profiles used the shared "dango" password. Force them to set
		// a unique password before any authenticated API route can be used.
		legacyUsers, err := tx.Query(`SELECT id, password_hash FROM users WHERE password_hash IS NOT NULL`)
		if err != nil {
			tx.Rollback()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: inspect legacy user passwords: %w", err)
		}
		var legacyUserIDs []string
		for legacyUsers.Next() {
			var id, passwordHash string
			if err := legacyUsers.Scan(&id, &passwordHash); err != nil {
				legacyUsers.Close()
				tx.Rollback()
				sqlDB.Close()
				return nil, fmt.Errorf("dango: scan legacy user password: %w", err)
			}
			if bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte("dango")) == nil {
				legacyUserIDs = append(legacyUserIDs, id)
			}
		}
		if err := legacyUsers.Err(); err != nil {
			legacyUsers.Close()
			tx.Rollback()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: iterate legacy user passwords: %w", err)
		}
		if err := legacyUsers.Close(); err != nil {
			tx.Rollback()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: close legacy user password scan: %w", err)
		}
		for _, id := range legacyUserIDs {
			if _, err := tx.Exec(`UPDATE users SET must_change_password = 1 WHERE id = ?`, id); err != nil {
				tx.Rollback()
				sqlDB.Close()
				return nil, fmt.Errorf("dango: require password change for legacy user: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: commit user password migration: %w", err)
		}
	}
	columns, err := sqlDB.Query(`PRAGMA table_info(sync_outbox)`)
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect outbox schema: %w", err)
	}
	outboxColumns := map[string]bool{}
	for columns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := columns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			columns.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: scan outbox schema: %w", err)
		}
		outboxColumns[name] = true
	}
	if err := columns.Close(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: close outbox schema inspection: %w", err)
	}
	for name, ddl := range map[string]string{
		"target_media_id":           `ALTER TABLE sync_outbox ADD COLUMN target_media_id TEXT NOT NULL DEFAULT ''`,
		"year":                      `ALTER TABLE sync_outbox ADD COLUMN year INTEGER NOT NULL DEFAULT 0`,
		"completion_check_required": `ALTER TABLE sync_outbox ADD COLUMN completion_check_required INTEGER NOT NULL DEFAULT 0`,
		"season_fully_watched":      `ALTER TABLE sync_outbox ADD COLUMN season_fully_watched INTEGER NOT NULL DEFAULT 0`,
	} {
		if outboxColumns[name] {
			continue
		}
		if _, err := sqlDB.Exec(ddl); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: add outbox %s column: %w", name, err)
		}
	}
	// Preserve existing terminal events before retention maintenance prunes the
	// operational queue. The timeline is user history, not worker-queue storage.
	if _, err := sqlDB.Exec(`
		INSERT OR IGNORE INTO sync_timeline (
			id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			series_title, year, season_number, episode_number, completion_check_required,
			season_fully_watched, volume_number, status, retry_count, max_retries,
			last_error, next_retry_at, created_at, updated_at
		)
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required,
		       season_fully_watched, volume_number, status, retry_count, max_retries,
		       last_error, next_retry_at, created_at, updated_at
		FROM sync_outbox WHERE status IN ('completed', 'dead')
	`); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: migrate terminal events into timeline history: %w", err)
	}
	// Add new override columns idempotently on upgrades, then move cached
	// automatic identities out of user_overrides into automatic_identity_cache.
	overrideCols, err := sqlDB.Query(`PRAGMA table_info(user_overrides)`)
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect user_overrides schema: %w", err)
	}
	overrideColExists := map[string]bool{}
	for overrideCols.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := overrideCols.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			overrideCols.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: scan user_overrides schema: %w", err)
		}
		overrideColExists[name] = true
	}
	if err := overrideCols.Close(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: close user_overrides schema inspection: %w", err)
	}
	for name, ddl := range map[string]string{
		"action":      `ALTER TABLE user_overrides ADD COLUMN action TEXT NOT NULL DEFAULT 'map'`,
		"blocks_json": `ALTER TABLE user_overrides ADD COLUMN blocks_json TEXT NOT NULL DEFAULT ''`,
	} {
		if !overrideColExists[name] {
			if _, err := sqlDB.Exec(ddl); err != nil {
				sqlDB.Close()
				return nil, fmt.Errorf("dango: add user_overrides %s column: %w", name, err)
			}
		}
	}
	if err := migrateAutomaticIdentitiesFromOverrides(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if _, err := sqlDB.Exec(`DELETE FROM automatic_identity_cache WHERE source_provider = 'kitsu' OR target_provider = 'kitsu'`); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: clean kitsu automatic identities: %w", err)
	}
	trackerColumns, err := sqlDB.Query(`PRAGMA table_info(user_tracker_auth)`)
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect tracker auth schema: %w", err)
	}
	trackerColumnExists := map[string]bool{}
	for trackerColumns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := trackerColumns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			trackerColumns.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: scan tracker auth schema: %w", err)
		}
		trackerColumnExists[name] = true
	}
	if err := trackerColumns.Close(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: close tracker auth schema inspection: %w", err)
	}
	for name, ddl := range map[string]string{
		"client_id":     `ALTER TABLE user_tracker_auth ADD COLUMN client_id TEXT NOT NULL DEFAULT ''`,
		"client_secret": `ALTER TABLE user_tracker_auth ADD COLUMN client_secret TEXT NOT NULL DEFAULT ''`,
		"redirect_uri":  `ALTER TABLE user_tracker_auth ADD COLUMN redirect_uri TEXT NOT NULL DEFAULT ''`,
		"auth_error":    `ALTER TABLE user_tracker_auth ADD COLUMN auth_error TEXT NOT NULL DEFAULT ''`,
	} {
		if !trackerColumnExists[name] {
			if _, err := sqlDB.Exec(ddl); err != nil {
				sqlDB.Close()
				return nil, fmt.Errorf("dango: add tracker auth %s column: %w", name, err)
			}
		}
	}
	syncSettingsColumns, err := sqlDB.Query(`PRAGMA table_info(user_sync_settings)`)
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect sync settings schema: %w", err)
	}
	backfillColumnExists := false
	traktEpisodeSuggestionsColumnExists := false
	for syncSettingsColumns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := syncSettingsColumns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			syncSettingsColumns.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: scan sync settings schema: %w", err)
		}
		if name == "backfill_previous_episodes" {
			backfillColumnExists = true
		}
		if name == "trakt_episode_suggestions" {
			traktEpisodeSuggestionsColumnExists = true
		}
	}
	if err := syncSettingsColumns.Err(); err != nil {
		syncSettingsColumns.Close()
		sqlDB.Close()
		return nil, fmt.Errorf("dango: iterate sync settings schema: %w", err)
	}
	if err := syncSettingsColumns.Close(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: close sync settings schema inspection: %w", err)
	}
	if !backfillColumnExists {
		if _, err := sqlDB.Exec(`ALTER TABLE user_sync_settings ADD COLUMN backfill_previous_episodes INTEGER NOT NULL DEFAULT 0`); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: add sync setting backfill_previous_episodes: %w", err)
		}
	}
	if !traktEpisodeSuggestionsColumnExists {
		if _, err := sqlDB.Exec(`ALTER TABLE user_sync_settings ADD COLUMN trakt_episode_suggestions INTEGER NOT NULL DEFAULT 0`); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: add sync setting trakt_episode_suggestions: %w", err)
		}
	}
	undoColumns, err := sqlDB.Query(`PRAGMA table_info(sync_undo_snapshots)`)
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect undo snapshot schema: %w", err)
	}
	undoBlockedColumnExists := false
	for undoColumns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := undoColumns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			undoColumns.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: scan undo snapshot schema: %w", err)
		}
		if name == "undo_blocked_by" {
			undoBlockedColumnExists = true
		}
	}
	if err := undoColumns.Err(); err != nil {
		undoColumns.Close()
		sqlDB.Close()
		return nil, fmt.Errorf("dango: inspect undo snapshot schema rows: %w", err)
	}
	if err := undoColumns.Close(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: close undo snapshot schema inspection: %w", err)
	}
	if !undoBlockedColumnExists {
		if _, err := sqlDB.Exec(`ALTER TABLE sync_undo_snapshots ADD COLUMN undo_blocked_by TEXT NOT NULL DEFAULT ''`); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("dango: add undo snapshot undo_blocked_by column: %w", err)
		}
	}
	// Older builds exhausted all five retries for a missing MAL manga listing.
	// The current resolver creates one review instead; requeue those legacy
	// failures once so they follow the new path without another retry storm.
	legacyTx, err := sqlDB.Begin()
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: begin legacy MAL manga migration: %w", err)
	}
	if _, err := legacyTx.Exec(`DELETE FROM sync_timeline WHERE id IN
		(SELECT id FROM sync_outbox WHERE status = 'dead'
		AND tracker IN ('mal','myanimelist') AND media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')
		AND last_error LIKE '%no manga found matching title%')`); err != nil {
		legacyTx.Rollback()
		sqlDB.Close()
		return nil, fmt.Errorf("dango: clear legacy MAL manga failure snapshots: %w", err)
	}
	if _, err := legacyTx.Exec(`UPDATE sync_outbox SET status = 'pending', retry_count = 0,
		last_error = NULL, next_retry_at = NULL, updated_at = ?
		WHERE status = 'dead' AND tracker IN ('mal','myanimelist')
		AND media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')
		AND last_error LIKE '%no manga found matching title%'`, time.Now().UTC().Format(canonicalTimestampLayout)); err != nil {
		legacyTx.Rollback()
		sqlDB.Close()
		return nil, fmt.Errorf("dango: requeue legacy MAL manga misses: %w", err)
	}
	if err := legacyTx.Commit(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: commit legacy MAL manga migration: %w", err)
	}
	// Retire the removed tracker, including credentials and queued writes. Keep
	// the legacy nullable library column for existing SQLite files, but clear it.
	retiredTx, err := sqlDB.Begin()
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: begin retired tracker cleanup: %w", err)
	}
	for _, query := range []string{
		`DELETE FROM sync_outbox WHERE tracker = 'kitsu'`,
		`DELETE FROM user_reviews WHERE source_provider = 'kitsu' OR target_provider = 'kitsu'`,
		`DELETE FROM user_overrides WHERE source_provider = 'kitsu' OR target_provider = 'kitsu'`,
		`DELETE FROM user_tracker_auth WHERE tracker = 'kitsu'`,
		`UPDATE library_entries SET kitsu_id = NULL WHERE kitsu_id IS NOT NULL`,
	} {
		if _, err := retiredTx.Exec(query); err != nil {
			retiredTx.Rollback()
			sqlDB.Close()
			return nil, fmt.Errorf("dango: remove retired tracker state: %w", err)
		}
	}
	if err := retiredTx.Commit(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: commit retired tracker cleanup: %w", err)
	}

	if err := migrateOutboxTimestamps(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := migrateOutboxTrackerAliases(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}

	db := &DB{db: sqlDB}
	if err := db.migrateWatchlistPolicies(context.Background()); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: migrate watchlist policies: %w", err)
	}
	if err := db.RepairApprovedReviewEvents(context.Background()); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("dango: repair approved review events: %w", err)
	}
	return db, nil
}

const canonicalTimestampLayout = "2006-01-02T15:04:05.000000000Z"

const canonicalTimestampGlob = "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z"

func parseFlexibleTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if idx := strings.Index(s, " m="); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	layouts := []string{
		canonicalTimestampLayout,
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999 -0700 -0700",
		"2006-01-02 15:04:05 -0700 -0700",
		"2006-01-02 15:04:05.999999999 -0700",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed.UTC(), true
		}
	}
	// Fallback for Go time.Time.String() with arbitrary zone names (e.g. "+0100 +01" or "+0200 CEST"):
	// keep the date/time and numeric offset, stripping the trailing zone label.
	if len(s) >= 25 {
		for _, sep := range []string{" +", " -"} {
			if idx := strings.Index(s[19:], sep); idx >= 0 {
				pos := 19 + idx
				if pos+6 <= len(s) {
					trimmed := s[:pos] + s[pos:pos+6]
					for _, layout := range []string{"2006-01-02 15:04:05.999999999 -0700", "2006-01-02 15:04:05 -0700"} {
						if parsed, err := time.Parse(layout, trimmed); err == nil {
							return parsed.UTC(), true
						}
					}
				}
			}
		}
	}
	return time.Time{}, false
}

func migrateOutboxTimestamps(sqlDB *sql.DB) error {
	tx, err := sqlDB.Begin()
	if err != nil {
		return fmt.Errorf("dango: begin outbox timestamp migration: %w", err)
	}
	defer tx.Rollback()

	for _, table := range []string{"sync_outbox", "sync_timeline"} {
		rows, err := tx.Query(`SELECT id, COALESCE(CAST(created_at AS TEXT), ''), COALESCE(CAST(updated_at AS TEXT), ''), CAST(next_retry_at AS TEXT)
			FROM ` + table + `
			WHERE CAST(created_at AS TEXT) NOT GLOB '` + canonicalTimestampGlob + `'
			   OR CAST(updated_at AS TEXT) NOT GLOB '` + canonicalTimestampGlob + `'
			   OR (next_retry_at IS NOT NULL AND CAST(next_retry_at AS TEXT) NOT GLOB '` + canonicalTimestampGlob + `')`)
		if err != nil {
			return fmt.Errorf("dango: scan %s timestamps: %w", table, err)
		}
		type pendingUpdate struct {
			id        string
			createdAt any
			updatedAt any
			nextRetry any
		}
		var updates []pendingUpdate
		for rows.Next() {
			var id, createdRaw, updatedRaw string
			var nextRaw sql.NullString
			if err := rows.Scan(&id, &createdRaw, &updatedRaw, &nextRaw); err != nil {
				rows.Close()
				return fmt.Errorf("dango: scan %s timestamp row: %w", table, err)
			}
			upd := pendingUpdate{id: id, createdAt: createdRaw, updatedAt: updatedRaw}
			if nextRaw.Valid {
				upd.nextRetry = nextRaw.String
			}
			changed := false
			if t, ok := parseFlexibleTimestamp(createdRaw); ok {
				formatted := t.Format(canonicalTimestampLayout)
				if formatted != createdRaw {
					upd.createdAt = formatted
					changed = true
				}
			}
			if t, ok := parseFlexibleTimestamp(updatedRaw); ok {
				formatted := t.Format(canonicalTimestampLayout)
				if formatted != updatedRaw {
					upd.updatedAt = formatted
					changed = true
				}
			}
			if nextRaw.Valid && strings.TrimSpace(nextRaw.String) != "" {
				if t, ok := parseFlexibleTimestamp(nextRaw.String); ok {
					formatted := t.Format(canonicalTimestampLayout)
					if formatted != nextRaw.String {
						upd.nextRetry = formatted
						changed = true
					}
				} else {
					upd.nextRetry = nextRaw.String
				}
			}
			if changed {
				updates = append(updates, upd)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("dango: iterate %s timestamps: %w", table, err)
		}
		rows.Close()

		for _, upd := range updates {
			if _, err := tx.Exec(`UPDATE `+table+` SET created_at = ?, updated_at = ?, next_retry_at = ? WHERE id = ?`,
				upd.createdAt, upd.updatedAt, upd.nextRetry, upd.id); err != nil {
				return fmt.Errorf("dango: normalize %s timestamps for %s: %w", table, upd.id, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit outbox timestamp migration: %w", err)
	}
	return nil
}

func migrateOutboxTrackerAliases(sqlDB *sql.DB) error {
	tx, err := sqlDB.Begin()
	if err != nil {
		return fmt.Errorf("dango: begin outbox alias migration: %w", err)
	}
	defer tx.Rollback()

	if err := reconcilePlaybackCursorAliases(tx); err != nil {
		return err
	}

	for _, query := range []string{
		`UPDATE OR IGNORE sync_outbox SET tracker = 'myanimelist' WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`UPDATE sync_timeline SET tracker = 'myanimelist' WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`INSERT OR IGNORE INTO reading_sync_boundaries(user_id,tracker,target_media_id,event_id,confirmed_at)
        SELECT user_id,tracker,target_media_id,id,strftime('%Y-%m-%dT%H:%M:%fZ',updated_at) FROM sync_timeline
        WHERE media_type='edit_manga' AND status='completed' AND target_media_id<>'' AND julianday(updated_at) IS NOT NULL
        ORDER BY julianday(updated_at) DESC,id DESC`,
		`UPDATE OR IGNORE sync_undo_suppressions SET tracker = 'myanimelist' WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`DELETE FROM sync_undo_suppressions WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`UPDATE OR IGNORE sync_undo_member_suppressions SET tracker = 'myanimelist' WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`DELETE FROM sync_undo_member_suppressions WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`UPDATE sync_playback_plans SET tracker = 'myanimelist' WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`UPDATE OR IGNORE novel_catalog_lookups SET tracker = 'myanimelist' WHERE LOWER(TRIM(tracker)) = 'mal'`,
		`DELETE FROM novel_catalog_lookups WHERE LOWER(TRIM(tracker)) = 'mal'`,
	} {
		if _, err := tx.Exec(query); err != nil {
			return fmt.Errorf("dango: migrate legacy MAL alias: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit outbox alias migration: %w", err)
	}
	return nil
}

// Close closes the underlying database connection.
func (d *DB) Close() error {
	return d.db.Close()
}

// SQLDB returns the underlying *sql.DB handle.
func (d *DB) SQLDB() *sql.DB {
	return d.db
}

// CountUsers returns the total count of registered accounts.
func (d *DB) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := d.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("dango: count users: %w", err)
	}
	return count, nil
}

// CreateUser inserts a new user record.
func (d *DB) CreateUser(ctx context.Context, u *model.User) error {
	query := `
		INSERT INTO users (id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	now := time.Now().UTC()
	u.CreatedAt = now
	u.UpdatedAt = now

	enabledInt := 1
	if !u.Enabled {
		enabledInt = 0
	}
	mustChangeInt := 0
	if u.MustChangePassword {
		mustChangeInt = 1
	}

	_, err := d.db.ExecContext(ctx, query, u.ID, u.Username, u.DisplayName, u.PasswordHash, u.Role, u.PlexUser, enabledInt, mustChangeInt, u.CreatedAt, u.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dango: create user: %w", err)
	}
	return nil
}

// GetUserByUsername retrieves a user by exact username.
func (d *DB) GetUserByUsername(ctx context.Context, username string) (*model.User, error) {
	query := `
		SELECT id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at
		FROM users
		WHERE username = ?
	`
	u := &model.User{}
	var enabledInt, mustChangeInt int
	var pwHash sql.NullString

	err := d.db.QueryRowContext(ctx, query, username).Scan(
		&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get user by username: %w", err)
	}

	u.Enabled = enabledInt == 1
	u.MustChangePassword = mustChangeInt == 1
	if pwHash.Valid {
		u.PasswordHash = pwHash.String
	}
	return u, nil
}

// GetUserByID retrieves a user by UUID.
func (d *DB) GetUserByID(ctx context.Context, id string) (*model.User, error) {
	query := `
		SELECT id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at
		FROM users
		WHERE id = ?
	`
	u := &model.User{}
	var enabledInt, mustChangeInt int
	var pwHash sql.NullString

	err := d.db.QueryRowContext(ctx, query, id).Scan(
		&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get user by id: %w", err)
	}

	u.Enabled = enabledInt == 1
	u.MustChangePassword = mustChangeInt == 1
	if pwHash.Valid {
		u.PasswordHash = pwHash.String
	}
	return u, nil
}

// GetAllUsers retrieves all registered accounts ordered by creation date.
func (d *DB) GetAllUsers(ctx context.Context) ([]model.User, error) {
	query := `
		SELECT id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at
		FROM users
		ORDER BY created_at ASC`
	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("dango: get all users: %w", err)
	}
	defer rows.Close()

	var users []model.User
	for rows.Next() {
		var u model.User
		var enabledInt, mustChangeInt int
		var pwHash sql.NullString
		if err := rows.Scan(
			&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan user: %w", err)
		}
		u.Enabled = enabledInt == 1
		u.MustChangePassword = mustChangeInt == 1
		if pwHash.Valid {
			u.PasswordHash = pwHash.String
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// UpdateUser updates username, display_name, and plex_user for an existing user.
func (d *DB) UpdateUser(ctx context.Context, u *model.User) error {
	query := `
		UPDATE users
		SET username = ?, display_name = ?, plex_user = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?`
	_, err := d.db.ExecContext(ctx, query, u.Username, u.DisplayName, u.PlexUser, u.ID)
	if err != nil {
		return fmt.Errorf("dango: update user %s: %w", u.ID, err)
	}
	return nil
}

// UpdateUserStatus enables or disables a user account.
func (d *DB) UpdateUserStatus(ctx context.Context, username string, enabled bool) error {
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin user status update for %s: %w", username, err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE users SET enabled = ?, updated_at = CURRENT_TIMESTAMP WHERE username = ?`, enabledInt, username)
	if err != nil {
		return fmt.Errorf("dango: update user status for %s: %w", username, err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("dango: check user status update for %s: %w", username, err)
	} else if changed == 0 {
		return fmt.Errorf("dango: user %s not found", username)
	}
	if !enabled {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke sessions for disabled user %s: %w", username, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke API tokens for disabled user %s: %w", username, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke pairing PINs for disabled user %s: %w", username, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit user status update for %s: %w", username, err)
	}
	return nil
}

// UpdateUserPassword updates the password hash for a user.
func (d *DB) UpdateUserPassword(ctx context.Context, username, passwordHash string) error {
	query := `UPDATE users SET password_hash = ?, must_change_password = 0, updated_at = CURRENT_TIMESTAMP WHERE username = ?`
	_, err := d.db.ExecContext(ctx, query, passwordHash, username)
	if err != nil {
		return fmt.Errorf("dango: update user password for %s: %w", username, err)
	}
	return nil
}

// UpdateUserPasswordAndRevokeSessions changes a password and marks whether the
// user must replace a temporary password. It revokes other sessions and can
// revoke API tokens when this is a reset or a forced password change.
func (d *DB) UpdateUserPasswordAndRevokeSessions(ctx context.Context, username, passwordHash string, mustChange bool, keepTokenHash string, revokeAPITokens bool) error {
	mustChangeInt := 0
	if mustChange {
		mustChangeInt = 1
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin password update: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = CURRENT_TIMESTAMP WHERE username = ?`, passwordHash, mustChangeInt, username)
	if err != nil {
		return fmt.Errorf("dango: update user password for %s: %w", username, err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("dango: check password update for %s: %w", username, err)
	} else if changed == 0 {
		return fmt.Errorf("dango: user %s not found", username)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = (SELECT id FROM users WHERE username = ?) AND token_hash <> ?`, username, keepTokenHash); err != nil {
		return fmt.Errorf("dango: revoke sessions after password update: %w", err)
	}
	if revokeAPITokens {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke API tokens after password reset: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke pairing PINs after password reset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit password update: %w", err)
	}
	return nil
}

// DeleteUser permanently deletes a user account and cascades all associations.
func (d *DB) DeleteUser(ctx context.Context, username string) error {
	query := `DELETE FROM users WHERE username = ?`
	_, err := d.db.ExecContext(ctx, query, username)
	if err != nil {
		return fmt.Errorf("dango: delete user %s: %w", username, err)
	}
	return nil
}

// CreateSession inserts an active session token digest.
func (d *DB) CreateSession(ctx context.Context, s *model.UserSession) error {
	query := `
		INSERT INTO user_sessions (token_hash, user_id, expires_at, created_at)
		VALUES (?, ?, ?, ?)
	`
	s.CreatedAt = time.Now().UTC()
	_, err := d.db.ExecContext(ctx, query, s.TokenHash, s.UserID, s.ExpiresAt, s.CreatedAt)
	if err != nil {
		return fmt.Errorf("dango: create session: %w", err)
	}
	return nil
}

// GetSession retrieves an active, unexpired session by token hash.
func (d *DB) GetSession(ctx context.Context, tokenHash string) (*model.UserSession, error) {
	query := `
		SELECT token_hash, user_id, expires_at, created_at
		FROM user_sessions
		WHERE token_hash = ? AND expires_at > ?
	`
	s := &model.UserSession{}
	err := d.db.QueryRowContext(ctx, query, tokenHash, time.Now().UTC()).Scan(&s.TokenHash, &s.UserID, &s.ExpiresAt, &s.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get session: %w", err)
	}
	return s, nil
}

// DeleteSession removes a session on logout by token hash.
func (d *DB) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := d.db.ExecContext(ctx, "DELETE FROM user_sessions WHERE token_hash = ?", tokenHash)
	if err != nil {
		return fmt.Errorf("dango: delete session: %w", err)
	}
	return nil
}

// PruneExpiredSessions removes expired web sessions and returns the count deleted.
func (d *DB) PruneExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, "DELETE FROM user_sessions WHERE expires_at <= ?", now.UTC())
	if err != nil {
		return 0, fmt.Errorf("dango: prune expired sessions: %w", err)
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("dango: count pruned sessions: %w", err)
	}
	return deleted, nil
}

// GetConnectionsByUserID returns all media server connections for a user.
func (d *DB) GetConnectionsByUserID(ctx context.Context, userID string) ([]model.MediaConnection, error) {
	query := `
		SELECT id, user_id, server_type, server_name, server_url, server_token,
		       remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
		       created_at, updated_at
		FROM user_connections
		WHERE user_id = ?
	`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: query connections: %w", err)
	}
	defer rows.Close()

	var conns []model.MediaConnection
	for rows.Next() {
		var c model.MediaConnection
		var activeInt int
		if err := rows.Scan(
			&c.ID, &c.UserID, &c.ServerType, &c.ServerName, &c.ServerURL, &c.ServerToken,
			&c.RemoteUserID, &c.RemoteUsername, &c.WebhookSecret, &c.AllowedLibs, &activeInt,
			&c.CreatedAt, &c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan connection: %w", err)
		}
		c.IsActive = activeInt == 1
		conns = append(conns, c)
	}
	return conns, rows.Err()
}

// UpsertConnection inserts or updates a media server connection.
func (d *DB) UpsertConnection(ctx context.Context, c *model.MediaConnection) error {
	query := `
		INSERT INTO user_connections (
			id, user_id, server_type, server_name, server_url, server_token,
			remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, server_type, remote_user_id) DO UPDATE SET
			server_name = excluded.server_name,
			server_url = excluded.server_url,
			server_token = excluded.server_token,
			remote_username = excluded.remote_username,
			webhook_secret = excluded.webhook_secret,
			allowed_libs = excluded.allowed_libs,
			is_active = excluded.is_active,
			updated_at = excluded.updated_at
	`
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	activeInt := 0
	if c.IsActive {
		activeInt = 1
	}
	if c.AllowedLibs == "" {
		c.AllowedLibs = "[]"
	}

	_, err := d.db.ExecContext(ctx, query,
		c.ID, c.UserID, c.ServerType, c.ServerName, c.ServerURL, c.ServerToken,
		c.RemoteUserID, c.RemoteUsername, c.WebhookSecret, c.AllowedLibs, activeInt,
		c.CreatedAt, c.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: upsert connection: %w", err)
	}
	return nil
}

// GetConnectionByWebhookSecret finds an active connection matching the given webhook secret.
func (d *DB) GetConnectionByWebhookSecret(ctx context.Context, secret string) (*model.MediaConnection, error) {
	query := `
		SELECT id, user_id, server_type, server_name, server_url, server_token,
		       remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
		       created_at, updated_at
		FROM user_connections
		WHERE webhook_secret = ? AND is_active = 1
	`
	c := &model.MediaConnection{}
	var activeInt int
	err := d.db.QueryRowContext(ctx, query, secret).Scan(
		&c.ID, &c.UserID, &c.ServerType, &c.ServerName, &c.ServerURL, &c.ServerToken,
		&c.RemoteUserID, &c.RemoteUsername, &c.WebhookSecret, &c.AllowedLibs, &activeInt,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get connection by webhook secret: %w", err)
	}
	c.IsActive = activeInt == 1
	return c, nil
}

// GetConnectionByID finds a connection by its ID and user ID.
func (d *DB) GetConnectionByID(ctx context.Context, id, userID string) (*model.MediaConnection, error) {
	query := `
		SELECT id, user_id, server_type, server_name, server_url, server_token,
		       remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
		       created_at, updated_at
		FROM user_connections
		WHERE id = ? AND user_id = ?
	`
	c := &model.MediaConnection{}
	var activeInt int
	err := d.db.QueryRowContext(ctx, query, id, userID).Scan(
		&c.ID, &c.UserID, &c.ServerType, &c.ServerName, &c.ServerURL, &c.ServerToken,
		&c.RemoteUserID, &c.RemoteUsername, &c.WebhookSecret, &c.AllowedLibs, &activeInt,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get connection by id: %w", err)
	}
	c.IsActive = activeInt == 1
	return c, nil
}

// DeleteConnection removes a media connection for a given user.
func (d *DB) DeleteConnection(ctx context.Context, id, userID string) error {
	query := `DELETE FROM user_connections WHERE id = ? AND user_id = ?`
	_, err := d.db.ExecContext(ctx, query, id, userID)
	if err != nil {
		return fmt.Errorf("dango: delete connection: %w", err)
	}
	return nil
}

// GetTrackersByUserID returns all configured trackers for a user.
func (d *DB) GetTrackersByUserID(ctx context.Context, userID string) ([]model.TrackerAuth, error) {
	query := `
		SELECT id, user_id, tracker, tracker_username, access_token, refresh_token, client_id, client_secret,
		       redirect_uri, auth_error, token_type, expires_at, is_enabled, sync_anime, sync_shows, sync_manga,
		       created_at, updated_at
		FROM user_tracker_auth
		WHERE user_id = ?
	`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: query trackers: %w", err)
	}
	defer rows.Close()

	var trackers []model.TrackerAuth
	for rows.Next() {
		var t model.TrackerAuth
		var enabledInt, animeInt, showsInt, mangaInt int
		var refToken, clientID, clientSecret, redirectURI, authError sql.NullString
		var expAt sql.NullTime

		if err := rows.Scan(
			&t.ID, &t.UserID, &t.Tracker, &t.TrackerUsername, &t.AccessToken, &refToken, &clientID, &clientSecret,
			&redirectURI, &authError, &t.TokenType, &expAt, &enabledInt, &animeInt, &showsInt, &mangaInt,
			&t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan tracker: %w", err)
		}
		if refToken.Valid {
			t.RefreshToken = refToken.String
		}
		if clientID.Valid {
			t.ClientID = clientID.String
		}
		if clientSecret.Valid {
			t.ClientSecret = clientSecret.String
		}
		if redirectURI.Valid {
			t.RedirectURI = redirectURI.String
		}
		if authError.Valid {
			t.AuthError = authError.String
		}
		if expAt.Valid {
			t.ExpiresAt = &expAt.Time
		}
		t.IsEnabled = enabledInt == 1
		t.SyncAnime = animeInt == 1
		t.SyncShows = showsInt == 1
		t.SyncManga = mangaInt == 1
		trackers = append(trackers, t)
	}
	return trackers, rows.Err()
}

// GetTrackerAuth retrieves a single tracker configuration for a user.
func (d *DB) GetTrackerAuth(ctx context.Context, userID, tracker string) (*model.TrackerAuth, error) {
	query := `
		SELECT id, user_id, tracker, tracker_username, access_token, refresh_token, client_id, client_secret,
		       redirect_uri, auth_error, token_type, expires_at, is_enabled, sync_anime, sync_shows, sync_manga,
		       created_at, updated_at
		FROM user_tracker_auth
		WHERE user_id = ? AND tracker = ?
	`
	t := &model.TrackerAuth{}
	var enabledInt, animeInt, showsInt, mangaInt int
	var refToken, clientID, clientSecret, redirectURI, authError sql.NullString
	var expAt sql.NullTime

	err := d.db.QueryRowContext(ctx, query, userID, tracker).Scan(
		&t.ID, &t.UserID, &t.Tracker, &t.TrackerUsername, &t.AccessToken, &refToken, &clientID, &clientSecret,
		&redirectURI, &authError, &t.TokenType, &expAt, &enabledInt, &animeInt, &showsInt, &mangaInt,
		&t.CreatedAt, &t.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get tracker auth: %w", err)
	}
	if refToken.Valid {
		t.RefreshToken = refToken.String
	}
	if clientID.Valid {
		t.ClientID = clientID.String
	}
	if clientSecret.Valid {
		t.ClientSecret = clientSecret.String
	}
	if redirectURI.Valid {
		t.RedirectURI = redirectURI.String
	}
	if authError.Valid {
		t.AuthError = authError.String
	}
	if expAt.Valid {
		t.ExpiresAt = &expAt.Time
	}
	t.IsEnabled = enabledInt == 1
	t.SyncAnime = animeInt == 1
	t.SyncShows = showsInt == 1
	t.SyncManga = mangaInt == 1
	return t, nil
}

// UpsertTrackerAuth persists or updates tracker credentials for a user.
func (d *DB) UpsertTrackerAuth(ctx context.Context, t *model.TrackerAuth) error {
	query := `
		INSERT INTO user_tracker_auth (
			id, user_id, tracker, tracker_username, access_token, refresh_token, client_id, client_secret,
			redirect_uri, auth_error, token_type, expires_at, is_enabled, sync_anime, sync_shows, sync_manga,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, tracker) DO UPDATE SET
			tracker_username = excluded.tracker_username,
			access_token = excluded.access_token,
			refresh_token = excluded.refresh_token,
			client_id = CASE WHEN excluded.client_id <> '' THEN excluded.client_id ELSE user_tracker_auth.client_id END,
			client_secret = CASE WHEN excluded.client_secret <> '' THEN excluded.client_secret ELSE user_tracker_auth.client_secret END,
			redirect_uri = CASE WHEN excluded.redirect_uri <> '' THEN excluded.redirect_uri ELSE user_tracker_auth.redirect_uri END,
			auth_error = excluded.auth_error,
			token_type = excluded.token_type,
			expires_at = excluded.expires_at,
			is_enabled = excluded.is_enabled,
			sync_anime = excluded.sync_anime,
			sync_shows = excluded.sync_shows,
			sync_manga = excluded.sync_manga,
			updated_at = excluded.updated_at
	`
	now := time.Now().UTC()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	_, err := d.db.ExecContext(ctx, query,
		t.ID, t.UserID, t.Tracker, t.TrackerUsername, t.AccessToken, t.RefreshToken, t.ClientID, t.ClientSecret,
		t.RedirectURI, t.AuthError, t.TokenType, t.ExpiresAt, b2i(t.IsEnabled), b2i(t.SyncAnime), b2i(t.SyncShows), b2i(t.SyncManga),
		t.CreatedAt, t.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: upsert tracker auth: %w", err)
	}
	return nil
}

// UpdateTrackerAuthError records or clears the latest OAuth refresh/verification error for a tracker.
func (d *DB) UpdateTrackerAuthError(ctx context.Context, userID, tracker, authError string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE user_tracker_auth SET auth_error = ?, updated_at = ? WHERE user_id = ? AND tracker = ?`,
		authError, time.Now().UTC(), userID, tracker)
	if err != nil {
		return fmt.Errorf("dango: update tracker auth error: %w", err)
	}
	return nil
}

// DeleteTrackerAuth removes tracker credentials for a user.
func (d *DB) DeleteTrackerAuth(ctx context.Context, userID, tracker string) error {
	query := `DELETE FROM user_tracker_auth WHERE user_id = ? AND tracker = ?`
	_, err := d.db.ExecContext(ctx, query, userID, tracker)
	if err != nil {
		return fmt.Errorf("dango: delete tracker auth: %w", err)
	}
	return nil
}

// GetSyncSettings returns the automation rules for a given user, or defaults.
func (d *DB) GetSyncSettings(ctx context.Context, userID string) (*model.SyncSettings, error) {
	query := `
		SELECT user_id, auto_complete, auto_rewatch, auto_resume_abandoned,
		       allow_rollback, mirror_series_in_anime, cache_posters_on_disk,
		       backfill_previous_episodes, trakt_episode_suggestions, updated_at
		FROM user_sync_settings
		WHERE user_id = ?
	`
	s := &model.SyncSettings{
		UserID:              userID,
		AutoComplete:        true,
		AutoRewatch:         true,
		AutoResumeAbandoned: true,
		AllowRollback:       false,
		MirrorSeriesInAnime: false,
		CachePostersOnDisk:  true,
		UpdatedAt:           time.Now().UTC(),
	}

	var autoComp, autoRe, autoRes, rollback, mirror, cache, backfill, traktEpisodeSuggestions int
	err := d.db.QueryRowContext(ctx, query, userID).Scan(
		&s.UserID, &autoComp, &autoRe, &autoRes, &rollback, &mirror, &cache, &backfill, &traktEpisodeSuggestions, &s.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get sync settings: %w", err)
	}

	s.AutoComplete = autoComp == 1
	s.AutoRewatch = autoRe == 1
	s.AutoResumeAbandoned = autoRes == 1
	s.AllowRollback = rollback == 1
	s.MirrorSeriesInAnime = mirror == 1
	s.CachePostersOnDisk = cache == 1
	s.BackfillPreviousEpisodes = backfill == 1
	s.TraktEpisodeSuggestions = traktEpisodeSuggestions == 1
	return s, nil
}

// UpsertSyncSettings persists sync settings for a user.
func (d *DB) UpsertSyncSettings(ctx context.Context, s *model.SyncSettings) error {
	return upsertSyncSettings(ctx, d.db, s)
}

type syncPreferencesExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func upsertSyncSettings(ctx context.Context, executor syncPreferencesExecutor, s *model.SyncSettings) error {
	query := `
		INSERT INTO user_sync_settings (
			user_id, auto_complete, auto_rewatch, auto_resume_abandoned,
			allow_rollback, mirror_series_in_anime, cache_posters_on_disk,
			backfill_previous_episodes, trakt_episode_suggestions, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			auto_complete = excluded.auto_complete,
			auto_rewatch = excluded.auto_rewatch,
			auto_resume_abandoned = excluded.auto_resume_abandoned,
			allow_rollback = excluded.allow_rollback,
			mirror_series_in_anime = excluded.mirror_series_in_anime,
			cache_posters_on_disk = excluded.cache_posters_on_disk,
			backfill_previous_episodes = excluded.backfill_previous_episodes,
			trakt_episode_suggestions = excluded.trakt_episode_suggestions,
			updated_at = excluded.updated_at
	`
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	s.UpdatedAt = time.Now().UTC()
	_, err := executor.ExecContext(ctx, query,
		s.UserID, b2i(s.AutoComplete), b2i(s.AutoRewatch), b2i(s.AutoResumeAbandoned),
		b2i(s.AllowRollback), b2i(s.MirrorSeriesInAnime), b2i(s.CachePostersOnDisk),
		b2i(s.BackfillPreviousEpisodes), b2i(s.TraktEpisodeSuggestions), s.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: upsert sync settings: %w", err)
	}
	return nil
}

// GetSyncRules retrieves the media filtering and exclusion rules for a user.
func (d *DB) GetSyncRules(ctx context.Context, userID string) (*model.SyncRules, error) {
	val, err := d.GetSetting(ctx, "sync_rules_"+userID)
	if err != nil || val == "" {
		return &model.SyncRules{
			UserRating:              true,
			RatingRequiresCompleted: true,
			StartedAt:               true,
			FinishedAt:              true,
			Repeats:                 true,
			ScrobbleThreshold:       0.85,
			ExcludedCollections:     []string{},
			ExcludedTags:            []string{},
			ExcludedGenres:          []string{},
			SearchFallbackThreshold: 85,
			NovelCatalogLookup:      true,
		}, nil
	}
	var rules model.SyncRules
	if err := json.Unmarshal([]byte(val), &rules); err != nil {
		return &model.SyncRules{
			UserRating:              true,
			RatingRequiresCompleted: true,
			StartedAt:               true,
			FinishedAt:              true,
			Repeats:                 true,
			ScrobbleThreshold:       0.85,
			ExcludedCollections:     []string{},
			ExcludedTags:            []string{},
			ExcludedGenres:          []string{},
			SearchFallbackThreshold: 85,
			NovelCatalogLookup:      true,
		}, nil
	}
	var stored map[string]json.RawMessage
	_ = json.Unmarshal([]byte(val), &stored)
	if _, exists := stored["rule_user_rating"]; !exists {
		rules.UserRating = true
	}
	if _, exists := stored["rule_rating_requires_completed"]; !exists {
		rules.RatingRequiresCompleted = true
	}
	if _, exists := stored["rule_started_at"]; !exists {
		rules.StartedAt = true
	}
	if _, exists := stored["rule_finished_at"]; !exists {
		rules.FinishedAt = true
	}
	if _, exists := stored["rule_repeats"]; !exists {
		rules.Repeats = true
	}
	if rules.ScrobbleThreshold <= 0 || rules.ScrobbleThreshold > 1 {
		rules.ScrobbleThreshold = 0.85
	}
	if _, exists := stored["search_fallback_threshold"]; !exists {
		rules.SearchFallbackThreshold = 85
	}
	if _, exists := stored["novel_catalog_lookup"]; !exists {
		rules.NovelCatalogLookup = true
	}
	return &rules, nil
}

// SaveSyncRules saves the media filtering and exclusion rules for a user.
func (d *DB) SaveSyncRules(ctx context.Context, userID string, rules *model.SyncRules) error {
	if rules == nil {
		return nil
	}
	bytes, err := json.Marshal(rules)
	if err != nil {
		return fmt.Errorf("dango: marshal sync rules: %w", err)
	}
	return d.SetSetting(ctx, "sync_rules_"+userID, string(bytes))
}

// GetSetting retrieves a configuration value from system_settings.
func (d *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var val string
	err := d.db.QueryRowContext(ctx, "SELECT value FROM system_settings WHERE key = ?", key).Scan(&val)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("dango: get setting %q: %w", key, err)
	}
	return val, nil
}

// SetSetting stores or updates a configuration value in system_settings.
func (d *DB) SetSetting(ctx context.Context, key, val string) error {
	query := `
		INSERT INTO system_settings (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`
	now := time.Now().UTC()
	_, err := d.db.ExecContext(ctx, query, key, val, now)
	if err != nil {
		return fmt.Errorf("dango: set setting %q: %w", key, err)
	}
	return nil
}

// GetOutboxMetrics calculates current task counters for the status dashboard.
func (d *DB) GetOutboxMetrics(ctx context.Context, userID string) (map[string]int, error) {
	metrics := map[string]int{
		"total_scrobbles": 0,
		"pending":         0,
		"processing":      0,
		"completed":       0,
		"failed":          0,
		"dead":            0,
	}

	query := `SELECT status, COUNT(*) FROM sync_outbox WHERE user_id = ? AND status <> 'superseded' GROUP BY status`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: outbox metrics: %w", err)
	}
	defer rows.Close()

	total := 0
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("dango: scan metric: %w", err)
		}
		metrics[status] = count
		total += count
	}
	metrics["total_scrobbles"] = total
	return metrics, nil
}

// GetOutboxEvents retrieves recent outbox synchronization events for the timeline.
func (d *DB) GetOutboxEvents(ctx context.Context, userID string, limit, offset int) ([]model.OutboxItem, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	var query string
	var args []any
	const eventColumns = `id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required, season_fully_watched,
		volume_number, status, retry_count, max_retries, last_error, next_retry_at, created_at, updated_at`
	const combinedEvents = `(
		SELECT ` + eventColumns + ` FROM sync_outbox WHERE status NOT IN ('completed', 'dead', 'superseded') AND tracker <> 'kitsu'
		UNION ALL
		SELECT ` + eventColumns + ` FROM sync_timeline WHERE tracker <> 'kitsu'
	)`

	if userID != "" {
		query = `
			SELECT ` + eventColumns + ` FROM ` + combinedEvents + ` AS events
			WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY julianday(created_at) DESC, id DESC
			LIMIT ?`
		query += ` OFFSET ?`
		args = []any{userID, userID, limit, offset}
	} else {
		query = `
			SELECT ` + eventColumns + ` FROM ` + combinedEvents + ` AS events
			ORDER BY julianday(created_at) DESC, id DESC LIMIT ? OFFSET ?`
		args = []any{limit, offset}
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get outbox events: %w", err)
	}
	defer rows.Close()

	var items []model.OutboxItem
	for rows.Next() {
		var it model.OutboxItem
		var vol *int
		var completionCheckRequired, seasonFullyWatched int
		var lastErr *string
		var nextRetry *time.Time
		if err := rows.Scan(
			&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
			&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
			&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan outbox event: %w", err)
		}
		it.VolumeNumber = vol
		it.CompletionCheckRequired = completionCheckRequired == 1
		it.SeasonFullyWatched = seasonFullyWatched == 1
		it.LastError = lastErr
		it.NextRetryAt = nextRetry
		items = append(items, it)
	}
	return items, rows.Err()
}

// GetOutboxItemByID retrieves a single outbox event by ID.
func (d *DB) GetOutboxItemByID(ctx context.Context, id string) (*model.OutboxItem, error) {
	query := `
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
		       status, retry_count, max_retries, last_error, next_retry_at,
		       created_at, updated_at
		FROM sync_outbox WHERE id = ?
		UNION ALL
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
		       status, retry_count, max_retries, last_error, next_retry_at,
		       created_at, updated_at
		FROM sync_timeline WHERE id = ? AND NOT EXISTS (SELECT 1 FROM sync_outbox WHERE id = ?)`
	var it model.OutboxItem
	var vol *int
	var completionCheckRequired, seasonFullyWatched int
	var lastErr *string
	var nextRetry *time.Time
	err := d.db.QueryRowContext(ctx, query, id, id, id).Scan(
		&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
		&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
		&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
		&it.CreatedAt, &it.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("dango: get outbox item %s: %w", id, err)
	}
	it.VolumeNumber = vol
	it.CompletionCheckRequired = completionCheckRequired == 1
	it.SeasonFullyWatched = seasonFullyWatched == 1
	it.LastError = lastErr
	it.NextRetryAt = nextRetry
	return &it, nil
}

// RecordSupersededExclusion records an excluded watched playback directly into
// sync_timeline as superseded without queueing an outbox write or consuming the
// canonical idempotency key for future un-excluded syncs.
func (d *DB) RecordSupersededExclusion(ctx context.Context, item *model.OutboxItem, obs *model.PlaybackObservation) error {
	if item == nil || strings.TrimSpace(item.UserID) == "" || strings.TrimSpace(item.Tracker) == "" || strings.TrimSpace(item.IdempotencyKey) == "" {
		return nil
	}
	key := strings.TrimSpace(item.IdempotencyKey)
	if !strings.HasPrefix(key, "excluded:") {
		key = "excluded:" + key
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int
	trackerExpr := `LOWER(CASE WHEN tracker = 'mal' THEN 'myanimelist' ELSE tracker END)`
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sync_timeline WHERE user_id = ? AND `+trackerExpr+` = LOWER(CASE WHEN ? = 'mal' THEN 'myanimelist' ELSE ? END) AND idempotency_key = ? LIMIT 1`,
		item.UserID, item.Tracker, item.Tracker, key).Scan(&exists)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	id := strings.TrimSpace(item.ID)
	if id == "" {
		id = uuid.NewString()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	btoi := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	var reason string
	if item.LastError != nil {
		reason = strings.TrimSpace(*item.LastError)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'superseded', 0, ?, ?, NULL, ?, ?)`,
		id, key, item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.TargetMediaID,
		item.SeriesTitle, item.Year, item.SeasonNumber, item.EpisodeNumber,
		btoi(item.CompletionCheckRequired), btoi(item.SeasonFullyWatched),
		item.VolumeNumber, item.MaxRetries, reason, now, now); err != nil {
		return err
	}
	if item.VideoFormat == "movie" || item.VideoFormat == "series" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_video_formats(event_id, video_format) VALUES (?, ?) ON CONFLICT(event_id) DO UPDATE SET video_format=excluded.video_format`,
			id, item.VideoFormat); err != nil {
			return err
		}
	}
	if obs != nil && strings.TrimSpace(obs.SourceKey) != "" {
		var watched any
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
			watched = obs.WatchedAt.UTC().Format(time.RFC3339Nano)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical) VALUES (?, ?, ?, ?) ON CONFLICT(event_id) DO NOTHING`,
			id, obs.SourceKey, watched, btoi(obs.Historical)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpdateOutboxTargetMediaID persists a resolved tracker-native identifier separately from the source ID.
func (d *DB) UpdateOutboxTargetMediaID(ctx context.Context, id, mediaItemID string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE sync_outbox SET target_media_id = ?, updated_at = ? WHERE id = ?`, mediaItemID, time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("dango: update outbox target media ID: %w", err)
	}
	return nil
}

func (d *DB) MarkOutboxReviewRejected(ctx context.Context, userID, tracker, idempotencyKey string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE sync_outbox SET status = 'review_rejected', last_error = ?, updated_at = ? WHERE user_id = ? AND tracker = ? AND idempotency_key = ? AND status = 'review'`,
		"Match rejected by user", time.Now().UTC(), userID, tracker, idempotencyKey)
	if err != nil {
		return fmt.Errorf("dango: mark rejected review event: %w", err)
	}
	return nil
}

// RetryOutboxItem resets an outbox event to pending state with immediate retry.
var ErrEventNotRetryable = errors.New("only a failed or pending retry can be restarted")

func (d *DB) RetryOutboxItem(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin retry transaction: %w", err)
	}
	defer tx.Rollback()
	var key, tracker, status string
	if err := tx.QueryRowContext(ctx, `SELECT idempotency_key, tracker, status FROM sync_outbox WHERE id = ?`, id).Scan(&key, &tracker, &status); err != nil {
		return fmt.Errorf("dango: find retry item %s: %w", id, err)
	}
	if status != "dead" && status != "pending" {
		return ErrEventNotRetryable
	}
	if status == "dead" {
		var activeID, activeStatus string
		err := tx.QueryRowContext(ctx, `SELECT id, status FROM sync_outbox WHERE id <> ? AND idempotency_key = ? AND tracker = ?
			AND user_id = (SELECT user_id FROM sync_outbox WHERE id = ?) AND status <> 'dead' LIMIT 1`, id, key, tracker, id).Scan(&activeID, &activeStatus)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("dango: check active retry duplicate %s: %w", id, err)
		}
		if activeID != "" {
			// Preserve the old failure in timeline history, then remove the
			// dead duplicate that cannot be reactivated under the unique key.
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
				id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
				series_title, year, season_number, episode_number, completion_check_required,
				season_fully_watched, volume_number, status, retry_count, max_retries,
				last_error, next_retry_at, created_at, updated_at
			) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
				series_title, year, season_number, episode_number, completion_check_required,
				season_fully_watched, volume_number, status, retry_count, max_retries,
				last_error, next_retry_at, created_at, updated_at
			FROM sync_outbox WHERE id = ?`, id); err != nil {
				return fmt.Errorf("dango: archive retry duplicate %s: %w", id, err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sync_timeline SET status = 'superseded', updated_at = ? WHERE id = ?`, time.Now().UTC(), id); err != nil {
				return fmt.Errorf("dango: mark retry duplicate %s: %w", id, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE id = ?`, id); err != nil {
				return fmt.Errorf("dango: remove retry duplicate %s: %w", id, err)
			}
			if activeStatus == "completed" || activeStatus == "processing" || activeStatus == "superseded" || activeStatus == "review_rejected" {
				return tx.Commit()
			}
			id = activeID
		}
	}
	// Retrying must preserve catalog identity. The ordinary resolver applies
	// accepted mappings; matching historical titles cannot prove identity.
	query := `
		UPDATE sync_outbox
		SET status = 'pending',
		    retry_count = 0,
		    last_error = NULL,
		    next_retry_at = NULL,
		    updated_at = ?
		WHERE id = ?`
	res, err := tx.ExecContext(ctx, query, time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("dango: retry outbox item %s: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("dango: outbox item %s not found", id)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_timeline WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: clear retry timeline snapshot: %w", err)
	}
	return tx.Commit()
}

// GetDLQItems returns all failed items stuck in dead-letter state.
func (d *DB) GetDLQItems(ctx context.Context, userID string) ([]model.OutboxItem, error) {
	var query string
	var args []any

	if userID != "" {
		query = `
			SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
			       status, retry_count, max_retries, last_error, next_retry_at,
			       created_at, updated_at
			FROM sync_outbox
			WHERE status = 'dead' AND (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY updated_at DESC`
		args = []any{userID, userID}
	} else {
		query = `
			SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
			       status, retry_count, max_retries, last_error, next_retry_at,
			       created_at, updated_at
			FROM sync_outbox
			WHERE status = 'dead'
			ORDER BY updated_at DESC`
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get dlq items: %w", err)
	}
	defer rows.Close()

	var items []model.OutboxItem
	for rows.Next() {
		var it model.OutboxItem
		var vol *int
		var completionCheckRequired, seasonFullyWatched int
		var lastErr *string
		var nextRetry *time.Time
		if err := rows.Scan(
			&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
			&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
			&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan dlq item: %w", err)
		}
		it.VolumeNumber = vol
		it.CompletionCheckRequired = completionCheckRequired == 1
		it.SeasonFullyWatched = seasonFullyWatched == 1
		it.LastError = lastErr
		it.NextRetryAt = nextRetry
		items = append(items, it)
	}
	return items, rows.Err()
}

// RetryDLQItem resets a dead item to pending state with immediate retry schedule.
func (d *DB) RetryDLQItem(ctx context.Context, id string) error {
	return d.RetryOutboxItem(ctx, id)
}

// RetryAllDLQItems resets all dead items to pending state for a user (or globally).
func (d *DB) RetryAllDLQItems(ctx context.Context, userID string) (int64, error) {
	query := `SELECT id FROM sync_outbox WHERE status = 'dead'`
	var args []any
	if userID != "" {
		query += ` AND (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))`
		args = []any{userID, userID}
	}
	query += ` ORDER BY created_at, id`
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("dango: list dlq for retry: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("dango: read dlq retry ID: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("dango: read dlq retry IDs: %w", err)
	}
	rows.Close()
	var retried int64
	for _, id := range ids {
		if err := d.RetryOutboxItem(ctx, id); err != nil {
			return retried, fmt.Errorf("dango: retry dlq item %s: %w", id, err)
		}
		retried++
	}
	return retried, nil
}

var ErrEventProcessing = errors.New("synchronization is in progress; wait for its result before archiving")

// DeleteOutboxItem removes a task from the worker queue and retains a Deleted
// timeline record. It does not modify progress already written to a tracker.
func (d *DB) DeleteOutboxItem(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin event deletion: %w", err)
	}
	defer tx.Rollback()
	var processing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_outbox WHERE id=? AND status='processing')`, id).Scan(&processing); err != nil {
		return err
	}
	if processing {
		return ErrEventProcessing
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, 'deleted', retry_count, max_retries,
		last_error, NULL, created_at, CURRENT_TIMESTAMP
		FROM sync_outbox WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: archive deleted event %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_timeline SET status = 'deleted', next_retry_at = NULL,
		updated_at = CURRENT_TIMESTAMP WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: mark timeline event %s deleted: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: delete outbox item %s: %w", id, err)
	}
	return tx.Commit()
}

// DismissDLQ removes a user's dead tasks and retains their timeline history.
func (d *DB) DismissDLQ(ctx context.Context, userID string) (int64, error) {
	if strings.TrimSpace(userID) == "" {
		return 0, errors.New("dango: user is required to dismiss DLQ items")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("dango: begin DLQ dismissal: %w", err)
	}
	defer tx.Rollback()
	scope := `status = 'dead' AND (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))`
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, 'deleted', retry_count, max_retries,
		last_error, NULL, created_at, CURRENT_TIMESTAMP FROM sync_outbox WHERE `+scope, userID, userID)
	if err != nil {
		return 0, fmt.Errorf("dango: archive DLQ items: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE `+scope, userID, userID)
	if err != nil {
		return 0, fmt.Errorf("dango: dismiss DLQ items: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("dango: count dismissed DLQ items: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("dango: commit DLQ dismissal: %w", err)
	}
	return count, nil
}

// RejectedReviewTargets excludes decisions for this user's exact source episode
// from subsequent automatic matching. Other users and seasons are independent.
func (d *DB) RejectedReviewTargets(ctx context.Context, userID, sourceProvider, sourceID, targetProvider string, season, episode int, mediaTypes ...string) (map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT target_id, candidate_target_id,source_scope FROM user_reviews
		WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
		AND source_provider = ? AND source_id = ? AND target_provider = ?
		AND season = ? AND episode = ? AND status = 'rejected'`,
		userID, userID, sourceProvider, sourceID, targetProvider, season, episode)
	if err != nil {
		return nil, fmt.Errorf("dango: load rejected candidates: %w", err)
	}
	defer rows.Close()
	rejected := make(map[string]bool)
	for rows.Next() {
		var target, candidate, scope string
		if err := rows.Scan(&target, &candidate, &scope); err != nil {
			return nil, fmt.Errorf("dango: scan rejected candidate: %w", err)
		}
		if len(mediaTypes) > 0 && isReadingReviewScope(scope) && readingReviewClass(scope) != model.ReadingFormatClass(mediaTypes[0]) {
			continue
		}
		if target != "" {
			rejected[target] = true
		}
		if candidate != "" {
			rejected[candidate] = true
		}
	}
	return rejected, rows.Err()
}

func migrateAutomaticIdentitiesFromOverrides(sqlDB *sql.DB) error {
	// Legacy auto-matches without explicit identity_only flag on unscoped range: mark them first.
	if _, err := sqlDB.Exec(`
		UPDATE user_overrides
		SET source_scope = substr(source_scope, 1, length(source_scope) - 1) || ',"identity_only":true}'
		WHERE source_scope IN ('{"media_type":"anime"}', '{"media_type":"show"}', '{"media_type":"movie"}')
		  AND src_start = 1 AND src_end = 2147483647 AND target_range = '1-'
	`); err != nil {
		return fmt.Errorf("dango: tag legacy automatic identities: %w", err)
	}
	rows, err := sqlDB.Query(`
		SELECT id, user_id, source_provider, source_id, source_scope, target_provider, target_id, src_start, src_end, created_at
		FROM user_overrides
		WHERE source_scope LIKE '%"identity_only":true%'`)
	if err != nil {
		return fmt.Errorf("dango: query legacy automatic identities: %w", err)
	}
	type legacyRow struct {
		id, userID, srcProv, srcID, scope, tgtProv, tgtID string
		srcStart, srcEnd                                  int
		createdAt                                         time.Time
	}
	var toMigrate []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.id, &r.userID, &r.srcProv, &r.srcID, &r.scope, &r.tgtProv, &r.tgtID, &r.srcStart, &r.srcEnd, &r.createdAt); err != nil {
			rows.Close()
			return fmt.Errorf("dango: scan legacy automatic identity: %w", err)
		}
		toMigrate = append(toMigrate, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(toMigrate) == 0 {
		return nil
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range toMigrate {
		var scope struct {
			IdentityOnly bool   `json:"identity_only"`
			MediaType    string `json:"media_type"`
			SourceSeason *int   `json:"source_season"`
		}
		if json.Unmarshal([]byte(r.scope), &scope) != nil || !scope.IdentityOnly {
			continue
		}
		season := -1
		if scope.SourceSeason != nil {
			season = *scope.SourceSeason
		}
		if !(strings.EqualFold(scope.MediaType, "anime") && season < 0) && r.tgtID != "" {
			tgtProv := strings.ToLower(strings.TrimSpace(r.tgtProv))
			if tgtProv == "myanimelist" {
				tgtProv = "mal"
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO automatic_identity_cache
				(id, user_id, source_provider, source_id, media_type, source_season, target_provider, target_id, src_start, src_end, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.id, r.userID, strings.ToLower(strings.TrimSpace(r.srcProv)), r.srcID,
				scope.MediaType, season, tgtProv, r.tgtID, r.srcStart, r.srcEnd, r.createdAt); err != nil {
				return fmt.Errorf("dango: migrate automatic identity row: %w", err)
			}
		}
		if _, err := tx.Exec(`DELETE FROM user_overrides WHERE id = ?`, r.id); err != nil {
			return fmt.Errorf("dango: remove migrated automatic identity row: %w", err)
		}
	}
	return tx.Commit()
}

// CreateReview persists a new candidate review item.
func isReadingReviewScope(scope string) bool {
	var metadata struct {
		MediaType string `json:"media_type"`
	}
	return json.Unmarshal([]byte(scope), &metadata) == nil && model.IsReadingMediaType(metadata.MediaType)
}

func readingReviewClass(scope string) string {
	var metadata struct {
		MediaType string `json:"media_type"`
	}
	_ = json.Unmarshal([]byte(scope), &metadata)
	if class := model.ReadingFormatClass(metadata.MediaType); class != "" {
		return class
	}
	return strings.ToLower(metadata.MediaType)
}

func datesMatch(d1, d2 string) bool {
	d1 = strings.TrimSpace(d1)
	d2 = strings.TrimSpace(d2)
	if d1 == d2 {
		return true
	}
	if d1 == "" || d2 == "" {
		return false
	}
	t1, err1 := time.Parse(time.RFC3339Nano, d1)
	if err1 != nil {
		t1, err1 = time.Parse(time.RFC3339, d1)
	}
	t2, err2 := time.Parse(time.RFC3339Nano, d2)
	if err2 != nil {
		t2, err2 = time.Parse(time.RFC3339, d2)
	}
	if err1 == nil && err2 == nil {
		return t1.Equal(t2)
	}
	return false
}

type reviewCandidate struct {
	id             string
	status         string
	scope          string
	obsWatchedAt   string
	scopeWatchedAt string
	obsHistorical  int
}

func (d *DB) reconcileReviewCandidate(
	ctx context.Context,
	candidate *reviewCandidate,
	rev *model.ReviewItem,
	sourceKey, idempotencyKey, incomingDate string,
	incomingHistorical bool,
) error {
	if candidate == nil {
		return nil
	}

	var scopeMap map[string]any
	if strings.TrimSpace(candidate.scope) != "" {
		if err := json.Unmarshal([]byte(candidate.scope), &scopeMap); err != nil {
			return fmt.Errorf("dango: unmarshal review scope: %w", err)
		}
	}
	if scopeMap == nil {
		scopeMap = make(map[string]any)
	}

	if sourceKey == "" {
		if existingKey, ok := scopeMap["source_key"].(string); ok {
			sourceKey = strings.TrimSpace(existingKey)
		}
	}

	isHistorical := 0
	if candidate.obsHistorical == 1 || incomingHistorical {
		isHistorical = 1
	} else if h, ok := scopeMap["historical"].(bool); ok && h {
		isHistorical = 1
	}

	effectiveDate := incomingDate
	if effectiveDate == "" {
		effectiveDate = strings.TrimSpace(candidate.obsWatchedAt)
		if effectiveDate == "" {
			effectiveDate = strings.TrimSpace(candidate.scopeWatchedAt)
		}
	}
	var watchedArg any
	if effectiveDate != "" {
		watchedArg = effectiveDate
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin tx for review reconciliation: %w", err)
	}
	defer tx.Rollback()

	if incomingDate != "" && !datesMatch(candidate.scopeWatchedAt, incomingDate) {
		scopeMap["watched_at"] = incomingDate
		if idempotencyKey != "" {
			scopeMap["idempotency_key"] = idempotencyKey
		}
		updatedBytes, err := json.Marshal(scopeMap)
		if err != nil {
			return fmt.Errorf("dango: marshal review scope: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET source_scope = ? WHERE id = ?`, string(updatedBytes), candidate.id); err != nil {
			return fmt.Errorf("dango: update user review scope: %w", err)
		}
	}

	if candidate.obsHistorical == -1 || (incomingDate != "" && !datesMatch(candidate.obsWatchedAt, incomingDate)) {
		if candidate.obsHistorical == -1 && sourceKey != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(event_id) DO UPDATE SET
					watched_at = COALESCE(excluded.watched_at, sync_playback_observations.watched_at),
					historical = CASE WHEN sync_playback_observations.historical = 0 AND excluded.historical = 1 THEN 1 ELSE sync_playback_observations.historical END`,
				candidate.id, sourceKey, watchedArg, isHistorical); err != nil {
				return fmt.Errorf("dango: reconstruct playback observation: %w", err)
			}
		} else if incomingDate != "" {
			res, err := tx.ExecContext(ctx, `
				UPDATE sync_playback_observations
				SET watched_at = ?,
				    historical = CASE WHEN historical = 0 AND ? = 1 THEN 1 ELSE historical END
				WHERE event_id = ?`,
				watchedArg, isHistorical, candidate.id)
			if err != nil {
				return fmt.Errorf("dango: update playback observation date: %w", err)
			}
			if rows, _ := res.RowsAffected(); rows == 0 && sourceKey != "" {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
					VALUES (?, ?, ?, ?)
					ON CONFLICT(event_id) DO UPDATE SET
						watched_at = excluded.watched_at,
						historical = CASE WHEN sync_playback_observations.historical = 0 AND excluded.historical = 1 THEN 1 ELSE sync_playback_observations.historical END`,
					candidate.id, sourceKey, watchedArg, isHistorical); err != nil {
					return fmt.Errorf("dango: insert playback observation: %w", err)
				}
			}
		}
	}

	const pendingLinkedTaskSubquery = `
		SELECT so.id FROM sync_outbox so
		WHERE so.user_id = ?
		  AND so.tracker = ?
		  AND (so.idempotency_key = ? OR substr(so.idempotency_key, -length(':review:' || ?)) = ':review:' || ?)
		  AND so.status = 'pending'
		  AND NOT EXISTS (SELECT 1 FROM sync_undo_snapshots WHERE event_id = so.id)`

	if watchedArg != nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_playback_observations
			SET watched_at = ?,
			    historical = CASE WHEN historical = 0 AND ? = 1 THEN 1 ELSE historical END
			WHERE event_id IN (`+pendingLinkedTaskSubquery+`)
			  AND (watched_at IS NULL OR watched_at = '')`,
			watchedArg, isHistorical, rev.UserID, rev.TargetProvider, candidate.id, candidate.id, candidate.id); err != nil {
			return fmt.Errorf("dango: propagate date to pending outbox tasks: %w", err)
		}
	}

	if sourceKey != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
			SELECT so.id, ?, ?, ?
			FROM sync_outbox so
			WHERE so.user_id = ?
			  AND so.tracker = ?
			  AND (so.idempotency_key = ? OR substr(so.idempotency_key, -length(':review:' || ?)) = ':review:' || ?)
			  AND so.status = 'pending'
			  AND NOT EXISTS (SELECT 1 FROM sync_undo_snapshots WHERE event_id = so.id)
			  AND NOT EXISTS (SELECT 1 FROM sync_playback_observations spo WHERE spo.event_id = so.id)`,
			sourceKey, watchedArg, isHistorical, rev.UserID, rev.TargetProvider, candidate.id, candidate.id, candidate.id); err != nil {
			return fmt.Errorf("dango: reconstruct missing observation for pending outbox tasks: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit review reconciliation: %w", err)
	}
	return nil
}

// CreateReviewRecord persists a new candidate review item or returns the existing pending item ID.
// It returns (storedID, created, error).
func (d *DB) CreateReviewRecord(ctx context.Context, rev *model.ReviewItem) (string, bool, error) {
	if rev == nil {
		return "", false, errors.New("dango: cannot create nil review")
	}
	if rev.Season < 0 {
		rev.Season = 0
	}
	if rev.Episode < 0 {
		rev.Episode = 0
	}
	var scopeMeta struct {
		SourceKey       string `json:"source_key"`
		ConnectionID    string `json:"connection_id"`
		IdempotencyKey  string `json:"idempotency_key"`
		WatchedAt       string `json:"watched_at"`
		Historical      bool   `json:"historical"`
		UntypedScrobble bool   `json:"untyped_scrobble"`
	}
	_ = json.Unmarshal([]byte(rev.SourceScope), &scopeMeta)

	var existingID, existingStatus string
	var lookupErr error
	if isReadingReviewScope(rev.SourceScope) {
		rows, err := d.db.QueryContext(ctx, `SELECT id, source_scope FROM user_reviews WHERE user_id = ? AND target_provider = ? AND series_title = ? AND source_provider = ? AND source_id = ? AND status = 'pending' ORDER BY created_at`,
			rev.UserID, rev.TargetProvider, rev.SeriesTitle, rev.SourceProvider, rev.SourceID)
		if err != nil {
			return "", false, fmt.Errorf("dango: check duplicate reading review: %w", err)
		}
		lookupErr = sql.ErrNoRows
		for rows.Next() {
			var id, scope string
			if err := rows.Scan(&id, &scope); err != nil {
				rows.Close()
				return "", false, fmt.Errorf("dango: scan duplicate reading review: %w", err)
			}
			if isReadingReviewScope(scope) && readingReviewClass(scope) == readingReviewClass(rev.SourceScope) && readingScopeCycle(scope) == readingScopeCycle(rev.SourceScope) {
				existingID, existingStatus, lookupErr = id, "pending", nil
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false, fmt.Errorf("dango: scan duplicate reading review: %w", err)
		}
		rows.Close()
	} else if scopeMeta.SourceKey != "" {
		query := `
			SELECT ur.id, ur.status, ur.source_scope,
			       COALESCE(spo.watched_at, ''),
			       COALESCE(json_extract(ur.source_scope, '$.watched_at'), ''),
			       COALESCE(spo.historical, -1)
			FROM user_reviews ur
			LEFT JOIN sync_playback_observations spo ON spo.event_id = ur.id
			WHERE ur.user_id = ?
			  AND ur.target_provider = ?
			  AND ur.source_provider = ?
			  AND ur.source_id = ?
			  AND ur.season = ?
			  AND ur.episode = ?
			  AND (
			    json_extract(ur.source_scope, '$.source_key') = ?
			    OR spo.source_key = ?
			  )`
		args := []any{
			rev.UserID, rev.TargetProvider, rev.SourceProvider, rev.SourceID,
			rev.Season, rev.Episode, scopeMeta.SourceKey, scopeMeta.SourceKey,
		}
		if scopeMeta.ConnectionID != "" {
			query += `
			  AND (
			    json_extract(ur.source_scope, '$.connection_id') = ?
			    OR json_extract(ur.source_scope, '$.connection_id') IS NULL
			    OR json_extract(ur.source_scope, '$.connection_id') = ''
			  )`
			args = append(args, scopeMeta.ConnectionID)
		}
		query += `
			ORDER BY ur.created_at DESC`

		rows, err := d.db.QueryContext(ctx, query, args...)
		if err != nil {
			return "", false, fmt.Errorf("dango: query candidate reviews: %w", err)
		}
		var candidates []reviewCandidate
		for rows.Next() {
			var c reviewCandidate
			if err := rows.Scan(&c.id, &c.status, &c.scope, &c.obsWatchedAt, &c.scopeWatchedAt, &c.obsHistorical); err != nil {
				rows.Close()
				return "", false, fmt.Errorf("dango: scan candidate review: %w", err)
			}
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false, fmt.Errorf("dango: iterate candidate reviews: %w", err)
		}
		rows.Close()

		incomingDate := strings.TrimSpace(scopeMeta.WatchedAt)
		var exactMatch *reviewCandidate
		var repairCandidate *reviewCandidate
		var enrichCandidate *reviewCandidate

		for i := range candidates {
			c := &candidates[i]
			obsDate := strings.TrimSpace(c.obsWatchedAt)
			scopeDate := strings.TrimSpace(c.scopeWatchedAt)

			if datesMatch(obsDate, incomingDate) && datesMatch(scopeDate, incomingDate) {
				exactMatch = c
				break
			}
			if incomingDate != "" && (datesMatch(obsDate, incomingDate) || datesMatch(scopeDate, incomingDate)) && repairCandidate == nil {
				repairCandidate = c
				break
			}
			if incomingDate != "" && obsDate == "" && scopeDate == "" && enrichCandidate == nil {
				enrichCandidate = c
			}
		}

		selected := exactMatch
		if selected == nil {
			selected = repairCandidate
		}
		if selected == nil {
			selected = enrichCandidate
		}
		if selected == nil && incomingDate == "" && len(candidates) > 0 {
			selected = &candidates[0]
		}

		if selected != nil {
			if err := d.reconcileReviewCandidate(ctx, selected, rev, scopeMeta.SourceKey, scopeMeta.IdempotencyKey, incomingDate, scopeMeta.Historical); err != nil {
				return "", false, err
			}
			existingID = selected.id
			existingStatus = selected.status
			lookupErr = nil
		} else {
			lookupErr = sql.ErrNoRows
		}
	} else {
		lookupErr = d.db.QueryRowContext(ctx, `
			SELECT id, status FROM user_reviews
			WHERE user_id = ?
			  AND target_provider = ?
			  AND series_title = ?
			  AND source_provider = ?
			  AND source_id = ?
			  AND season = ?
			  AND episode = ?
			  AND status = 'pending'
			LIMIT 1`,
			rev.UserID, rev.TargetProvider, rev.SeriesTitle, rev.SourceProvider, rev.SourceID,
			rev.Season, rev.Episode,
		).Scan(&existingID, &existingStatus)
	}
	if lookupErr == nil {
		if scopeMeta.UntypedScrobble {
			if _, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET source_scope=?, proposed_src_range=?, target_range=?, proposed_target_range=?
				WHERE id=? AND episode<=? AND json_extract(source_scope, '$.untyped_scrobble')=1`,
				rev.SourceScope, rev.ProposedSrcRange, rev.TargetRange, rev.ProposedTargetRange, existingID, rev.Episode); err != nil {
				return "", false, fmt.Errorf("dango: retain untyped review progress: %w", err)
			}
		}
		if isReadingReviewScope(rev.SourceScope) {
			if _, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET source_scope = CASE WHEN ? > episode THEN ? ELSE source_scope END, episode = MAX(episode, ?) WHERE id = ?`, rev.Episode, rev.SourceScope, rev.Episode, existingID); err != nil {
				return "", false, fmt.Errorf("dango: update novel review chapter: %w", err)
			}
		}
		if existingStatus == "pending" && (rev.TargetID != "" || rev.CandidateTargetID != "") {
			if _, updateErr := d.db.ExecContext(ctx, `
				UPDATE user_reviews SET
					target_id = CASE WHEN target_id = '' THEN ? ELSE target_id END,
					candidate_target_id = CASE WHEN candidate_target_id = '' THEN ? ELSE candidate_target_id END,
					target_title = CASE WHEN target_title = '' THEN ? ELSE target_title END,
					candidate_title = CASE WHEN candidate_title = '' THEN ? ELSE candidate_title END,
					candidate_year = CASE WHEN candidate_year = 0 THEN ? ELSE candidate_year END,
					confidence = CASE WHEN confidence < ? THEN ? ELSE confidence END
				WHERE id = ? AND status = 'pending'`,
				rev.TargetID, rev.CandidateTargetID, rev.TargetTitle, rev.CandidateTitle,
				rev.CandidateYear, rev.Confidence, rev.Confidence, existingID); updateErr != nil {
				return "", false, fmt.Errorf("dango: update existing review candidate: %w", updateErr)
			}
		}
		return existingID, false, nil
	} else if !errors.Is(lookupErr, sql.ErrNoRows) {
		return "", false, fmt.Errorf("dango: check duplicate review: %w", lookupErr)
	}
	if rev.ID == "" {
		rev.ID = uuid.NewString()
	}
	if rev.Status == "" {
		rev.Status = "pending"
	}
	if rev.CreatedAt.IsZero() {
		rev.CreatedAt = time.Now().UTC()
	}
	if rev.CandidateTargetID == "" {
		rev.CandidateTargetID = rev.TargetID
	}
	if rev.CandidateTitle == "" {
		rev.CandidateTitle = rev.TargetTitle
	}
	if rev.ProposedTargetRange == "" && (rev.TargetID != "" || rev.CandidateTargetID != "") {
		rev.ProposedTargetRange = rev.TargetRange
	}
	if rev.ProposedSrcRange == "" {
		rev.ProposedSrcRange = "1-"
	}
	if rev.TargetRange == "" && (rev.TargetID != "" || rev.CandidateTargetID != "") {
		rev.TargetRange = rev.ProposedTargetRange
	}

	query := `
		INSERT INTO user_reviews (
			id, user_id, series_title, source_provider, source_id, source_scope,
			season, episode, target_provider, target_id, candidate_target_id,
			target_title, candidate_title, candidate_year, proposed_src_range,
			proposed_target_range, target_range, confidence, status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := d.db.ExecContext(ctx, query,
		rev.ID, rev.UserID, rev.SeriesTitle, rev.SourceProvider, rev.SourceID, rev.SourceScope,
		rev.Season, rev.Episode, rev.TargetProvider, rev.TargetID, rev.CandidateTargetID,
		rev.TargetTitle, rev.CandidateTitle, rev.CandidateYear, rev.ProposedSrcRange,
		rev.ProposedTargetRange, rev.TargetRange, rev.Confidence, rev.Status, rev.CreatedAt,
	)
	if err != nil {
		return "", false, fmt.Errorf("dango: create review: %w", err)
	}
	return rev.ID, true, nil
}

func (d *DB) CreateReview(ctx context.Context, rev *model.ReviewItem) error {
	id, _, err := d.CreateReviewRecord(ctx, rev)
	if err == nil && id != "" && rev != nil {
		rev.ID = id
	}
	return err
}

// ResolvePendingEpisodeReview marks a pending mapping review as resolved when
// the same user/tracker/event is later queued with a valid catalog mapping.
func (d *DB) ResolvePendingEpisodeReview(ctx context.Context, userID, tracker, idempotencyKey string) error {
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	if userID == "" || tracker == "" || idempotencyKey == "" {
		return nil
	}
	pattern := `%"idempotency_key":"` + idempotencyKey + `"%`
	_, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET status = 'resolved'
		WHERE user_id = ? AND target_provider = ? AND status = 'pending' AND source_scope LIKE ?`, userID, tracker, pattern)
	if err != nil {
		return fmt.Errorf("dango: resolve stale episode review: %w", err)
	}
	return nil
}

// GetReviews retrieves ambiguous candidate matches awaiting approval.
func (d *DB) GetReviews(ctx context.Context, userID string) ([]model.ReviewItem, error) {
	var query string
	var args []any

	if userID != "" {
		query = `
			SELECT r.id, r.user_id, COALESCE(u.username, ''), r.series_title, r.source_provider, r.source_id, r.source_scope,
			       r.season, r.episode, r.target_provider, r.target_id, r.candidate_target_id,
			       r.target_title, r.candidate_title, r.candidate_year, r.proposed_src_range,
			       r.proposed_target_range, r.target_range, r.confidence, r.status, r.created_at
			FROM user_reviews r LEFT JOIN users u ON u.id = r.user_id
			WHERE r.status = 'pending' AND (r.user_id = ? OR r.user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY r.created_at DESC`
		args = []any{userID, userID}
	} else {
		query = `
			SELECT r.id, r.user_id, COALESCE(u.username, ''), r.series_title, r.source_provider, r.source_id, r.source_scope,
			       r.season, r.episode, r.target_provider, r.target_id, r.candidate_target_id,
			       r.target_title, r.candidate_title, r.candidate_year, r.proposed_src_range,
			       r.proposed_target_range, r.target_range, r.confidence, r.status, r.created_at
			FROM user_reviews r LEFT JOIN users u ON u.id = r.user_id
			WHERE r.status = 'pending'
			ORDER BY r.created_at DESC`
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get reviews: %w", err)
	}
	defer rows.Close()

	var items []model.ReviewItem
	for rows.Next() {
		var rev model.ReviewItem
		if err := rows.Scan(
			&rev.ID, &rev.UserID, &rev.Username, &rev.SeriesTitle, &rev.SourceProvider, &rev.SourceID, &rev.SourceScope,
			&rev.Season, &rev.Episode, &rev.TargetProvider, &rev.TargetID, &rev.CandidateTargetID,
			&rev.TargetTitle, &rev.CandidateTitle, &rev.CandidateYear, &rev.ProposedSrcRange,
			&rev.ProposedTargetRange, &rev.TargetRange, &rev.Confidence, &rev.Status, &rev.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan review: %w", err)
		}
		if rev.CandidateTargetID == "" {
			rev.CandidateTargetID = rev.TargetID
		}
		if rev.CandidateTitle == "" {
			rev.CandidateTitle = rev.TargetTitle
		}
		if rev.ProposedTargetRange == "" {
			rev.ProposedTargetRange = rev.TargetRange
		}
		if rev.TargetRange == "" {
			rev.TargetRange = rev.ProposedTargetRange
		}
		items = append(items, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	preferred := make(map[string]int)
	maxChapter := make(map[string]int)
	for i, rev := range items {
		if !isReadingReviewScope(rev.SourceScope) {
			continue
		}
		key := rev.UserID + "|" + rev.TargetProvider + "|" + rev.SourceProvider + "|" + rev.SourceID + "|" + rev.SeriesTitle + "|" + readingReviewClass(rev.SourceScope) + "|" + readingScopeCycle(rev.SourceScope)
		if rev.Episode > maxChapter[key] {
			maxChapter[key] = rev.Episode
		}
		if prior, exists := preferred[key]; !exists ||
			(rev.CandidateTargetID != "" && items[prior].CandidateTargetID == "") ||
			(rev.CandidateTargetID == items[prior].CandidateTargetID && rev.Episode > items[prior].Episode) {
			preferred[key] = i
		}
	}
	visible := items[:0]
	for i, rev := range items {
		if isReadingReviewScope(rev.SourceScope) {
			key := rev.UserID + "|" + rev.TargetProvider + "|" + rev.SourceProvider + "|" + rev.SourceID + "|" + rev.SeriesTitle + "|" + readingReviewClass(rev.SourceScope) + "|" + readingScopeCycle(rev.SourceScope)
			if preferred[key] != i {
				continue
			}
			rev.Episode = maxChapter[key]
		}
		visible = append(visible, rev)
	}
	return visible, nil
}

// GetReviewByID returns one review record, including resolved records used by approval flows.
func (d *DB) GetReviewByID(ctx context.Context, id string) (*model.ReviewItem, error) {
	var rev model.ReviewItem
	err := d.db.QueryRowContext(ctx, `
		SELECT id, user_id, series_title, source_provider, source_id, source_scope,
		       season, episode, target_provider, target_id, candidate_target_id,
		       target_title, candidate_title, candidate_year, proposed_src_range,
		       proposed_target_range, target_range, confidence, status, created_at
		FROM user_reviews WHERE id = ?`, id).Scan(
		&rev.ID, &rev.UserID, &rev.SeriesTitle, &rev.SourceProvider, &rev.SourceID, &rev.SourceScope,
		&rev.Season, &rev.Episode, &rev.TargetProvider, &rev.TargetID, &rev.CandidateTargetID,
		&rev.TargetTitle, &rev.CandidateTitle, &rev.CandidateYear, &rev.ProposedSrcRange,
		&rev.ProposedTargetRange, &rev.TargetRange, &rev.Confidence, &rev.Status, &rev.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get review %s: %w", id, err)
	}
	return &rev, nil
}

// ApproveReview marks a candidate match as approved, registers an override rule,
// and optionally approves sibling candidates for the same series and season.
func (d *DB) ApproveReview(ctx context.Context, id, targetRange string, approveSiblings bool) error {
	return d.ApproveReviewWithMapping(ctx, id, "", "", targetRange, nil, approveSiblings)
}

// ApproveReviewWithMapping applies the user's selected target ID and episode
// mapping, then stores it as a scoped override for future matching events.
func (d *DB) ApproveReviewWithMapping(ctx context.Context, id, targetID, sourceRange, targetRange string, targetSeason *int, approveSiblings bool) error {
	return d.ApproveReviewWithMediaType(ctx, id, targetID, sourceRange, targetRange, targetSeason, approveSiblings, "")
}

var ErrVideoReviewConflict = errors.New("video format cannot be applied to this review or episode history batch")

// ApproveReviewWithMediaType records a missing source type in the same transaction as approval.
func (d *DB) ApproveReviewWithMediaType(ctx context.Context, id, targetID, sourceRange, targetRange string, targetSeason *int, approveSiblings bool, selectedType string) error {
	return d.ApproveReviewWithFormat(ctx, id, targetID, sourceRange, targetRange, targetSeason, approveSiblings, selectedType, "")
}

func (d *DB) ApproveReviewWithFormat(ctx context.Context, id, targetID, sourceRange, targetRange string, targetSeason *int, approveSiblings bool, selectedType, videoFormat string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin review approval: %w", err)
	}
	defer tx.Rollback()

	var rev model.ReviewItem
	query := `
		SELECT id, user_id, series_title, source_provider, source_id, source_scope,
		       season, episode, target_provider, target_id, candidate_target_id,
		       target_title, candidate_title, candidate_year, proposed_src_range,
		       proposed_target_range, target_range, confidence, status, created_at
		FROM user_reviews
		WHERE id = ?`
	err = tx.QueryRowContext(ctx, query, id).Scan(
		&rev.ID, &rev.UserID, &rev.SeriesTitle, &rev.SourceProvider, &rev.SourceID, &rev.SourceScope,
		&rev.Season, &rev.Episode, &rev.TargetProvider, &rev.TargetID, &rev.CandidateTargetID,
		&rev.TargetTitle, &rev.CandidateTitle, &rev.CandidateYear, &rev.ProposedSrcRange,
		&rev.ProposedTargetRange, &rev.TargetRange, &rev.Confidence, &rev.Status, &rev.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: find review candidate %s: %w", id, err)
	}
	if rev.Status != "pending" {
		return errors.New("review is no longer pending")
	}
	if strings.TrimSpace(targetID) != "" {
		rev.TargetID = strings.TrimSpace(targetID)
	}
	if rev.TargetID == "" || rev.TargetID == "0" {
		return errors.New("dango: a target ID is required before approving this review")
	}
	if isNumericTracker(rev.TargetProvider) {
		val, err := strconv.Atoi(rev.TargetID)
		if err != nil || val <= 0 {
			return errors.New("dango: a valid positive target ID is required before approving this review")
		}
	}
	if strings.TrimSpace(sourceRange) != "" {
		rev.ProposedSrcRange = strings.TrimSpace(sourceRange)
	}

	if targetRange != "" {
		rev.TargetRange = targetRange
	}
	if videoFormat == "movie" && rev.TargetRange == "" {
		rev.TargetRange = "1"
	}
	if rev.TargetRange == "" {
		return errors.New("dango: a target episode range is required before approving this review")
	}
	var scope map[string]any
	if json.Unmarshal([]byte(rev.SourceScope), &scope) != nil || scope == nil {
		scope = make(map[string]any)
	}
	if missing, _ := scope["missing_media_type"].(bool); missing {
		if !model.IsConcreteMediaType(selectedType) {
			return errors.New("dango: select a media type before approving this review")
		}
		if scope["media_type"] == "reading" && !model.IsReadingMediaType(selectedType) {
			return errors.New("dango: reading reviews require an explicit reading format")
		}
		scope["media_type"] = selectedType
		scope["missing_media_type"] = false
	}
	key, _ := scope["idempotency_key"].(string)
	if rev.TargetProvider == "trakt" && scope["media_type"] == "anime" && strings.HasPrefix(key, model.DirectVideoKeyPrefix) && scope["video_format"] == "" && videoFormat == "" {
		return ErrVideoReviewConflict
	}
	if videoFormat != "" {
		if rev.Status != "pending" || scope["media_type"] != "anime" || rev.TargetProvider != "trakt" || (videoFormat != "series" && videoFormat != "movie") {
			return ErrVideoReviewConflict
		}
		if known, _ := scope["video_format"].(string); known != "" && known != videoFormat {
			return ErrVideoReviewConflict
		}
		key, _ := scope["idempotency_key"].(string)
		var eventID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM sync_outbox WHERE user_id=? AND tracker=? AND idempotency_key=? AND status='review'`, rev.UserID, rev.TargetProvider, key).Scan(&eventID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrVideoReviewConflict
			}
			return err
		}
		if videoFormat == "movie" {
			if err := prepareReviewedMovie(ctx, tx, eventID); err != nil {
				return err
			}
			if rev.Episode != 1 || rev.Season != 1 {
				return ErrVideoReviewConflict
			}
			rev.ProposedSrcRange, rev.TargetRange = "1", "1"
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO sync_video_formats(event_id,video_format) VALUES(?,?) ON CONFLICT(event_id) DO UPDATE SET video_format=excluded.video_format WHERE video_format=excluded.video_format`, eventID, videoFormat)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrVideoReviewConflict
		}
		scope["video_format"] = videoFormat
	}
	if _, ok := scope["source_season"]; !ok && rev.Season > 0 {
		scope["source_season"] = rev.Season
	}
	if targetSeason != nil {
		scope["target_season"] = *targetSeason
	}
	reviewScope, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("dango: encode target season for review: %w", err)
	}
	rev.SourceScope = string(reviewScope)
	srcStart, srcEnd, err := parseEpisodeRange(rev.ProposedSrcRange)
	if err != nil {
		return fmt.Errorf("dango: invalid source episode range: %w", err)
	}
	if _, _, err := parseEpisodeRange(rev.TargetRange); err != nil {
		return fmt.Errorf("dango: invalid target episode range: %w", err)
	}

	// 1. Mark review approved
	if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET status = 'approved', target_id = ?, candidate_target_id = ?, source_scope = ?, proposed_src_range = ?, target_range = ?, proposed_target_range = ? WHERE id = ?`,
		rev.TargetID, rev.TargetID, rev.SourceScope, rev.ProposedSrcRange, rev.TargetRange, rev.TargetRange, id); err != nil {
		return fmt.Errorf("dango: mark review approved: %w", err)
	}

	// 2. Insert into user_overrides
	sourceProvider := rev.SourceProvider
	sourceID := rev.SourceID
	if prefix, val, ok := strings.Cut(strings.TrimSpace(sourceID), ":"); ok && val != "" && sourceProvider != "reading-pair" {
		sourceProvider = strings.ToLower(prefix)
		sourceID = val
	}
	ov := &model.OverrideRule{
		ID:             rev.ID,
		UserID:         rev.UserID,
		SourceProvider: sourceProvider,
		SourceID:       sourceID,
		SourceScope:    rev.SourceScope,
		TargetProvider: trackerIDPrefixForReview(rev.TargetProvider),
		TargetID:       rev.TargetID,
		SrcStart:       srcStart,
		SrcEnd:         srcEnd,
		TargetRange:    rev.TargetRange,
		CreatedAt:      time.Now().UTC(),
	}
	if videoFormat == "movie" {
		scope["media_type"] = "movie"
		encoded, err := json.Marshal(scope)
		if err != nil {
			return err
		}
		ov.SourceScope = string(encoded)
	}
	if ov.ID == "" {
		ov.ID = uuid.NewString()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_overrides (
		id, user_id, source_provider, source_id, source_scope,
		target_provider, target_id, src_start, src_end, target_range, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ov.ID, ov.UserID, ov.SourceProvider, ov.SourceID, ov.SourceScope,
		ov.TargetProvider, ov.TargetID, ov.SrcStart, ov.SrcEnd, ov.TargetRange, ov.CreatedAt); err != nil {
		return fmt.Errorf("dango: create override from review: %w", err)
	}
	if mediaType, _ := scope["media_type"].(string); strings.TrimSpace(mediaType) != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_review_resumptions(review_id) VALUES (?) ON CONFLICT(review_id) DO NOTHING`, rev.ID); err != nil {
			return fmt.Errorf("dango: persist review resumption: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit review approval: %w", err)
	}

	// 3. Approve sibling reviews if requested
	if approveSiblings {
		siblingQuery := `SELECT id, target_range,source_scope FROM user_reviews WHERE user_id = ? AND series_title = ? AND source_provider = ? AND source_id = ? AND target_provider = ? AND season = ? AND status = 'pending' AND id <> ? AND COALESCE(candidate_target_id, '') <> '' AND candidate_target_id <> '0'`
		rows, err := d.db.QueryContext(ctx, siblingQuery, rev.UserID, rev.SeriesTitle, rev.SourceProvider, rev.SourceID, rev.TargetProvider, rev.Season, rev.ID)
		if err == nil {
			type sibling struct {
				id          string
				targetRange string
			}
			var sibs []sibling
			for rows.Next() {
				var s sibling
				var siblingScope string
				if err := rows.Scan(&s.id, &s.targetRange, &siblingScope); err == nil && (!isReadingReviewScope(rev.SourceScope) || readingReviewClass(siblingScope) == readingReviewClass(rev.SourceScope)) {
					sibs = append(sibs, s)
				}
			}
			rows.Close()
			for _, sib := range sibs {
				_ = d.ApproveReview(ctx, sib.id, sib.targetRange, false)
			}
		}
	}

	return nil
}

func isNumericTracker(tracker string) bool {
	switch strings.ToLower(strings.TrimSpace(tracker)) {
	case "simkl", "mal", "myanimelist", "anilist":
		return true
	default:
		return false
	}
}

func parseEpisodeRange(value string) (int, int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, errors.New("range is empty")
	}
	parts := strings.Split(value, "-")
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	if len(parts) == 1 {
		return start, start, nil
	}
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	endText := strings.TrimSpace(parts[1])
	if endText == "" {
		return start, 2147483647, nil
	}
	end, err := strconv.Atoi(endText)
	if err != nil || end < start {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	return start, end, nil
}

// ApproveAllReviews approves all pending review candidates.
func (d *DB) ApproveAllReviews(ctx context.Context, userID string) (int64, error) {
	items, err := d.GetReviews(ctx, userID)
	if err != nil {
		return 0, err
	}
	var count int64
	var approvalErrors []error
	for _, it := range items {
		var scope struct {
			MissingMediaType bool `json:"missing_media_type"`
		}
		_ = json.Unmarshal([]byte(it.SourceScope), &scope)
		if scope.MissingMediaType {
			continue
		}
		if IsWatchlistImportReview(&it) {
			continue
		}
		if ReviewEpisodeSuggestion(&it) != nil {
			continue
		}
		if it.CandidateTargetID == "" || it.CandidateTargetID == "0" {
			continue
		}
		if isNumericTracker(it.TargetProvider) {
			val, err := strconv.Atoi(it.CandidateTargetID)
			if err != nil || val <= 0 {
				continue
			}
		}
		if err := d.ApproveReviewWithMapping(ctx, it.ID, it.CandidateTargetID, "", it.TargetRange, nil, false); err != nil {
			approvalErrors = append(approvalErrors, fmt.Errorf("review %s: %w", it.ID, err))
		} else {
			count++
		}
	}
	return count, errors.Join(approvalErrors...)
}

// RejectReview marks a candidate match as rejected.
func (d *DB) RejectReview(ctx context.Context, id string) error {
	return d.rejectReviewAndEvents(ctx, id)
}

// ============================================================================
// User API Tokens & Scrobble Integrations
// ============================================================================

// GetUserTokens retrieves all API tokens created by a user.
func (d *DB) GetUserTokens(ctx context.Context, userID string) ([]model.UserToken, error) {
	query := `
		SELECT token_hash, user_id, name, token_prefix, last_used_at, created_at
		FROM user_tokens
		WHERE user_id = ?
		ORDER BY created_at DESC`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: get user tokens: %w", err)
	}
	defer rows.Close()

	tokens := make([]model.UserToken, 0)
	for rows.Next() {
		var t model.UserToken
		var lastUsed sql.NullTime
		if err := rows.Scan(&t.TokenHash, &t.UserID, &t.Name, &t.TokenPrefix, &lastUsed, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("dango: scan user token: %w", err)
		}
		if lastUsed.Valid {
			t.LastUsedAt = &lastUsed.Time
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

// CreateUserToken saves a new hashed user API token.
func (d *DB) CreateUserToken(ctx context.Context, t *model.UserToken) error {
	query := `
		INSERT INTO user_tokens (token_hash, user_id, name, token_prefix, created_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)`
	_, err := d.db.ExecContext(ctx, query, t.TokenHash, t.UserID, t.Name, t.TokenPrefix)
	if err != nil {
		return fmt.Errorf("dango: create user token: %w", err)
	}
	return nil
}

// DeleteUserToken removes a user API token by hash for a given user.
func (d *DB) DeleteUserToken(ctx context.Context, userID, tokenHash string) error {
	query := `DELETE FROM user_tokens WHERE user_id = ? AND token_hash = ?`
	res, err := d.db.ExecContext(ctx, query, userID, tokenHash)
	if err != nil {
		return fmt.Errorf("dango: delete user token: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: delete user token affected rows: %w", err)
	}
	if rows == 0 {
		return errors.New("token not found")
	}
	return nil
}

// GetUserByTokenHash resolves an active user via their API token hash.
func (d *DB) GetUserByTokenHash(ctx context.Context, tokenHash string) (*model.User, error) {
	query := `
		SELECT u.id, u.username, u.display_name, u.password_hash, u.role, u.plex_user, u.enabled, u.must_change_password, u.created_at, u.updated_at
		FROM users u
		INNER JOIN user_tokens ut ON u.id = ut.user_id
		WHERE ut.token_hash = ? AND u.enabled = 1`
	var u model.User
	var enabledInt, mustChangeInt int
	var pwHash sql.NullString
	err := d.db.QueryRowContext(ctx, query, tokenHash).Scan(
		&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get user by token hash: %w", err)
	}
	u.Enabled = enabledInt == 1
	u.MustChangePassword = mustChangeInt == 1
	if pwHash.Valid {
		u.PasswordHash = pwHash.String
	}
	return &u, nil
}

// TouchUserToken updates last_used_at for an API token.
func (d *DB) TouchUserToken(ctx context.Context, tokenHash string) error {
	query := `UPDATE user_tokens SET last_used_at = CURRENT_TIMESTAMP WHERE token_hash = ?`
	_, err := d.db.ExecContext(ctx, query, tokenHash)
	if err != nil {
		return fmt.Errorf("dango: touch user token: %w", err)
	}
	return nil
}

// ErrInvalidOrExpiredPin is returned when a pairing PIN does not exist, has expired, or cannot be claimed.
var ErrInvalidOrExpiredPin = errors.New("invalid or expired pairing PIN")

// ErrPinCollision is returned when a generated pairing PIN hash already exists.
var ErrPinCollision = errors.New("pairing PIN collision")

// CreateUserTokenPin stores a hashed single-use pairing PIN, pruning expired PINs
// and keeping at most 5 active PINs per user.
func (d *DB) CreateUserTokenPin(ctx context.Context, userID, pinHash, name string, now, expiresAt time.Time) error {
	now = now.UTC()
	expiresAt = expiresAt.UTC()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin create user token pin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE expires_at <= ?`, now); err != nil {
		return fmt.Errorf("dango: prune expired user token pins: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM user_token_pins
		WHERE user_id = ? AND pin_hash NOT IN (
			SELECT pin_hash FROM user_token_pins
			WHERE user_id = ?
			ORDER BY created_at DESC, rowid DESC
			LIMIT 4
		)`, userID, userID); err != nil {
		return fmt.Errorf("dango: bound active user token pins: %w", err)
	}

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM user_token_pins WHERE pin_hash = ?`, pinHash).Scan(&exists)
	if err == nil {
		return ErrPinCollision
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("dango: check user token pin collision: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_token_pins (pin_hash, user_id, name, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)`, pinHash, userID, name, expiresAt, now); err != nil {
		return fmt.Errorf("dango: insert user token pin: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit user token pin: %w", err)
	}
	return nil
}

// ClaimUserTokenPin atomically consumes an active pairing PIN and mints a personal API token.
func (d *DB) ClaimUserTokenPin(ctx context.Context, pinHash, fallbackName, tokenHash, tokenPrefix string, now time.Time) (*model.UserToken, string, error) {
	now = now.UTC()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", fmt.Errorf("dango: begin claim user token pin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE expires_at <= ?`, now); err != nil {
		return nil, "", fmt.Errorf("dango: prune expired user token pins on claim: %w", err)
	}

	var (
		userID        string
		pinName       string
		username      string
		enabledInt    int
		mustChangeInt int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT p.user_id, p.name, u.username, u.enabled, u.must_change_password
		FROM user_token_pins p
		INNER JOIN users u ON u.id = p.user_id
		WHERE p.pin_hash = ? AND p.expires_at > ?`, pinHash, now).Scan(&userID, &pinName, &username, &enabledInt, &mustChangeInt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrInvalidOrExpiredPin
	}
	if err != nil {
		return nil, "", fmt.Errorf("dango: lookup user token pin: %w", err)
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE pin_hash = ?`, pinHash)
	if err != nil {
		return nil, "", fmt.Errorf("dango: consume user token pin: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, "", fmt.Errorf("dango: check consumed user token pin: %w", err)
	}
	if affected != 1 {
		return nil, "", ErrInvalidOrExpiredPin
	}

	if enabledInt != 1 || mustChangeInt == 1 {
		if err := tx.Commit(); err != nil {
			return nil, "", fmt.Errorf("dango: commit burned user token pin: %w", err)
		}
		return nil, "", ErrInvalidOrExpiredPin
	}

	tokenName := strings.TrimSpace(pinName)
	if tokenName == "" {
		tokenName = strings.TrimSpace(fallbackName)
	}
	if tokenName == "" {
		tokenName = "KOReader"
	}
	if runes := []rune(tokenName); len(runes) > 80 {
		tokenName = string(runes[:80])
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_tokens (token_hash, user_id, name, token_prefix, created_at)
		VALUES (?, ?, ?, ?, ?)`, tokenHash, userID, tokenName, tokenPrefix, now); err != nil {
		return nil, "", fmt.Errorf("dango: insert token from pairing pin: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("dango: commit claimed user token pin: %w", err)
	}

	return &model.UserToken{
		TokenHash:   tokenHash,
		UserID:      userID,
		Name:        tokenName,
		TokenPrefix: tokenPrefix,
		CreatedAt:   now,
	}, username, nil
}

// GetPosterURLByTrackerID queries library_entries for a stored poster URL matching tracker & id.
func (d *DB) GetPosterURLByTrackerID(ctx context.Context, tracker, id string) (string, error) {
	var query string
	switch strings.ToLower(tracker) {
	case "anilist":
		query = `SELECT poster_url FROM library_entries WHERE anilist_id = ? AND poster_url != '' LIMIT 1`
	case "mal", "myanimelist":
		query = `SELECT poster_url FROM library_entries WHERE mal_id = ? AND poster_url != '' LIMIT 1`
	case "tvdb":
		query = `SELECT poster_url FROM library_entries WHERE tvdb_id = ? AND poster_url != '' LIMIT 1`
	case "tmdb":
		query = `SELECT poster_url FROM library_entries WHERE tmdb_id = ? AND poster_url != '' LIMIT 1`
	case "imdb":
		query = `SELECT poster_url FROM library_entries WHERE imdb_id = ? AND poster_url != '' LIMIT 1`
	default:
		return "", nil
	}
	var posterURL string
	err := d.db.QueryRowContext(ctx, query, id).Scan(&posterURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return posterURL, nil
}

// GetPosterURLByTitle queries library_entries for a stored poster URL matching title.
func (d *DB) GetPosterURLByTitle(ctx context.Context, title string) (string, error) {
	if strings.TrimSpace(title) == "" {
		return "", nil
	}
	query := `SELECT poster_url FROM library_entries WHERE (LOWER(title) = LOWER(?) OR LOWER(original_title) = LOWER(?)) AND poster_url != '' LIMIT 1`
	var posterURL string
	err := d.db.QueryRowContext(ctx, query, title, title).Scan(&posterURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return posterURL, err
}

// GetLibraryPosterReferenceByTitle finds the user's library entry used by the
// Media Library poster proxy, even when poster_url itself is empty.
func (d *DB) GetLibraryPosterReferenceByTitle(ctx context.Context, userID, title string) (string, string, error) {
	return d.GetLibraryPosterReference(ctx, userID, title, "")
}

// GetSourceTitlesByIdentity returns titles only for an exact, profile-scoped catalog ID.
func (d *DB) GetSourceTitlesByIdentity(ctx context.Context, userID, mediaID, mediaType, format string) (string, string, error) {
	if mediaType == "movie" {
		format = "movie"
	}
	if mediaType == "show" || mediaType == "series" {
		format = "series"
	}
	if format == "movie" || format == "series" {
		var title, original string
		err := d.db.QueryRowContext(ctx, `SELECT title,original_title FROM library_source_titles WHERE user_id=? AND source_id=? AND video_format=?`, userID, mediaID, format).Scan(&title, &original)
		if !errors.Is(err, sql.ErrNoRows) {
			return title, original, err
		}
	}
	prefix, value, ok := strings.Cut(strings.TrimSpace(mediaID), ":")
	if !ok || value == "" || userID == "" {
		return "", "", nil
	}
	column := map[string]string{"tvdb": "tvdb_id", "tmdb": "tmdb_id", "imdb": "imdb_id"}[strings.ToLower(prefix)]
	if column == "" {
		return "", "", nil
	}
	filter := ""
	switch strings.ToLower(mediaType) {
	case "movie":
		filter = " AND media_type = 'movie'"
	case "anime":
		// A legacy category alone cannot establish the numeric ID namespace.
		return "", "", nil
	case "show", "series":
		filter = " AND media_type IN ('show', 'series')"
	default:
		return "", "", nil
	}
	var title, original string
	err := d.db.QueryRowContext(ctx, `SELECT title, COALESCE(original_title, '') FROM library_entries WHERE user_id = ? AND `+column+` = ?`+filter+` ORDER BY updated_at DESC LIMIT 1`, userID, value).Scan(&title, &original)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return title, original, err
}

// GetLibraryPosterReference finds the poster proxy target by title, then by a
// stable external source ID when catalog titles differ from the event title.
func (d *DB) GetLibraryPosterReference(ctx context.Context, userID, title, sourceMediaID string) (string, string, error) {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(title) == "" {
		if strings.TrimSpace(userID) == "" {
			return "", "", nil
		}
	}
	var id, posterURL string
	query := `
		SELECT id, poster_url FROM library_entries
		WHERE user_id = ? AND (LOWER(title) = LOWER(?) OR LOWER(original_title) = LOWER(?)`
	args := []any{userID, title, title}
	if prefix, value, ok := strings.Cut(strings.TrimSpace(sourceMediaID), ":"); ok && value != "" {
		switch strings.ToLower(prefix) {
		case "tvdb":
			query += ` OR tvdb_id = ?`
			args = append(args, value)
		case "tmdb":
			query += ` OR tmdb_id = ?`
			args = append(args, value)
		case "imdb":
			query += ` OR imdb_id = ?`
			args = append(args, value)
		case "anilist":
			query += ` OR anilist_id = ?`
			args = append(args, value)
		case "mal", "myanimelist":
			query += ` OR mal_id = ?`
			args = append(args, value)
		}
	}
	query += `)
		ORDER BY CASE WHEN LOWER(title) = LOWER(?) OR LOWER(original_title) = LOWER(?) THEN 0 ELSE 1 END,
		         CASE WHEN poster_url != '' OR COALESCE(anilist_id, 0) > 0 OR COALESCE(mal_id, 0) > 0 OR COALESCE(tvdb_id, '') != '' OR COALESCE(tmdb_id, '') != '' OR COALESCE(imdb_id, '') != '' THEN 0 ELSE 1 END,
		         last_watched_at DESC NULLS LAST, updated_at DESC LIMIT 1`
	args = append(args, title, title)
	err := d.db.QueryRowContext(ctx, query, args...).Scan(&id, &posterURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, posterURL, err
}

// LibraryFilter configures search, filtering, and pagination for media libraries.
type LibraryFilter struct {
	CatalogCategories   bool
	UserID              string
	MediaType           string // 'anime', 'show', 'series', 'manga', 'novel', 'reading', 'all'
	Status              string // 'CURRENT', 'COMPLETED', 'PAUSED', 'DROPPED', 'PLANNING', 'ALL'
	Search              string // searches title and original_title
	MirrorSeriesInAnime bool   // if true and MediaType == 'anime', also includes 'show'
	SortBy              string // 'last_watched_desc', 'title_asc', 'title_desc', 'progress_desc'
	Limit               int
	Offset              int
}

// LibraryStats provides count summaries for the media library.
type LibraryStats struct {
	TotalAnime     int `json:"total_anime"`
	TotalShows     int `json:"total_shows"`
	TotalReading   int `json:"total_reading"`
	TotalItems     int `json:"total_items"`
	TotalCompleted int `json:"total_completed"`
	TotalCurrent   int `json:"total_current"`
}

func isReadingMediaType(t string) bool {
	switch strings.ToLower(t) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading":
		return true
	default:
		return false
	}
}

type scannable interface {
	Scan(dest ...any) error
}

func scanLibraryEntry(row scannable, e *model.LibraryEntry, extra ...any) error {
	var year sql.NullInt64
	var totalVolumes sql.NullInt64
	var tvdb, tmdb, imdb sql.NullString
	var anilist, mal sql.NullInt64
	var lastWatched sql.NullTime
	var score sql.NullFloat64

	fields := []any{
		&e.ID, &e.UserID, &e.MediaType, &e.Title, &e.OriginalTitle, &year,
		&e.PosterURL, &e.PosterLocalPath, &e.TotalEpisodes, &totalVolumes,
		&e.Progress, &e.Status, &tvdb, &tmdb, &imdb,
		&anilist, &mal, &lastWatched, &e.CreatedAt, &e.UpdatedAt, &score,
	}
	err := row.Scan(append(fields, extra...)...)
	if err != nil {
		return err
	}

	if year.Valid {
		y := int(year.Int64)
		e.Year = &y
	}
	if totalVolumes.Valid {
		v := int(totalVolumes.Int64)
		e.TotalVolumes = &v
	}
	if tvdb.Valid {
		e.TVDBID = &tvdb.String
	}
	if tmdb.Valid {
		e.TMDBID = &tmdb.String
	}
	if imdb.Valid {
		e.IMDBID = &imdb.String
	}
	if anilist.Valid {
		a := int(anilist.Int64)
		e.AniListID = &a
	}
	if mal.Valid {
		m := int(mal.Int64)
		e.MALID = &m
	}
	if lastWatched.Valid {
		t := lastWatched.Time
		e.LastWatchedAt = &t
	}
	if score.Valid && score.Float64 > 0 {
		e.Score = &score.Float64
	}
	return nil
}

// UpsertLibrarySourceTitle records canonical source-level title metadata without
// optimistically creating or advancing a library_entries row before tracker sync.
func (d *DB) UpsertLibrarySourceTitle(ctx context.Context, userID, videoFormat, title, originalTitle string, tvdbID, tmdbID, imdbID *string, malID, aniID *int) error {
	if d == nil || d.db == nil || userID == "" || title == "" || (videoFormat != "movie" && videoFormat != "series") {
		return nil
	}
	for prefix, id := range map[string]*string{"tmdb": tmdbID, "tvdb": tvdbID, "imdb": imdbID} {
		if id == nil || *id == "" {
			continue
		}
		if _, err := d.db.ExecContext(ctx, `INSERT INTO library_source_titles(user_id,source_id,video_format,title,original_title,mal_id,anilist_id)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(user_id,source_id,video_format) DO UPDATE SET title=excluded.title,
			original_title=excluded.original_title,mal_id=excluded.mal_id,anilist_id=excluded.anilist_id`,
			userID, prefix+":"+*id, videoFormat, title, originalTitle, malID, aniID); err != nil {
			return err
		}
	}
	return nil
}

// UpsertLibraryEntry inserts a new entry or updates an existing one for the user.
func (d *DB) UpsertLibraryEntry(ctx context.Context, entry *model.LibraryEntry) error {
	if entry == nil || entry.UserID == "" || entry.Title == "" {
		return errors.New("dango: invalid library entry payload")
	}
	scoreSpecified := entry.Score != nil
	if entry.Score != nil {
		if err := ValidateScore(*entry.Score); err != nil {
			return err
		}
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if entry.SourceVideoFormat == "movie" || entry.SourceVideoFormat == "series" {
		for prefix, id := range map[string]*string{"tmdb": entry.TMDBID, "tvdb": entry.TVDBID, "imdb": entry.IMDBID} {
			if id == nil || *id == "" {
				continue
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO library_source_titles(user_id,source_id,video_format,title,original_title,mal_id,anilist_id)
				VALUES(?,?,?,?,?,?,?) ON CONFLICT(user_id,source_id,video_format) DO UPDATE SET title=excluded.title,
				original_title=excluded.original_title,mal_id=excluded.mal_id,anilist_id=excluded.anilist_id`,
				entry.UserID, prefix+":"+*id, entry.SourceVideoFormat, entry.Title, entry.OriginalTitle, entry.MALID, entry.AniListID)
			if err != nil {
				return err
			}
		}
	}

	// Part-level anime IDs take precedence over shared whole-show IDs.
	hasPartID := entry.MediaType == "anime" && (entry.AniListID != nil && *entry.AniListID > 0 || entry.MALID != nil && *entry.MALID > 0)
	partGuard := ""
	partArgs := []any{}
	if hasPartID || isReadingMediaType(entry.MediaType) {
		if entry.AniListID != nil && *entry.AniListID > 0 {
			partGuard += " AND (anilist_id IS NULL OR anilist_id=0 OR anilist_id=?)"
			partArgs = append(partArgs, *entry.AniListID)
		}
		if entry.MALID != nil && *entry.MALID > 0 {
			partGuard += " AND (mal_id IS NULL OR mal_id=0 OR mal_id=?)"
			partArgs = append(partArgs, *entry.MALID)
		}
	}
	var existing model.LibraryEntry
	var found bool

	// Match by ID if specified
	if entry.ID != "" {
		existingEntry, err := getLibraryEntryByID(ctx, tx, entry.UserID, entry.ID)
		if err != nil {
			return err
		}
		if existingEntry != nil {
			existing = *existingEntry
			found = true
		}
	}

	// Match by Tracker ID if provided
	if !found {
		var args []any
		args = append(args, entry.UserID)

		var idClauses []string
		if entry.AniListID != nil && *entry.AniListID > 0 {
			idClauses = append(idClauses, "anilist_id = ?")
			args = append(args, *entry.AniListID)
		}
		if entry.MALID != nil && *entry.MALID > 0 {
			idClauses = append(idClauses, "mal_id = ?")
			args = append(args, *entry.MALID)
		}
		if !hasPartID && entry.TVDBID != nil && *entry.TVDBID != "" {
			idClauses = append(idClauses, "tvdb_id = ?")
			args = append(args, *entry.TVDBID)
		}
		if !hasPartID && entry.TMDBID != nil && *entry.TMDBID != "" {
			idClauses = append(idClauses, "tmdb_id = ?")
			args = append(args, *entry.TMDBID)
		}

		if len(idClauses) > 0 {
			familySQL := "media_type = ?"
			if isReadingMediaType(entry.MediaType) {
				familySQL = readingLibraryClassSQL(entry.MediaType)
			}
			idArgs := args[1:]
			mergedExisting, mergedFound, err := mergeMatchingLibraryRowsTx(ctx, tx, entry, familySQL, idClauses, idArgs, partGuard, partArgs)
			if err != nil {
				return err
			}
			if mergedFound {
				existing = mergedExisting
				found = true
			} else {
				query := `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
				                 total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
				                 anilist_id, mal_id, last_watched_at, created_at, updated_at, score
				          FROM library_entries
				          WHERE NOT EXISTS(SELECT 1 FROM rating_local_parts rp WHERE rp.library_id=library_entries.id)
				            AND user_id = ? AND ` + familySQL + ` AND (` + strings.Join(idClauses, " OR ") + `)` + partGuard + ` LIMIT 1`
				args = []any{entry.UserID}
				if !isReadingMediaType(entry.MediaType) {
					args = append(args, entry.MediaType)
				}
				args = append(args, idArgs...)
				args = append(args, partArgs...)
				row := tx.QueryRowContext(ctx, query, args...)
				if err := scanLibraryEntry(row, &existing); err == nil {
					found = true
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
		}
	}

	// A provisional reading title can only match another unidentified entry.
	if !found && !(isReadingMediaType(entry.MediaType) && len(partArgs) > 0) {
		isReading := isReadingMediaType(entry.MediaType)
		var query string
		var row *sql.Row
		if isReading {
			query = `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
			                total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
			                anilist_id, mal_id, last_watched_at, created_at, updated_at, score
			         FROM library_entries
			         WHERE NOT EXISTS(SELECT 1 FROM rating_local_parts rp WHERE rp.library_id=library_entries.id) AND user_id = ? AND LOWER(title) = LOWER(?) AND ` + readingLibraryClassSQL(entry.MediaType) + `
                        AND COALESCE(anilist_id,0)=0 AND COALESCE(mal_id,0)=0 AND COALESCE(year,0)=COALESCE(?,0) LIMIT 1`
			row = tx.QueryRowContext(ctx, query, entry.UserID, entry.Title, entry.Year)
		} else {
			query = `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
			                total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
			                anilist_id, mal_id, last_watched_at, created_at, updated_at, score
			         FROM library_entries
			         WHERE NOT EXISTS(SELECT 1 FROM rating_local_parts rp WHERE rp.library_id=library_entries.id) AND user_id = ? AND LOWER(title) = LOWER(?) AND media_type = ?` + partGuard + ` LIMIT 1`
			args := append([]any{entry.UserID, entry.Title, entry.MediaType}, partArgs...)
			row = tx.QueryRowContext(ctx, query, args...)
		}
		if err := scanLibraryEntry(row, &existing); err == nil {
			found = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	now := time.Now().UTC()
	if entry.LastWatchedAt == nil {
		entry.LastWatchedAt = &now
	}

	if found {
		entry.ID = existing.ID
		if entry.Score == nil {
			entry.Score = existing.Score
		}

		if entry.Progress > 0 {
			if entry.Progress < existing.Progress {
				entry.Progress = existing.Progress
			}
		} else if existing.Progress > 0 {
			entry.Progress = existing.Progress
		}

		if entry.TotalEpisodes <= 0 && existing.TotalEpisodes > 0 {
			entry.TotalEpisodes = existing.TotalEpisodes
		}
		if entry.TotalVolumes == nil && existing.TotalVolumes != nil {
			entry.TotalVolumes = existing.TotalVolumes
		}

		if entry.Status == "" {
			if existing.Status != "" {
				entry.Status = existing.Status
			} else if entry.Progress > 0 {
				entry.Status = "CURRENT"
			} else {
				entry.Status = "PLANNING"
			}
		} else if existing.Status == "COMPLETED" && entry.Status == "CURRENT" && entry.Progress <= existing.Progress {
			entry.Status = "COMPLETED"
		}

		if entry.PosterURL == "" && existing.PosterURL != "" {
			entry.PosterURL = existing.PosterURL
		}
		if entry.PosterLocalPath == "" && existing.PosterLocalPath != "" {
			entry.PosterLocalPath = existing.PosterLocalPath
		}
		if entry.OriginalTitle == "" && existing.OriginalTitle != "" {
			entry.OriginalTitle = existing.OriginalTitle
		}
		if entry.Year == nil && existing.Year != nil {
			entry.Year = existing.Year
		}

		if entry.AniListID == nil && existing.AniListID != nil {
			entry.AniListID = existing.AniListID
		}
		if entry.MALID == nil && existing.MALID != nil {
			entry.MALID = existing.MALID
		}
		if entry.TVDBID == nil && existing.TVDBID != nil {
			entry.TVDBID = existing.TVDBID
		}
		if entry.TMDBID == nil && existing.TMDBID != nil {
			entry.TMDBID = existing.TMDBID
		}
		if entry.IMDBID == nil && existing.IMDBID != nil {
			entry.IMDBID = existing.IMDBID
		}

		updateQuery := `
			UPDATE library_entries SET
				media_type = ?, title = ?, original_title = ?, year = ?,
				poster_url = ?, poster_local_path = ?, total_episodes = ?, total_volumes = ?,
				progress = ?, status = ?, tvdb_id = ?, tmdb_id = ?, imdb_id = ?,
				anilist_id = ?, mal_id = ?, last_watched_at = ?, score = CASE WHEN ? THEN ? ELSE score END, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND user_id = ?`
		_, err := tx.ExecContext(ctx, updateQuery,
			entry.MediaType, entry.Title, entry.OriginalTitle, entry.Year,
			entry.PosterURL, entry.PosterLocalPath, entry.TotalEpisodes, entry.TotalVolumes,
			entry.Progress, entry.Status, entry.TVDBID, entry.TMDBID, entry.IMDBID,
			entry.AniListID, entry.MALID, entry.LastWatchedAt, scoreSpecified, nullableScore(entry.Score),
			entry.ID, entry.UserID,
		)
		if err != nil {
			return fmt.Errorf("dango: update library entry: %w", err)
		}
		return tx.Commit()
	}

	if hasPartID {
		var collision bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entries WHERE user_id=? AND media_type=? AND title=? AND year IS ?)`, entry.UserID, entry.MediaType, entry.Title, entry.Year).Scan(&collision); err != nil {
			return err
		}
		if collision {
			if strings.TrimSpace(entry.OriginalTitle) != "" && !strings.EqualFold(entry.Title, entry.OriginalTitle) {
				entry.Title = entry.OriginalTitle
			}
			// A parent show's year cannot establish the release year of another part.
			entry.Year = nil
		}
	}
	// Insert new record
	if entry.ID == "" {
		entry.ID = uuid.NewString()
	}
	if entry.Status == "" {
		if entry.Progress > 0 {
			entry.Status = "CURRENT"
		} else {
			entry.Status = "PLANNING"
		}
	}

	insertQuery := `
		INSERT INTO library_entries (
			id, user_id, media_type, title, original_title, year,
			poster_url, poster_local_path, total_episodes, total_volumes,
			progress, status, tvdb_id, tmdb_id, imdb_id,
			anilist_id, mal_id, last_watched_at, score, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
		)`
	_, err = tx.ExecContext(ctx, insertQuery,
		entry.ID, entry.UserID, entry.MediaType, entry.Title, entry.OriginalTitle, entry.Year,
		entry.PosterURL, entry.PosterLocalPath, entry.TotalEpisodes, entry.TotalVolumes,
		entry.Progress, entry.Status, entry.TVDBID, entry.TMDBID, entry.IMDBID,
		entry.AniListID, entry.MALID, entry.LastWatchedAt, nullableScore(entry.Score),
	)
	if err != nil {
		return fmt.Errorf("dango: insert library entry: %w", err)
	}
	return tx.Commit()
}

// GetLibraryEntries returns matching media library entries with total count.
func (d *DB) GetLibraryEntries(ctx context.Context, filter LibraryFilter) ([]*model.LibraryEntry, int, error) {
	if filter.UserID == "" {
		return nil, 0, errors.New("dango: user_id required for library entries")
	}

	where := []string{"user_id = ?"}
	args := []any{filter.UserID}

	table, category := "library_entries", "media_type"
	if filter.CatalogCategories {
		table, category = categorizedLibrary, "library_category"
	}
	cleanType := strings.ToLower(strings.TrimSpace(filter.MediaType))
	if cleanType == "anime" {
		if filter.MirrorSeriesInAnime {
			where = append(where, category+" IN ('anime', 'show')")
		} else {
			where = append(where, category+" = 'anime'")
		}
	} else if cleanType == "show" || cleanType == "shows" || cleanType == "series" || cleanType == "video" {
		where = append(where, category+" IN ('show', 'movie')")
	} else if cleanType == "tv" {
		where = append(where, category+" = 'show'")
	} else if cleanType == "reading" || cleanType == "manga" {
		where = append(where, category+" IN ('manga', 'manhwa', 'manhua', 'novel', 'oneshot')")
	} else if cleanType == "novel" || cleanType == "novels" {
		where = append(where, category+" = 'novel'")
	} else if cleanType != "" && cleanType != "all" {
		where = append(where, category+" = ?")
		args = append(args, cleanType)
	}

	cleanStatus := strings.ToUpper(strings.TrimSpace(filter.Status))
	if cleanStatus != "" && cleanStatus != "ALL" {
		where = append(where, "status = ?")
		args = append(args, cleanStatus)
	}

	cleanSearch := strings.TrimSpace(filter.Search)
	if cleanSearch != "" {
		where = append(where, "(title LIKE ? OR original_title LIKE ?)")
		pattern := "%" + cleanSearch + "%"
		args = append(args, pattern, pattern)
	}

	whereClause := " WHERE " + strings.Join(where, " AND ")

	countQuery := `SELECT COUNT(*) FROM ` + table + whereClause
	var total int
	if err := d.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("dango: count library entries: %w", err)
	}

	var orderClause string
	switch filter.SortBy {
	case "title_asc":
		orderClause = "ORDER BY title COLLATE NOCASE ASC"
	case "title_desc":
		orderClause = "ORDER BY title COLLATE NOCASE DESC"
	case "progress_desc":
		orderClause = "ORDER BY progress DESC, last_watched_at DESC"
	case "created_desc":
		orderClause = "ORDER BY created_at DESC"
	default:
		orderClause = "ORDER BY last_watched_at DESC NULLS LAST, updated_at DESC"
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	itemsQuery := `
		SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
		       total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
		       anilist_id, mal_id, last_watched_at, created_at, updated_at, score, ` + category + `
		FROM ` + table + whereClause + " " + orderClause + " LIMIT ? OFFSET ?"

	queryArgs := append(args, limit, offset)
	rows, err := d.db.QueryContext(ctx, itemsQuery, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("dango: query library entries: %w", err)
	}
	defer rows.Close()

	items := make([]*model.LibraryEntry, 0, limit)
	for rows.Next() {
		var e model.LibraryEntry
		if err := scanLibraryEntry(rows, &e, &e.LibraryCategory); err != nil {
			return nil, 0, fmt.Errorf("dango: scan library entry: %w", err)
		}
		items = append(items, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("dango: iterate library entries: %w", err)
	}

	return items, total, nil
}

// GetLibraryEntryByID retrieves a single media item by its primary key for a user.
func (d *DB) GetLibraryEntryByID(ctx context.Context, userID, id string) (*model.LibraryEntry, error) {
	return getLibraryEntryByID(ctx, d.db, userID, id)
}

func getLibraryEntryByID(ctx context.Context, conn playbackQuery, userID, id string) (*model.LibraryEntry, error) {
	query := `
		SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
		       total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
		       anilist_id, mal_id, last_watched_at, created_at, updated_at, score
		FROM library_entries
		WHERE user_id = ? AND id = ?
		LIMIT 1`
	var e model.LibraryEntry
	row := conn.QueryRowContext(ctx, query, userID, id)
	if err := scanLibraryEntry(row, &e); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("dango: get library entry by id: %w", err)
	}
	return &e, nil
}

// GetLibraryEntryByIDOnly retrieves a library entry by primary key ID alone (for media poster proxying).
func (d *DB) GetLibraryEntryByIDOnly(ctx context.Context, id string) (*model.LibraryEntry, error) {
	query := `
		SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
		       total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
		       anilist_id, mal_id, last_watched_at, created_at, updated_at, score
		FROM library_entries
		WHERE id = ?
		LIMIT 1`
	var e model.LibraryEntry
	row := d.db.QueryRowContext(ctx, query, id)
	if err := scanLibraryEntry(row, &e); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("dango: get library entry by id only: %w", err)
	}
	return &e, nil
}

// UpdateLibraryEntryProgress updates progress and status for an entry.
func (d *DB) UpdateLibraryEntryProgress(ctx context.Context, userID, id, status string, progress int) error {
	var query string
	var args []any
	if status != "" {
		query = `UPDATE library_entries SET status = ?, progress = ?, last_watched_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE user_id = ? AND id = ?`
		args = []any{strings.ToUpper(status), progress, userID, id}
	} else {
		query = `UPDATE library_entries SET progress = ?, last_watched_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE user_id = ? AND id = ?`
		args = []any{progress, userID, id}
	}
	res, err := d.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("dango: update library entry progress: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: update library entry progress affected rows: %w", err)
	}
	if rows == 0 {
		return errors.New("library entry not found")
	}
	return nil
}

// ClearLibraryEntryTotalVolumes removes stale values when a reading webhook
// previously stored the current volume as the catalog's total volume count.
func (d *DB) ClearLibraryEntryTotalVolumes(ctx context.Context, userID, id string) error {
	if userID == "" || id == "" {
		return errors.New("dango: user_id and library entry id are required")
	}
	_, err := d.db.ExecContext(ctx, `
		UPDATE library_entries
		SET total_volumes = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ? AND id = ? AND total_volumes IS NOT NULL`, userID, id)
	if err != nil {
		return fmt.Errorf("dango: clear library entry total volumes: %w", err)
	}
	return nil
}

// DeleteLibraryEntry removes a library item by ID.
func (d *DB) DeleteLibraryEntry(ctx context.Context, userID, id string) error {
	query := `DELETE FROM library_entries WHERE user_id = ? AND id = ?`
	res, err := d.db.ExecContext(ctx, query, userID, id)
	if err != nil {
		return fmt.Errorf("dango: delete library entry: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: delete library entry rows affected: %w", err)
	}
	if rows == 0 {
		return errors.New("library entry not found")
	}
	return nil
}

// GetLibraryStats summarizes library counts by format and status.
func (d *DB) GetLibraryStats(ctx context.Context, userID string) (*LibraryStats, error) {
	query := `
		SELECT
			COALESCE(SUM(CASE WHEN library_category = 'anime' THEN 1 ELSE 0 END), 0) AS total_anime,
			COALESCE(SUM(CASE WHEN library_category = 'show' THEN 1 ELSE 0 END), 0) AS total_shows,
			COALESCE(SUM(CASE WHEN library_category IN ('manga', 'manhwa', 'manhua', 'novel', 'oneshot') THEN 1 ELSE 0 END), 0) AS total_reading,
			COUNT(*) AS total_items,
			COALESCE(SUM(CASE WHEN status = 'COMPLETED' THEN 1 ELSE 0 END), 0) AS total_completed,
			COALESCE(SUM(CASE WHEN status = 'CURRENT' THEN 1 ELSE 0 END), 0) AS total_current
		FROM ` + categorizedLibrary + `
		WHERE user_id = ?`
	var s LibraryStats
	err := d.db.QueryRowContext(ctx, query, userID).Scan(
		&s.TotalAnime, &s.TotalShows, &s.TotalReading, &s.TotalItems, &s.TotalCompleted, &s.TotalCurrent,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("dango: get library stats: %w", err)
	}
	return &s, nil
}
