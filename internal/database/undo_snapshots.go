package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// TrackerState contains only fields Dango changes on a tracker entry.
// An absent Before state means the sync created the entry.
type TrackerState struct {
	Exists             bool             `json:"exists"`
	EntryID            int              `json:"entry_id,omitempty"`
	Status             string           `json:"status,omitempty"`
	Progress           int              `json:"progress"`
	ProgressSeason     *int             `json:"progress_season,omitempty"`
	Score              *float64         `json:"score,omitempty"`
	Private            *bool            `json:"private,omitempty"`
	Volumes            int              `json:"volumes,omitempty"`
	EpisodeWatched     bool             `json:"episode_watched,omitempty"`
	Episodes           []TrackerEpisode `json:"episodes,omitempty"`
	HistoryIDs         []int64          `json:"history_ids,omitempty"`
	WatchStateComplete bool             `json:"watch_state_complete,omitempty"`
	StartedAt          *string          `json:"started_at,omitempty"`
	FinishedAt         *string          `json:"finished_at,omitempty"`
	Repeats            int              `json:"repeats,omitempty"`
	Rewatching         bool             `json:"rewatching,omitempty"`
	PlaybackFields     []string         `json:"playback_fields,omitempty"`
}

// ConfirmUndoSnapshot records the authoritative result of a successful write.
// The original before-state is immutable across retries.
func (d *DB) ConfirmUndoSnapshot(ctx context.Context, eventID string, after TrackerState) error {
	encoded, err := json.Marshal(after)
	if err != nil {
		return err
	}
	result, err := d.db.ExecContext(ctx, `UPDATE sync_undo_snapshots SET after_state = ? WHERE event_id = ? AND undone_at IS NULL`, string(encoded), eventID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("undo snapshot is missing or already undone")
	}
	return nil
}

type TrackerEpisode struct {
	Season int `json:"season"`
	Number int `json:"number"`
}

type UndoSnapshot struct {
	EventID       string
	TargetMediaID string
	Before        TrackerState
	After         TrackerState
	UndoneAt      *time.Time
	UndoBlockedBy string
}

func (d *DB) SaveUndoSnapshot(ctx context.Context, snapshot UndoSnapshot) error {
	if snapshot.EventID == "" || snapshot.TargetMediaID == "" {
		return errors.New("undo snapshot needs event and target IDs")
	}
	before, err := json.Marshal(snapshot.Before)
	if err != nil {
		return err
	}
	after, err := json.Marshal(snapshot.After)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO sync_undo_snapshots(event_id, target_media_id, before_state, after_state)
		VALUES (?, ?, ?, ?) ON CONFLICT(event_id) DO NOTHING`, snapshot.EventID, snapshot.TargetMediaID, string(before), string(after))
	return err
}

func (d *DB) GetUndoSnapshot(ctx context.Context, eventID string) (*UndoSnapshot, error) {
	var snapshot UndoSnapshot
	var before, after string
	var undone sql.NullTime
	err := d.db.QueryRowContext(ctx, `SELECT event_id, target_media_id, before_state, after_state, undone_at, COALESCE(undo_blocked_by, '')
		FROM sync_undo_snapshots WHERE event_id = ?`, eventID).Scan(&snapshot.EventID, &snapshot.TargetMediaID, &before, &after, &undone, &snapshot.UndoBlockedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(before), &snapshot.Before); err != nil {
		return nil, fmt.Errorf("decode undo before state: %w", err)
	}
	if err := json.Unmarshal([]byte(after), &snapshot.After); err != nil {
		return nil, fmt.Errorf("decode undo after state: %w", err)
	}
	if undone.Valid {
		snapshot.UndoneAt = &undone.Time
	}
	return &snapshot, nil
}

func (d *DB) MarkEventUndone(ctx context.Context, eventID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE rating_group_decisions SET revoked=1 WHERE (group_id,fingerprint) IN
		(SELECT group_id,fingerprint FROM rating_policy_events WHERE event_id=?)`, eventID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_undo_suppressions(user_id, tracker, idempotency_key, event_id)
		SELECT user_id, tracker, idempotency_key, id FROM sync_outbox WHERE id = ?`, eventID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_undo_suppressions(user_id, tracker, idempotency_key, event_id)
		SELECT user_id, tracker, idempotency_key, id FROM sync_timeline WHERE id = ?`, eventID); err != nil {
		return err
	}
	if err := recordMemberSuppressionsTx(ctx, tx, eventID); err != nil {
		return err
	}
	if err := blockPosteriorUndoSnapshotsTx(ctx, tx, eventID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, 'undone', retry_count, max_retries,
		NULL, NULL, created_at, CURRENT_TIMESTAMP FROM sync_outbox WHERE id = ?`, eventID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sync_timeline SET status = 'undone', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, eventID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE id = ?`, eventID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sync_undo_snapshots SET undone_at = CURRENT_TIMESTAMP WHERE event_id = ? AND undone_at IS NULL`, eventID); err != nil {
		return err
	}
	if err := d.RewindPlaybackCursorTx(ctx, tx, eventID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) ClearUndoSuppression(ctx context.Context, eventID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_undo_suppressions WHERE event_id = ?`, eventID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_undo_member_suppressions WHERE event_id = ?`, eventID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) RestoreUndoSuppression(ctx context.Context, eventID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_undo_suppressions(user_id, tracker, idempotency_key, event_id)
		SELECT user_id, tracker, idempotency_key, id FROM sync_timeline WHERE id = ?`, eventID); err != nil {
		return err
	}
	if err := recordMemberSuppressionsTx(ctx, tx, eventID); err != nil {
		return err
	}
	if err := blockPosteriorUndoSnapshotsTx(ctx, tx, eventID); err != nil {
		return err
	}
	return tx.Commit()
}

