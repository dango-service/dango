package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

func (d *DB) SaveManualCorrection(ctx context.Context, eventID, groupID, libraryID, status, beforeStatus string, beforeProgress int) error {
	if eventID == "" || groupID == "" || libraryID == "" || status == "" {
		return errors.New("manual correction needs an event, library entry, and status")
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_manual_corrections(event_id, correction_group_id, library_entry_id, desired_status, before_status, before_progress)
        VALUES (?, ?, ?, ?, ?, ?)`, eventID, groupID, libraryID, status, beforeStatus, beforeProgress)
	return err
}

// A library correction may fan out to several trackers. Restore the local
// value only after every tracker update in that correction has been undone.
func (d *DB) ManualCorrectionGroupUndone(ctx context.Context, eventID string) (bool, error) {
	var remaining int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_manual_corrections c
		LEFT JOIN sync_outbox o ON o.id = c.event_id
		LEFT JOIN sync_timeline t ON t.id = c.event_id
		WHERE c.correction_group_id = (SELECT correction_group_id FROM sync_manual_corrections WHERE event_id = ?)
		AND COALESCE(o.status, t.status, 'missing') != 'undone'`, eventID).Scan(&remaining)
	return remaining == 0, err
}

func (d *DB) CanRestoreManualLibraryState(ctx context.Context, eventID, userID string, expectedProgress int) error {
	var libraryID, desired, before string
	var beforeProgress, currentProgress int
	err := d.db.QueryRowContext(ctx, `SELECT library_entry_id, desired_status, before_status, before_progress
		FROM sync_manual_corrections WHERE event_id = ?`, eventID).Scan(&libraryID, &desired, &before, &beforeProgress)
	if err != nil {
		return err
	}
	var currentStatus string
	if err := d.db.QueryRowContext(ctx, `SELECT status, progress FROM library_entries WHERE id = ? AND user_id = ?`, libraryID, userID).Scan(&currentStatus, &currentProgress); err != nil {
		return err
	}
	if (currentStatus == desired && currentProgress == expectedProgress) || (currentStatus == before && currentProgress == beforeProgress) {
		return nil
	}
	return errors.New("local library state changed after this correction; undo was not applied")
}

func (d *DB) RestoreManualLibraryState(ctx context.Context, eventID, userID string, expectedProgress int) error {
	if err := d.CanRestoreManualLibraryState(ctx, eventID, userID, expectedProgress); err != nil {
		return err
	}
	_, err := d.db.ExecContext(ctx, `UPDATE library_entries SET status = (SELECT before_status FROM sync_manual_corrections WHERE event_id = ?),
		progress = (SELECT before_progress FROM sync_manual_corrections WHERE event_id = ?), updated_at = CURRENT_TIMESTAMP
		WHERE id = (SELECT library_entry_id FROM sync_manual_corrections WHERE event_id = ?) AND user_id = ?
		AND status = (SELECT desired_status FROM sync_manual_corrections WHERE event_id = ?) AND progress = ?`,
		eventID, eventID, eventID, userID, eventID, expectedProgress)
	return err
}

func (d *DB) GetManualCorrection(ctx context.Context, eventID string) (string, error) {
	var status string
	err := d.db.QueryRowContext(ctx, `SELECT desired_status FROM sync_manual_corrections WHERE event_id = ?`, eventID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("manual correction for event %s was not found", eventID)
	}
	return status, err
}
