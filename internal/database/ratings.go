package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// ValidateScore accepts an unrated zero or a score on a decimal 0..10 scale.
func ValidateScore(score float64) error {
	if math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 10 || math.Abs(score*10-math.Round(score*10)) > 1e-8 {
		return errors.New("score must be between 0 and 10 with at most one decimal")
	}
	return nil
}

func nullableScore(score *float64) any {
	if score == nil || *score == 0 {
		return nil
	}
	return *score
}

func migrateLibraryScore(db *sql.DB) error {
	columns, err := db.Query(`PRAGMA table_info(library_entries)`)
	if err != nil {
		return fmt.Errorf("dango: inspect library score schema: %w", err)
	}
	exists := false
	for columns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := columns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			columns.Close()
			return fmt.Errorf("dango: inspect library score column: %w", err)
		}
		exists = exists || name == "score"
	}
	if err := columns.Err(); err != nil {
		columns.Close()
		return fmt.Errorf("dango: inspect library score columns: %w", err)
	}
	if err := columns.Close(); err != nil {
		return fmt.Errorf("dango: close library score schema: %w", err)
	}
	if !exists {
		if _, err := db.Exec(`ALTER TABLE library_entries ADD COLUMN score REAL CHECK (score >= 0 AND score <= 10)`); err != nil {
			return fmt.Errorf("dango: add library score column: %w", err)
		}
	}
	return nil
}

func (d *DB) SaveRatingChange(ctx context.Context, eventID string, score float64, requireCompleted bool) error {
	if eventID == "" {
		return errors.New("rating change needs an event ID")
	}
	if err := ValidateScore(score); err != nil {
		return err
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_rating_changes(event_id, score, require_completed) VALUES (?, ?, ?)`, eventID, score, requireCompleted)
	return err
}

func (d *DB) GetRatingChange(ctx context.Context, eventID string) (*model.RatingChange, error) {
	change := &model.RatingChange{}
	err := d.db.QueryRowContext(ctx, `SELECT score, require_completed FROM sync_rating_changes WHERE event_id = ?`, eventID).Scan(&change.Score, &change.RequireCompleted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := ValidateScore(change.Score); err != nil {
		return nil, err
	}
	return change, nil
}

// RecordRatingMatch distinguishes an already-correct destination from a task
// superseded by newer intent, so the next full scan does not queue it again.
func (d *DB) RecordRatingMatch(ctx context.Context, eventID string) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_rating_matches(event_id)
		SELECT event_id FROM sync_rating_changes WHERE event_id = ? ON CONFLICT(event_id) DO NOTHING`, eventID)
	return err
}

func (d *DB) SaveLibraryRatingEdit(ctx context.Context, eventID, groupID, libraryID string, beforeScore *float64) error {
	if eventID == "" || groupID == "" || libraryID == "" {
		return errors.New("library rating edit needs event, group, and library IDs")
	}
	if beforeScore != nil {
		if err := ValidateScore(*beforeScore); err != nil {
			return err
		}
	}
	result, err := d.db.ExecContext(ctx, `UPDATE sync_rating_changes SET library_entry_id = ?, correction_group_id = ?, before_score = ? WHERE event_id = ?`, libraryID, groupID, nullableScore(beforeScore), eventID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("rating change not found")
	}
	return nil
}

