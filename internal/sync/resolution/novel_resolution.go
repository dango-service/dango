package resolution

import (
	"context"
	"fmt"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

// NovelCatalogSearch checks the per-user reading catalog cache before making a
// title request. A confirmed miss is reused for one day across chapters.
func NovelCatalogSearch(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker string) (cachedID string, search bool, err error) {
	if item == nil || !model.IsReadingMediaType(item.MediaType) || db == nil {
		return "", true, nil
	}
	rules, err := db.GetSyncRules(ctx, item.UserID)
	if err != nil {
		return "", false, err
	}
	id, missing, err := db.GetNovelCatalogLookup(ctx, item, tracker)
	if err != nil {
		return "", false, err
	}
	if id != "" {
		return id, false, nil
	}
	if missing {
		return "", false, NovelCatalogMissing(ctx, db, item, tracker, item.SeriesTitle, false)
	}
	if !rules.NovelCatalogLookup || rules.SearchFallbackThreshold < 0 {
		return "", false, NovelCatalogMissing(ctx, db, item, tracker, item.SeriesTitle, false)
	}
	return "", true, nil
}

// NovelCatalogMissing records only a verified catalog miss. With the user's
// skip preference, unlisted reading works do not fill Review Queue.
func NovelCatalogMissing(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, query string, verified bool) error {
	if item == nil || db == nil || !model.IsReadingMediaType(item.MediaType) {
		return fmt.Errorf("%s catalog search found no media matching %q", tracker, query)
	}
	if verified {
		if err := db.SaveNovelCatalogLookup(ctx, item, tracker, ""); err != nil {
			return err
		}
	}
	rules, err := db.GetSyncRules(ctx, item.UserID)
	if err != nil {
		return err
	}
	if rules.NovelSkipMissingReview {
		return outbox.ErrCatalogMissing
	}
	if err := createUnmatchedTitleReview(ctx, db, item, tracker, query); err != nil {
		return err
	}
	return ErrNeedsReview
}
