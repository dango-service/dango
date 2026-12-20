package outbox

import (
	"context"

	"github.com/dango-service/dango/internal/model"
)

// A fresh reader snapshot may recheck an unapplied terminal no-op. Dated
// occurrences, confirmed writes and newer queued progress keep their protection.
func (r *Repository) recheckSupersededReading(ctx context.Context, id string, item *model.OutboxItem, now string) (bool, error) {
	blocked, err := r.HasHigherProgress(ctx, item)
	if err != nil || blocked {
		return false, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET idempotency_key=?,media_type=?,media_item_id=?,target_media_id=?,series_title=?,year=?,season_number=?,episode_number=?,volume_number=?,
	 status='pending',retry_count=0,last_error=NULL,next_retry_at=NULL,created_at=?,updated_at=?
	 WHERE id=? AND status='superseded' AND COALESCE(last_error,'') <> 'replaced by newer reading snapshot'
	 AND NOT EXISTS(SELECT 1 FROM sync_playback_plans WHERE event_id=? AND applied=1)
	 AND NOT EXISTS(SELECT 1 FROM sync_playback_observations WHERE event_id IN (?,?) AND source_key<>'')`,
		item.IdempotencyKey, item.MediaType, item.MediaItemID, item.TargetMediaID, item.SeriesTitle, item.Year, item.SeasonNumber, item.EpisodeNumber, item.VolumeNumber, now, now, id, id, id, item.ID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	for _, table := range []string{"sync_playback_cursors", "sync_undo_snapshots", "sync_playback_plans", "sync_event_states", "sync_progress_changes"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE event_id=?`, id); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_timeline WHERE id=? AND status='superseded'`, id); err != nil {
		return false, err
	}
	if err := recordReadingInput(ctx, tx, id, item); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	item.ID = id
	return true, nil
}
