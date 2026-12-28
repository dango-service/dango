package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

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