// UpdateLibraryEntryScore changes no playback, status, or watch timestamps.
func (d *DB) UpdateLibraryEntryScore(ctx context.Context, userID, entryID string, score float64, sources ...string) error {
	if err := ValidateScore(score); err != nil {
		return err
	}
	source := "dango"
	if len(sources) > 0 {
		source = sources[0]
	}
	if source != "dango" && source != "plex" && source != "jellyfin" {
		return errors.New("invalid rating source")
	}
	if source != "dango" {
		owner, err := d.LibraryRatingSource(ctx, userID, entryID)
		if err != nil {
			return err
		}
		if owner == "dango" {
			return nil
		}
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if source != "dango" {
		var currentOwner string
		err := tx.QueryRowContext(ctx, `SELECT source FROM library_rating_sources WHERE library_entry_id = ?`, entryID).Scan(&currentOwner)
		if err == nil && currentOwner == "dango" {
			return tx.Commit()
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE library_entries SET score = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ? AND id = ?`, nullableScore(&score), userID, entryID)
	if err != nil {
		return fmt.Errorf("dango: update library score: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("library item not found")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO library_rating_sources(library_entry_id,source,updated_at) VALUES (?,?,?)
		ON CONFLICT(library_entry_id) DO UPDATE SET source = excluded.source, updated_at = excluded.updated_at`, entryID, source, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// HasPendingEntryWrite reports whether an active non-rating task for the same
// user, tracker, and title is queued or processing and could create the missing
// remote list entry before a retry runs.
func (d *DB) HasPendingEntryWrite(ctx context.Context, userID, tracker, mediaItemID, targetMediaID string) (bool, error) {
	if userID == "" || tracker == "" {
		return false, nil
	}
	canonical := strings.ToLower(strings.TrimSpace(tracker))
	alt := canonical
	if canonical == "mal" {
		alt = "myanimelist"
	} else if canonical == "myanimelist" {
		alt = "mal"
	}
	var exists int
	err := d.db.QueryRowContext(ctx, `
		SELECT 1 FROM sync_outbox
		WHERE user_id = ?
		  AND LOWER(tracker) IN (?, ?)
		  AND status IN ('pending', 'processing')
		  AND media_type NOT LIKE 'rate_%'
		  AND ((? <> '' AND ? <> 'unmapped' AND target_media_id = ?) OR (? <> '' AND media_item_id = ?))
		LIMIT 1`,
		userID, canonical, alt,
		targetMediaID, targetMediaID, targetMediaID,
		mediaItemID, mediaItemID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// HasLibraryRating reports whether a pending or completed rating task matching
// the given score already exists for the library entry and tracker.
func (d *DB) HasLibraryRating(ctx context.Context, userID, libraryEntryID, tracker string, score float64) (bool, error) {
	if libraryEntryID == "" || userID == "" || tracker == "" {
		return false, nil
	}
	canonicalTracker := tracker
	if canonicalTracker == "mal" {
		canonicalTracker = "myanimelist"
	}
	query := `
		SELECT 1 FROM sync_rating_changes c
		JOIN sync_outbox o ON o.id = c.event_id
		WHERE c.library_entry_id = ? AND o.user_id = ? AND (o.tracker = ? OR (o.tracker = 'myanimelist' AND ? = 'mal'))
		  AND ABS(c.score - ?) < 0.05 AND (o.status NOT IN ('undone', 'superseded', 'dead')
		    OR o.status = 'superseded' AND EXISTS(SELECT 1 FROM sync_rating_matches m WHERE m.event_id = c.event_id))
		  AND NOT EXISTS (SELECT 1 FROM sync_rating_changes n WHERE n.library_entry_id = c.library_entry_id
		    AND n.rowid > c.rowid AND ABS(n.score - c.score) > 0.000001)
		UNION ALL
		SELECT 1 FROM sync_rating_changes c
		JOIN sync_timeline t ON t.id = c.event_id
		WHERE c.library_entry_id = ? AND t.user_id = ? AND (t.tracker = ? OR (t.tracker = 'myanimelist' AND ? = 'mal'))
		  AND ABS(c.score - ?) < 0.05 AND (t.status NOT IN ('undone', 'superseded', 'dead')
		    OR t.status = 'superseded' AND EXISTS(SELECT 1 FROM sync_rating_matches m WHERE m.event_id = c.event_id))
		  AND NOT EXISTS (SELECT 1 FROM sync_rating_changes n WHERE n.library_entry_id = c.library_entry_id
		    AND n.rowid > c.rowid AND ABS(n.score - c.score) > 0.000001)
		LIMIT 1`
	var exists int
	err := d.db.QueryRowContext(ctx, query,
		libraryEntryID, userID, canonicalTracker, canonicalTracker, score,
		libraryEntryID, userID, canonicalTracker, canonicalTracker, score,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}
