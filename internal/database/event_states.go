package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// SaveEventStates persists the full observed list state without widening Undo.
func (d *DB) SaveEventStates(ctx context.Context, eventID string, before, after TrackerState) error {
	b, err := json.Marshal(before)
	if err != nil {
		return err
	}
	a, err := json.Marshal(after)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO sync_event_states(event_id,before_state,after_state) VALUES (?,?,?)
		ON CONFLICT(event_id) DO NOTHING`, eventID, string(b), string(a))
	return err
}

func (d *DB) GetEventStates(ctx context.Context, eventID string) (*UndoSnapshot, error) {
	var b, a string
	err := d.db.QueryRowContext(ctx, `SELECT before_state,after_state FROM sync_event_states WHERE event_id = ?`, eventID).Scan(&b, &a)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := &UndoSnapshot{EventID: eventID}
	if err := json.Unmarshal([]byte(b), &result.Before); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(a), &result.After); err != nil {
		return nil, err
	}
	return result, nil
}
