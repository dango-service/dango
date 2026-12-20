package database

import "context"

// HighestQueuedReadingProgress is the largest chapter already seen for this
// user's tracker and source work, including tasks waiting in the queue.
func (d *DB) HighestQueuedReadingProgress(ctx context.Context, userID, tracker, mediaItemID string) (int, error) {
	var highest int
	err := d.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(episode_number), 0) FROM sync_outbox
		WHERE user_id = ? AND tracker = ? AND media_item_id = ?
		AND media_type IN ('manga', 'manhwa', 'manhua', 'novel', 'oneshot', 'reading', 'chapter')
		AND status IN ('pending', 'processing', 'completed')`, userID, tracker, mediaItemID).Scan(&highest)
	return highest, err
}
