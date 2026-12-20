package database

import (
	"context"
	"encoding/json"
	"github.com/dango-service/dango/internal/model"
)

// SiloOccurrenceQueued checks members, not just a batch's parent/hash. An
// overlap page or a changed batch boundary must not replay already saved plays.
// Identity is exact source occurrence + timestamp, never a title or fuzzy date.
func (d *DB) SiloOccurrenceQueued(ctx context.Context, item *model.OutboxItem, obs model.PlaybackObservation) (bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT b.episodes FROM sync_history_batches b JOIN (
		SELECT id,user_id,tracker,media_item_id,status FROM sync_outbox
		UNION SELECT id,user_id,tracker,media_item_id,status FROM sync_timeline
	) e ON e.id=b.event_id WHERE e.user_id=? AND e.tracker=? AND e.media_item_id=? AND e.status <> 'undone'`, item.UserID, item.Tracker, item.MediaItemID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var episodes []model.HistoryEpisode
		if err := json.Unmarshal([]byte(raw), &episodes); err != nil {
			return false, err
		}
		for _, ep := range episodes {
			if ep.SourceKey == obs.SourceKey && ep.Season == item.SeasonNumber && ep.Number == item.EpisodeNumber && sameHistoryWatchedAt(ep.WatchedAt, obs.WatchedAt) {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}
