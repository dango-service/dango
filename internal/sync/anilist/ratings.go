package anilist

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/ratingpolicy"
	goanilist "github.com/dango-service/go-anilist"
)

func (d *Dispatcher) dispatchRating(ctx context.Context, client *goanilist.Client, item *model.OutboxItem) error {
	return d.dispatchRatingWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchRatingWithRequest(ctx context.Context, client *goanilist.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if item.MediaType != "rate_anime" && item.MediaType != "rate_manga" {
		return errors.New("AniList ratings support anime and reading entries")
	}
	mediaID, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "anilist:"))
	if err != nil || mediaID <= 0 || !strings.HasPrefix(item.TargetMediaID, "anilist:") {
		return errors.New("AniList rating needs a catalog ID")
	}
	var change *model.RatingChange
	fromDB := false
	if d.db != nil && item.ID != "" {
		change, err = d.db.GetRatingChange(ctx, item.ID)
		if err != nil {
			return err
		}
		if change != nil {
			fromDB = true
		}
	}
	if change == nil && req != nil && req.HasScore {
		change = &model.RatingChange{
			Score:            req.Score,
			RequireCompleted: req.CompletionCheckRequired,
		}
	}
	if change == nil {
		return errors.New("AniList rating task has no score")
	}
	if fromDB {
		if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
			return err
		} else if !current {
			return outbox.ErrSuperseded
		}
	}
	viewer, _, err := client.User.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if viewer == nil {
		return errors.New("AniList returned no user")
	}
	entry, _, err := client.MediaList.GetRating(ctx, viewer.ID, mediaID)
	if err != nil && !errors.Is(err, goanilist.ErrNotFound) {
		return err
	}
	if errors.Is(err, goanilist.ErrNotFound) || entry == nil {
		return d.missingRatingEntryError(ctx, item, change)
	}
	if change.RequireCompleted && entry.Status != goanilist.MediaListStatusCompleted {
		return errors.New("AniList rating is waiting for a completed list entry")
	}
	previous := entry.Score / 10
	chosen, err := ratingpolicy.Prepare(ctx, d.db, item, change.Score, &previous, ratingpolicy.DecimalScore)
	if err != nil {
		return err
	}
	desired := float64(math.Round(chosen*10)) / 10
	private := req != nil && req.Private
	if previous == desired && (!private || entry.Private != nil && *entry.Private) {
		if err := d.db.RecordRatingMatch(ctx, item.ID); err != nil {
			return err
		}
		return outbox.ErrSuperseded
	}
	before := database.TrackerState{Exists: true, EntryID: entry.ID, Status: string(entry.Status), Progress: entry.Progress, Volumes: entry.ProgressVolumes, Score: &previous}
	after := before
	after.Score = &desired
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return err
	}
	if fromDB {
		if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
			return err
		} else if !current {
			return outbox.ErrSuperseded
		}
	}
	var updated *goanilist.MediaListEntry
	if private {
		updated, _, err = client.MediaList.SetRating(ctx, mediaID, int(math.Round(desired*10)), true)
	} else {
		updated, _, err = client.MediaList.SetRating(ctx, mediaID, int(math.Round(desired*10)))
	}
	if err != nil {
		return err
	}
	if private && (updated == nil || updated.Private == nil || !*updated.Private) {
		return errors.New("AniList did not confirm the requested privacy")
	}
	if updated == nil || math.Abs(updated.Score/10-desired) > 1e-8 {
		return fmt.Errorf("AniList did not confirm the requested score %.1f", desired)
	}
	return nil
}

func (d *Dispatcher) missingRatingEntryError(ctx context.Context, item *model.OutboxItem, change *model.RatingChange) error {
	if change.Score == 0 {
		if d.db != nil {
			if err := d.db.RecordRatingMatch(ctx, item.ID); err != nil {
				return err
			}
		}
		return outbox.ErrSuperseded
	}
	if change.RequireCompleted || isAutomaticRatingKey(item.IdempotencyKey) {
		return errors.New("AniList rating is waiting for an existing list entry")
	}
	if d.db != nil {
		waiting, err := d.db.HasPendingEntryWrite(ctx, item.UserID, item.Tracker, item.MediaItemID, item.TargetMediaID)
		if err != nil {
			return fmt.Errorf("AniList rating: check pending entry write: %w", err)
		}
		if waiting {
			return errors.New("AniList rating is waiting for an existing list entry")
		}
	}
	return fmt.Errorf("%w: AniList rating could not be applied because this title has no AniList list entry yet; add it without changing reading progress and retry", outbox.ErrPermanent)
}

func isAutomaticRatingKey(key string) bool {
	return strings.HasPrefix(key, "plex-rating:") ||
		strings.HasPrefix(key, "jellyfin-rating:") ||
		strings.HasPrefix(key, "dango-fullscan:") ||
		strings.HasPrefix(key, "dango-playback-rating:")
}
