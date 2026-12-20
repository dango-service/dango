package database

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type ratingUndoQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type libraryRatingUndo struct {
	libraryID          string
	desired            float64
	before, current    sql.NullFloat64
	beforeSource       string
	afterSource        string
	currentSource      string
	provenanceRecorded bool
}

func readLibraryRatingUndo(ctx context.Context, query ratingUndoQuery, eventID, userID string) (libraryRatingUndo, error) {
	var state libraryRatingUndo
	var beforeSource, afterSource sql.NullString
	err := query.QueryRowContext(ctx, `SELECT c.library_entry_id, c.score, c.before_score, s.before_source, s.after_source
		FROM sync_rating_changes c LEFT JOIN sync_rating_sources s ON s.event_id = c.event_id WHERE c.event_id = ?`, eventID).
		Scan(&state.libraryID, &state.desired, &state.before, &beforeSource, &afterSource)
	if err != nil || state.libraryID == "" {
		return state, err
	}
	if err := query.QueryRowContext(ctx, `SELECT score FROM library_entries WHERE id = ? AND user_id = ?`, state.libraryID, userID).Scan(&state.current); err != nil {
		return state, err
	}
	state.currentSource, err = libraryRatingSource(ctx, query, userID, state.libraryID)
	if err != nil {
		return state, err
	}
	state.provenanceRecorded = beforeSource.Valid && afterSource.Valid
	state.beforeSource, state.afterSource = beforeSource.String, afterSource.String
	return state, nil
}

func (state libraryRatingUndo) validate() error {
	if state.libraryID == "" {
		return nil
	}
	if state.provenanceRecorded {
		if state.current.Float64 == state.desired && state.currentSource == state.afterSource || state.current.Float64 == state.before.Float64 && state.currentSource == state.beforeSource {
			return nil
		}
		return errors.New("local rating or its source changed after this edit; undo was not applied")
	}
	if state.current.Float64 != state.desired && state.current.Float64 != state.before.Float64 {
		return errors.New("local rating changed after this edit; undo was not applied")
	}
	return nil
}

// Rating-only undo is independent of subsequent playback changes.
func (d *DB) CanRestoreLibraryRating(ctx context.Context, eventID, userID string) error {
	state, err := readLibraryRatingUndo(ctx, d.db, eventID, userID)
	if err != nil {
		return err
	}
	return state.validate()
}

func (d *DB) LibraryRatingGroupUndone(ctx context.Context, eventID string) (bool, error) {
	var remaining int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_rating_changes c
		LEFT JOIN sync_outbox o ON o.id = c.event_id
		LEFT JOIN sync_timeline t ON t.id = c.event_id
		WHERE c.correction_group_id != '' AND c.correction_group_id = (SELECT correction_group_id FROM sync_rating_changes WHERE event_id = ?)
		AND COALESCE(o.status, t.status, 'missing') NOT IN ('undone', 'superseded')`, eventID).Scan(&remaining)
	return remaining == 0, err
}

func (d *DB) RestoreLibraryRating(ctx context.Context, eventID, userID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, err := readLibraryRatingUndo(ctx, tx, eventID, userID)
	if err != nil {
		return err
	}
	if err := state.validate(); err != nil {
		return err
	}
	if state.libraryID == "" {
		return tx.Commit()
	}
	// Another tracker in the same correction group may have restored the local
	// value already. Both the score and its authority must agree in that case.
	if state.current.Float64 == state.before.Float64 && (!state.provenanceRecorded || state.currentSource == state.beforeSource) {
		return tx.Commit()
	}
	var previous any
	if state.before.Valid {
		previous = state.before.Float64
	}
	if _, err := tx.ExecContext(ctx, `UPDATE library_entries SET score = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND user_id = ?`, previous, state.libraryID, userID); err != nil {
		return err
	}
	if state.provenanceRecorded {
		if state.beforeSource == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM library_rating_sources WHERE library_entry_id = ?`, state.libraryID)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO library_rating_sources(library_entry_id,source,updated_at) VALUES(?,?,?)
				ON CONFLICT(library_entry_id) DO UPDATE SET source = excluded.source, updated_at = excluded.updated_at`, state.libraryID, state.beforeSource, time.Now().UTC().Format(time.RFC3339Nano))
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
