package database

import (
	"context"
	"fmt"

	"github.com/dango-service/dango/internal/model"
)

// ListCatalogAnimeMappingReviews returns tasks stopped only because their
// catalog identity did not prove the destination episode. A newer mapping
// index may resolve them without asking the user again.
func (d *DB) ListCatalogAnimeMappingReviews(ctx context.Context) ([]model.OutboxItem, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, idempotency_key, user_id, tracker, media_item_id,
		       target_media_id, season_number, episode_number
		FROM sync_outbox
		WHERE status = 'review' AND media_type = 'anime'
		  AND last_error LIKE '%catalog identity does not establish a consistent destination episode%'
		  AND target_media_id <> ''`)
	if err != nil {
		return nil, fmt.Errorf("dango: list catalog anime mapping reviews: %w", err)
	}
	defer rows.Close()
	var items []model.OutboxItem
	for rows.Next() {
		item := model.OutboxItem{MediaType: "anime"}
		if err := rows.Scan(&item.ID, &item.IdempotencyKey, &item.UserID, &item.Tracker,
			&item.MediaItemID, &item.TargetMediaID, &item.SeasonNumber, &item.EpisodeNumber); err != nil {
			return nil, fmt.Errorf("dango: scan catalog anime mapping review: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
