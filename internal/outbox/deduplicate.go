package outbox

import (
	"context"
)

// RemoveExactPendingDuplicates drops only unattempted copies of the very same
// source occurrence. Separate sessions, rewatches, manual edits and any request
// with an Undo snapshot remain independent.
func (r *Repository) RemoveExactPendingDuplicates(ctx context.Context, userID string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	trackerExpr := r.trackerCanonicalExpr("e.tracker")
	createdExpr := `COALESCE(` + sqlTimestampNanoUTC("e.created_at") + `, e.created_at)`
	result, err := r.db.ExecContext(ctx, `WITH events AS (
		SELECT id,user_id,tracker,media_type,media_item_id,target_media_id,season_number,episode_number,
		 volume_number,completion_check_required,season_fully_watched,status,retry_count,created_at FROM sync_outbox WHERE user_id = ?
		UNION ALL
		SELECT id,user_id,tracker,media_type,media_item_id,target_media_id,season_number,episode_number,
		 volume_number,completion_check_required,season_fully_watched,status,retry_count,created_at FROM sync_timeline t
		 WHERE user_id = ? AND NOT EXISTS(SELECT 1 FROM sync_outbox o WHERE o.id = t.id)
	), ranked AS (
		SELECT e.id,ROW_NUMBER() OVER (PARTITION BY e.user_id,`+trackerExpr+`,e.media_type,e.media_item_id,e.target_media_id,
		 e.season_number,e.episode_number,COALESCE(e.volume_number,-1),e.completion_check_required,e.season_fully_watched,
		 p.watched_at,p.historical,s.connection_id,s.item_id,s.session_id
		 ORDER BY CASE WHEN e.status = 'completed' THEN 0 WHEN e.status = 'processing' OR e.retry_count > 0
		  OR EXISTS(SELECT 1 FROM sync_undo_snapshots u WHERE u.event_id = e.id) THEN 1 ELSE 2 END,`+createdExpr+`,e.id) AS duplicate
		FROM events e JOIN sync_playback_observations p ON p.event_id = e.id
		JOIN source_playback_occurrences s ON s.source_key = p.source_key AND s.user_id = e.user_id
		WHERE e.status IN ('pending','processing','completed') AND e.media_type IN ('anime','show','series','movie')
		 AND p.watched_at IS NOT NULL
		 AND NOT EXISTS(SELECT 1 FROM sync_history_batches batch WHERE batch.event_id = e.id)
	) DELETE FROM sync_outbox WHERE user_id = ? AND status = 'pending' AND retry_count = 0
	 AND id IN (SELECT id FROM ranked WHERE duplicate > 1)
	 AND NOT EXISTS(SELECT 1 FROM sync_undo_snapshots u WHERE u.event_id = sync_outbox.id)`, userID, userID, userID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
