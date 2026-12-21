package database

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// siloNearDuplicateWindow absorbs duplicate completion reports emitted by Silo
// within a few minutes for the same episode, while still allowing genuine rewatches.
const siloNearDuplicateWindow = 10 * time.Minute

func nearSiloWatchedAt(a, b *time.Time) bool {
	if a == nil || b == nil || a.IsZero() || b.IsZero() {
		return false
	}
	diff := a.Sub(*b)
	if diff < 0 {
		diff = -diff
	}
	return diff <= siloNearDuplicateWindow
}

// SiloOccurrenceQueued checks both historical batch members and recent live
// individual occurrences so overlap pages or double-emitted Silo plays separated
// by a few minutes do not create duplicate outbox entries.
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
	if err := rows.Err(); err != nil {
		return false, err
	}

	if obs.WatchedAt == nil || obs.WatchedAt.IsZero() {
		return false, nil
	}
	obsRows, err := d.db.QueryContext(ctx, `SELECT o.source_key, o.watched_at FROM sync_playback_observations o JOIN (
		SELECT id,user_id,tracker,media_item_id,season_number,episode_number,status FROM sync_outbox
		UNION SELECT id,user_id,tracker,media_item_id,season_number,episode_number,status FROM sync_timeline
	) e ON e.id=o.event_id
	WHERE e.user_id=? AND e.tracker=? AND e.media_item_id=? AND e.season_number=? AND e.episode_number=?
	  AND e.status NOT IN ('undone', 'dead')`,
		item.UserID, item.Tracker, item.MediaItemID, item.SeasonNumber, item.EpisodeNumber)
	if err != nil {
		return false, err
	}
	defer obsRows.Close()
	for obsRows.Next() {
		var sourceKey, watchedRaw string
		if err := obsRows.Scan(&sourceKey, &watchedRaw); err != nil {
			return false, err
		}
		if watchedRaw == "" {
			continue
		}
		parsed, parseErr := time.Parse(time.RFC3339Nano, watchedRaw)
		if parseErr != nil {
			parsed, parseErr = time.Parse(time.RFC3339, watchedRaw)
			if parseErr != nil {
				continue
			}
		}
		if sourceKey == obs.SourceKey && nearSiloWatchedAt(&parsed, obs.WatchedAt) {
			return true, nil
		}
	}
	return false, obsRows.Err()
}
