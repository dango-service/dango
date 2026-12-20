package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// ObserveSourcePlayback binds repeated polls and a later server completion to
// one occurrence. A session crossing Dango's threshold before Plex records it
// as watched must not become another play when its webhook/history arrives.
func (d *DB) ObserveSourcePlayback(ctx context.Context, provider, userID, connectionID, itemID, sessionID string, observedAt time.Time, completedAt int64, window time.Duration) (*model.PlaybackObservation, error) {
	if provider == "" || userID == "" || connectionID == "" || itemID == "" || observedAt.IsZero() {
		return nil, errors.New("source playback needs a user, connection, item and timestamp")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var key, watched string
	base := `SELECT source_key, watched_at FROM source_playback_occurrences WHERE user_id = ? AND connection_id = ? AND item_id = ?`
	args := []any{userID, connectionID, itemID}
	err = sql.ErrNoRows
	if sessionID != "" {
		query := base + ` AND session_id = ?`
		sessionArgs := append(args, sessionID)
		if provider == "plex" {
			// Plex can recycle a numeric session key after a server restart.
			query += ` AND last_seen_at >= ?`
			sessionArgs = append(sessionArgs, observedAt.Add(-6*time.Hour).Unix())
		}
		// Jellyfin's play count identifies the viewing for the lifetime of
		// that user's item, including delayed watch-state notifications.
		err = tx.QueryRowContext(ctx, query+` ORDER BY last_seen_at DESC LIMIT 1`, sessionArgs...).Scan(&key, &watched)
	}
	if errors.Is(err, sql.ErrNoRows) && completedAt > 0 {
		err = tx.QueryRowContext(ctx, base+` AND completed_at BETWEEN ? AND ? ORDER BY ABS(completed_at - ?) LIMIT 1`, append(args, completedAt-1, completedAt+1, completedAt)...).Scan(&key, &watched)
	}
	if errors.Is(err, sql.ErrNoRows) && provider == "plex" && sessionID == "" && completedAt > 0 && window > 0 {
		// Server timestamps have second precision; tolerate that rounding only.
		err = tx.QueryRowContext(ctx, base+` AND completed_at IS NULL AND session_id != '' AND last_seen_at BETWEEN ? AND ? ORDER BY watched_at DESC LIMIT 1`,
			append(args, completedAt-int64(window.Seconds()), completedAt+1)...).Scan(&key, &watched)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		key = fmt.Sprintf("%s:%s:%s:%s", provider, connectionID, itemID, uuid.NewString())
		watched = observedAt.UTC().Format(time.RFC3339Nano)
		var completed any
		if completedAt > 0 {
			completed = completedAt
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO source_playback_occurrences(source_key, user_id, connection_id, item_id, session_id, watched_at, completed_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			key, userID, connectionID, itemID, sessionID, watched, completed, observedAt.Unix())
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE source_playback_occurrences SET last_seen_at = MAX(last_seen_at, ?),
			completed_at = COALESCE(completed_at, NULLIF(?, 0)), session_id = CASE WHEN session_id = '' THEN ? ELSE session_id END WHERE source_key = ?`, observedAt.Unix(), completedAt, sessionID, key)
	}
	if err != nil {
		return nil, err
	}
	timestamp, err := time.Parse(time.RFC3339Nano, watched)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &model.PlaybackObservation{SourceKey: key, WatchedAt: &timestamp}, nil
}