func normalizeUndoTracker(tracker string) string {
	t := strings.ToLower(strings.TrimSpace(tracker))
	if t == "myanimelist" {
		return "mal"
	}
	return t
}

func undoScopeFamily(mediaType string) string {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if strings.HasPrefix(mt, "rate_") {
		if mt == "rate_manga" {
			return "rate_reading"
		}
		return "rate_video"
	}
	if model.IsReadingMediaType(mt) || mt == "edit_manga" || mt == "plan_manga" {
		return "reading"
	}
	return "video"
}

func blockPosteriorUndoSnapshotsTx(ctx context.Context, tx *sql.Tx, eventID string) error {
	var userID, tracker, mediaType, targetMediaID string
	var undoneCreatedAt time.Time
	var undoneRowID int64
	err := tx.QueryRowContext(ctx, `
		SELECT e.user_id, e.tracker, e.media_type, s.target_media_id, e.created_at, s.rowid
		FROM sync_undo_snapshots s
		JOIN (
			SELECT id, user_id, tracker, media_type, created_at FROM sync_outbox
			UNION ALL
			SELECT id, user_id, tracker, media_type, created_at FROM sync_timeline
		) e ON e.id = s.event_id
		WHERE s.event_id = ?
		LIMIT 1`, eventID).Scan(&userID, &tracker, &mediaType, &targetMediaID, &undoneCreatedAt, &undoneRowID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if targetMediaID == "" {
		return nil
	}
	normTracker := normalizeUndoTracker(tracker)
	scopeFamily := undoScopeFamily(mediaType)
	rows, err := tx.QueryContext(ctx, `
		SELECT s.event_id, e.tracker, e.media_type, e.status, e.created_at, s.rowid
		FROM sync_undo_snapshots s
		JOIN (
			SELECT id, user_id, tracker, media_type, status, created_at FROM sync_outbox
			UNION ALL
			SELECT id, user_id, tracker, media_type, status, created_at FROM sync_timeline
		) e ON e.id = s.event_id
		WHERE e.user_id = ?
		  AND s.target_media_id = ?
		  AND s.event_id != ?
		  AND s.undone_at IS NULL
		  AND COALESCE(s.undo_blocked_by, '') = ''`, userID, targetMediaID, eventID)
	if err != nil {
		return err
	}
	var toBlock []string
	for rows.Next() {
		var candID, candTracker, candMediaType, candStatus string
		var candCreatedAt time.Time
		var candRowID int64
		if err := rows.Scan(&candID, &candTracker, &candMediaType, &candStatus, &candCreatedAt, &candRowID); err != nil {
			rows.Close()
			return err
		}
		if strings.ToLower(strings.TrimSpace(candStatus)) != "completed" {
			continue
		}
		if normalizeUndoTracker(candTracker) != normTracker || undoScopeFamily(candMediaType) != scopeFamily {
			continue
		}
		if candCreatedAt.After(undoneCreatedAt) || (candCreatedAt.Equal(undoneCreatedAt) && candRowID > undoneRowID) {
			toBlock = append(toBlock, candID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	const supersededReason = "Superseded by manual restore of an earlier event"
	for _, id := range toBlock {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_undo_snapshots
			SET undo_blocked_by = ?
			WHERE event_id = ? AND undone_at IS NULL AND COALESCE(undo_blocked_by, '') = ''`, eventID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
			id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			series_title, year, season_number, episode_number, completion_check_required,
			season_fully_watched, volume_number, status, retry_count, max_retries,
			last_error, next_retry_at, created_at, updated_at
		) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			series_title, year, season_number, episode_number, completion_check_required,
			season_fully_watched, volume_number, 'superseded', retry_count, max_retries,
			?, NULL, created_at, CURRENT_TIMESTAMP FROM sync_outbox WHERE id = ? AND status = 'completed'`, supersededReason, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE id = ? AND status = 'completed'`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sync_timeline SET status = 'superseded', last_error = ?, next_retry_at = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = 'completed'`, supersededReason, id); err != nil {
			return err
		}
	}
	return nil
}

func normalizeWatchedAt(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "undated"
	}
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func extractSourceConnection(sourceKey string) string {
	parts := strings.SplitN(strings.TrimSpace(sourceKey), ":", 3)
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return parts[0] + ":" + parts[1]
	}
	return ""
}

func recordMemberSuppressionsTx(ctx context.Context, tx *sql.Tx, eventID string) error {
	var userID, tracker, mediaItemID string
	var seasonNumber, episodeNumber int
	err := tx.QueryRowContext(ctx, `
		SELECT user_id, tracker, media_item_id, season_number, episode_number
		FROM sync_outbox WHERE id = ?
		UNION ALL
		SELECT user_id, tracker, media_item_id, season_number, episode_number
		FROM sync_timeline WHERE id = ?
		LIMIT 1`, eventID, eventID).Scan(&userID, &tracker, &mediaItemID, &seasonNumber, &episodeNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}

	var parentSourceKey, parentWatchedAt string
	_ = tx.QueryRowContext(ctx, `SELECT source_key, COALESCE(watched_at, '') FROM sync_playback_observations WHERE event_id = ?`, eventID).Scan(&parentSourceKey, &parentWatchedAt)
	sourceConn := extractSourceConnection(parentSourceKey)

	var rawBatch string
	errBatch := tx.QueryRowContext(ctx, `SELECT episodes FROM sync_history_batches WHERE event_id = ?`, eventID).Scan(&rawBatch)
	if errBatch == nil && rawBatch != "" {
		var episodes []model.HistoryEpisode
		if json.Unmarshal([]byte(rawBatch), &episodes) == nil && len(episodes) > 0 {
			for _, ep := range episodes {
				sKey := ep.SourceKey
				epConn := sourceConn
				if sKey != "" {
					if conn := extractSourceConnection(sKey); conn != "" {
						epConn = conn
					}
				} else if ep.Season == seasonNumber && ep.Number == episodeNumber {
					sKey = parentSourceKey
				} else {
					sKey = ""
				}
				wAt := normalizeWatchedAt(ep.WatchedAt)
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_undo_member_suppressions
					(event_id, user_id, tracker, source_connection, media_item_id, season_number, episode_number, source_key, watched_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					eventID, userID, tracker, epConn, mediaItemID, ep.Season, ep.Number, sKey, wAt); err != nil {
					return err
				}
			}
			return nil
		}
	}

	// Single episode
	wAt := parentWatchedAt
	if parsed, err := time.Parse(time.RFC3339Nano, parentWatchedAt); err == nil {
		wAt = normalizeWatchedAt(&parsed)
	} else if wAt == "" {
		wAt = "undated"
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_undo_member_suppressions
		(event_id, user_id, tracker, source_connection, media_item_id, season_number, episode_number, source_key, watched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		eventID, userID, tracker, sourceConn, mediaItemID, seasonNumber, episodeNumber, parentSourceKey, wAt)
	return err
}

func (d *DB) IsHistoryMemberSuppressed(ctx context.Context, userID, tracker, mediaItemID string, season, episode int, sourceKey string, watchedAt *time.Time) (bool, error) {
	wAt := normalizeWatchedAt(watchedAt)
	sourceConn := extractSourceConnection(sourceKey)
	var count int
	query := `SELECT 1 FROM sync_undo_member_suppressions
		WHERE user_id = ? AND tracker = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?
		AND watched_at = ?
		AND (
			(source_key != '' AND source_key = ?)
			OR
			(source_key = '' AND (source_connection = ? OR source_connection = '' OR ? = ''))
		) LIMIT 1`
	err := d.db.QueryRowContext(ctx, query, userID, tracker, mediaItemID, season, episode, wAt, sourceKey, sourceConn, sourceConn).Scan(&count)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

func migrateUndoMemberSuppressions(db *sql.DB) error {
	var tableName string
	err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='sync_undo_member_suppressions'`).Scan(&tableName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("check sync_undo_member_suppressions table: %w", err)
	}

	rows, err := db.Query(`PRAGMA table_info(sync_undo_member_suppressions)`)
	if err != nil {
		return fmt.Errorf("inspect sync_undo_member_suppressions schema: %w", err)
	}
	hasSourceConnection := false
	for rows.Next() {
		var cid, notNull, key int
		var name, kind string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &key); err != nil {
			rows.Close()
			return err
		}
		if name == "source_connection" {
			hasSourceConnection = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if !hasSourceConnection {
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin sync_undo_member_suppressions schema migration: %w", err)
		}
		defer tx.Rollback()

		const createV2 = `CREATE TABLE sync_undo_member_suppressions_v2 (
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
		);`
		if _, err := tx.Exec(createV2); err != nil {
			return fmt.Errorf("create sync_undo_member_suppressions_v2: %w", err)
		}

		type legacyMemberRow struct {
			eventID       string
			userID        string
			tracker       string
			mediaItemID   string
			seasonNumber  int
			episodeNumber int
			sourceKey     string
			watchedAt     string
			createdAt     string
		}
		existingRows, err := tx.Query(`SELECT event_id, user_id, tracker, media_item_id, season_number, episode_number, source_key, watched_at, created_at FROM sync_undo_member_suppressions`)
		if err != nil {
			return fmt.Errorf("read legacy member suppressions: %w", err)
		}
		var rowsToMigrate []legacyMemberRow
		for existingRows.Next() {
			var r legacyMemberRow
			if err := existingRows.Scan(&r.eventID, &r.userID, &r.tracker, &r.mediaItemID, &r.seasonNumber, &r.episodeNumber, &r.sourceKey, &r.watchedAt, &r.createdAt); err != nil {
				existingRows.Close()
				return fmt.Errorf("scan legacy member suppression row: %w", err)
			}
			rowsToMigrate = append(rowsToMigrate, r)
		}
		if err := existingRows.Err(); err != nil {
			existingRows.Close()
			return err
		}
		if err := existingRows.Close(); err != nil {
			return err
		}

		for _, r := range rowsToMigrate {
			conn := extractSourceConnection(r.sourceKey)
			if conn == "" && r.eventID != "" {
				var parentKey string
				_ = tx.QueryRow(`SELECT source_key FROM sync_playback_observations WHERE event_id = ?`, r.eventID).Scan(&parentKey)
				conn = extractSourceConnection(parentKey)
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO sync_undo_member_suppressions_v2
				(event_id, user_id, tracker, source_connection, media_item_id, season_number, episode_number, source_key, watched_at, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.eventID, r.userID, r.tracker, conn, r.mediaItemID, r.seasonNumber, r.episodeNumber, r.sourceKey, r.watchedAt, r.createdAt); err != nil {
				return fmt.Errorf("copy legacy member suppression: %w", err)
			}
		}

		if _, err := tx.Exec(`DROP TABLE sync_undo_member_suppressions`); err != nil {
			return fmt.Errorf("drop legacy sync_undo_member_suppressions: %w", err)
		}
		if _, err := tx.Exec(`ALTER TABLE sync_undo_member_suppressions_v2 RENAME TO sync_undo_member_suppressions`); err != nil {
			return fmt.Errorf("rename sync_undo_member_suppressions_v2: %w", err)
		}
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_sync_undo_member_event ON sync_undo_member_suppressions(event_id);`); err != nil {
			return fmt.Errorf("recreate idx_sync_undo_member_event: %w", err)
		}
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_sync_undo_member_lookup ON sync_undo_member_suppressions(user_id, tracker, media_item_id, season_number, episode_number);`); err != nil {
			return fmt.Errorf("recreate idx_sync_undo_member_lookup: %w", err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit sync_undo_member_suppressions schema migration: %w", err)
		}
	}

	if err := backfillPriorUndoMemberSuppressions(db); err != nil {
		return err
	}
	return repairLegacyParentKeyFallback(db)
}

func backfillPriorUndoMemberSuppressions(db *sql.DB) error {
	rows, err := db.Query(`
		SELECT DISTINCT s.event_id
		FROM sync_undo_suppressions s
		LEFT JOIN sync_undo_member_suppressions m ON s.event_id = m.event_id
		WHERE m.event_id IS NULL AND s.event_id != ''
	`)
	if err != nil {
		return fmt.Errorf("query undone events needing member suppression backfill: %w", err)
	}
	var eventIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		eventIDs = append(eventIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if len(eventIDs) == 0 {
		return nil
	}

	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin backfill undo member suppressions: %w", err)
	}
	defer tx.Rollback()

	for _, eventID := range eventIDs {
		if err := recordMemberSuppressionsTx(ctx, tx, eventID); err != nil {
			return fmt.Errorf("backfill member suppressions for event %s: %w", eventID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit backfill undo member suppressions: %w", err)
	}
	return nil
}

func repairLegacyParentKeyFallback(db *sql.DB) error {
	query := `
		SELECT DISTINCT m.event_id
		FROM sync_undo_member_suppressions m
		JOIN sync_playback_observations p ON m.event_id = p.event_id
		JOIN sync_history_batches b ON m.event_id = b.event_id
		LEFT JOIN sync_outbox o ON m.event_id = o.id
		LEFT JOIN sync_timeline t ON m.event_id = t.id
		WHERE m.source_key != '' AND m.source_key = p.source_key
		  AND (m.season_number != COALESCE(o.season_number, t.season_number, -1)
		       OR m.episode_number != COALESCE(o.episode_number, t.episode_number, -1))
	`
	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("query legacy parent key fallbacks: %w", err)
	}
	var eventIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		eventIDs = append(eventIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if len(eventIDs) == 0 {
		return nil
	}

	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repair legacy parent key fallbacks: %w", err)
	}
	defer tx.Rollback()

	for _, eventID := range eventIDs {
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sync_undo_suppressions WHERE event_id = ? LIMIT 1`, eventID).Scan(&active); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := tx.ExecContext(ctx, `DELETE FROM sync_undo_member_suppressions WHERE event_id = ?`, eventID); err != nil {
					return err
				}
				continue
			}
			return err
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM sync_undo_member_suppressions WHERE event_id = ?`, eventID); err != nil {
			return fmt.Errorf("clear faulty member suppressions for event %s: %w", eventID, err)
		}
		if err := recordMemberSuppressionsTx(ctx, tx, eventID); err != nil {
			return fmt.Errorf("re-record member suppressions for event %s: %w", eventID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repair legacy parent key fallbacks: %w", err)
	}
	return nil
}
