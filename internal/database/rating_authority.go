package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// LibraryRatingSource also recognizes older ratings without an authority row.
// Unknown existing local ratings are preserved as manual user intent.
func (d *DB) LibraryRatingSource(ctx context.Context, userID, entryID string) (string, error) {
	return libraryRatingSource(ctx, d.db, userID, entryID)
}

func libraryRatingSource(ctx context.Context, query ratingUndoQuery, userID, entryID string) (string, error) {
	var source string
	err := query.QueryRowContext(ctx, `SELECT s.source FROM library_rating_sources s
		JOIN library_entries l ON l.id = s.library_entry_id WHERE l.user_id = ? AND l.id = ?`, userID, entryID).Scan(&source)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return source, err
	}
	var score sql.NullFloat64
	if err := query.QueryRowContext(ctx, `SELECT score FROM library_entries WHERE user_id = ? AND id = ?`, userID, entryID).Scan(&score); err != nil {
		return "", err
	}
	var key string
	var previous float64
	current := 0.0
	if score.Valid {
		current = score.Float64
	}
	err = query.QueryRowContext(ctx, `SELECT COALESCE(o.idempotency_key,t.idempotency_key,''), c.score
		FROM sync_rating_changes c LEFT JOIN sync_outbox o ON o.id = c.event_id
		LEFT JOIN sync_timeline t ON t.id = c.event_id
		WHERE c.library_entry_id = ? AND (COALESCE(o.user_id,t.user_id) = ?) AND ABS(c.score - ?) < 0.000001
		AND COALESCE(o.status,t.status,'') != 'undone'
		AND (COALESCE(o.idempotency_key,t.idempotency_key) LIKE 'library-rating:%'
		 OR COALESCE(o.idempotency_key,t.idempotency_key) LIKE 'plex-rating:%'
		 OR COALESCE(o.idempotency_key,t.idempotency_key) LIKE 'jellyfin-rating:%')
		ORDER BY c.rowid DESC LIMIT 1`, entryID, userID, current).Scan(&key, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil && previous == current {
		for _, provider := range []string{"plex", "jellyfin"} {
			if strings.HasPrefix(key, provider+"-rating:") {
				return provider, nil
			}
		}
		return "dango", nil
	}
	if score.Valid {
		return "dango", nil
	}
	return "", nil
}

func (d *DB) SaveRatingSource(ctx context.Context, eventID, before, after string) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_rating_sources(event_id,before_source,after_source)
		VALUES (?,?,?) ON CONFLICT(event_id) DO NOTHING`, eventID, before, after)
	return err
}
