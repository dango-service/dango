package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ForkSimklMovieCatalogRepair retains the uncertain original operation and its
// immutable Undo snapshot. A proven movie/TV catalog collision continues as a
// new operation, which must read its own baseline on the correct destination.
// The caller supplies proof of the catalog mismatch; no title heuristic calls it.
func (d *DB) ForkSimklMovieCatalogRepair(ctx context.Context, user, original, target string, review bool) (string, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var key, frozen string
	err = tx.QueryRowContext(ctx, `SELECT o.idempotency_key,s.target_media_id FROM sync_outbox o JOIN sync_undo_snapshots s ON s.event_id=o.id
		WHERE o.id=? AND o.user_id=? AND o.tracker='simkl' AND o.media_type='movie' AND s.undone_at IS NULL
		AND json_extract(s.before_state,'$.exists')=0 AND COALESCE(json_extract(s.after_state,'$.watch_state_complete'),0)=0`, original, user).Scan(&key, &frozen)
	if err != nil {
		return "", fmt.Errorf("read original Simkl catalog collision: %w", err)
	}
	newKey := key + ":catalog-repair:" + original
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM sync_outbox WHERE user_id=? AND tracker='simkl' AND idempotency_key=?
		UNION ALL SELECT id FROM sync_timeline WHERE user_id=? AND tracker='simkl' AND idempotency_key=? LIMIT 1`, user, newKey, user, newKey).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if id == "" {
		id = uuid.NewString()
		status := "pending"
		if review {
			status = "review"
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,year,season_number,episode_number,completion_check_required,season_fully_watched,volume_number,status,retry_count,max_retries,created_at,updated_at)
			SELECT ?,?,user_id,tracker,media_type,media_item_id,?,series_title,year,season_number,episode_number,completion_check_required,season_fully_watched,volume_number,?,0,max_retries,?,? FROM sync_outbox WHERE id=? AND user_id=?`, id, newKey, target, status, time.Now().UTC(), time.Now().UTC(), original, user)
		if err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id,source_key,watched_at,historical) SELECT ?,source_key,watched_at,historical FROM sync_playback_observations WHERE event_id=?`, id, original); err != nil {
			return "", err
		}
	}
	// A candidate generated during this resolution now resumes the new operation,
	// never the old operation with an unrelated frozen snapshot.
	if _, err = tx.ExecContext(ctx, `UPDATE user_reviews SET source_scope=json_set(source_scope,'$.idempotency_key',?,'$.catalog_repair_of',?)
		WHERE user_id=? AND target_provider='simkl' AND status='pending' AND json_valid(source_scope) AND json_extract(source_scope,'$.idempotency_key')=?`, newKey, original, user, key); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sync_outbox SET target_media_id=? WHERE id=? AND user_id=?`, frozen, original, user); err != nil {
		return "", err
	}
	return id, tx.Commit()
}
