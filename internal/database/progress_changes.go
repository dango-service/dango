package database

import (
	"context"
	"database/sql"
)

func (d *DB) SaveProgressChange(ctx context.Context, eventID string, previous int) error {
	if previous < 0 {
		previous = 0
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_progress_changes(event_id, previous_progress) VALUES (?, ?)
		ON CONFLICT(event_id) DO NOTHING`, eventID, previous)
	return err
}

func (d *DB) GetPreviousProgress(ctx context.Context, eventID string) (*int, error) {
	var previous int
	err := d.db.QueryRowContext(ctx, `SELECT previous_progress FROM sync_progress_changes WHERE event_id = ?`, eventID).Scan(&previous)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &previous, nil
}
