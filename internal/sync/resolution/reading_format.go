package resolution

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func ReadingIdentityReview(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, reason string) error {
	if db != nil {
		provider, sourceID := sourceIdentity(item)
		scope, _ := json.Marshal(map[string]any{
			"media_type": item.MediaType, "source_media_item_id": item.MediaItemID,
			"source_year": item.Year, "volume_number": item.VolumeNumber, "idempotency_key": item.IdempotencyKey,
			"identity_mismatch": reason, "manual_match": true,
		})
		if err := db.CreateReview(ctx, &model.ReviewItem{
			UserID: item.UserID, SeriesTitle: item.SeriesTitle, SourceProvider: provider, SourceID: sourceID,
			SourceScope: string(scope), Season: item.SeasonNumber, Episode: item.EpisodeNumber,
			TargetProvider: tracker, ProposedSrcRange: "1-", ProposedTargetRange: "1-", TargetRange: "1-",
		}); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: %s", ErrNeedsReview, reason)
}

// ValidateReadingCandidate also covers explicit IDs, cached matches and overrides.
func ValidateReadingCandidate(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, id, title, format string, year int) error {
	if item == nil || !model.IsReadingMediaType(item.MediaType) {
		return nil
	}
	reason := ""
	if !model.ReadingFormatsCompatible(item.MediaType, format) {
		reason = fmt.Sprintf("source format %q conflicts with catalog format %q", item.MediaType, format)
	} else if item.Year > 0 && year > 0 && item.Year != year {
		reason = fmt.Sprintf("source year %d conflicts with catalog year %d", item.Year, year)
	}
	if reason == "" {
		return nil
	}
	if db != nil {
		provider, sourceID := sourceIdentity(item)
		scope, _ := json.Marshal(map[string]any{
			"media_type": item.MediaType, "source_media_item_id": item.MediaItemID,
			"idempotency_key": item.IdempotencyKey, "volume_number": item.VolumeNumber,
			"source_year": item.Year, "rejected_target_id": id,
			"rejected_format": format, "catalog_mismatch": reason, "manual_match": true,
		})
		if err := db.CreateReview(ctx, &model.ReviewItem{
			UserID: item.UserID, SeriesTitle: item.SeriesTitle, SourceProvider: provider,
			SourceID: sourceID, SourceScope: string(scope), Season: item.SeasonNumber,
			Episode: item.EpisodeNumber, TargetProvider: tracker, CandidateTitle: title,
			TargetTitle: title, CandidateYear: year, ProposedSrcRange: "1-",
			ProposedTargetRange: "1-", TargetRange: "1-",
		}); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: %s:%s: %s", ErrNeedsReview, tracker, id, reason)
}
