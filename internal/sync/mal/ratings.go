package mal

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
	gomal "github.com/dango-service/go-myanimelist"
)

func (d *Dispatcher) dispatchRating(ctx context.Context, client *gomal.Client, item *model.OutboxItem) error {
	return d.dispatchRatingWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchRatingWithRequest(ctx context.Context, client *gomal.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if item.MediaType != "rate_anime" && item.MediaType != "rate_manga" {
		return errors.New("MAL ratings support anime and reading entries")
	}
	mediaID, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "mal:"))
	if err != nil || mediaID <= 0 || !strings.HasPrefix(item.TargetMediaID, "mal:") {
		return errors.New("MAL rating needs a catalog ID")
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
		return errors.New("MAL rating task has no score")
	}
	if fromDB {
		if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
			return err
		} else if !current {
			return outbox.ErrSuperseded
		}
	}
	rounded := int(math.Round(change.Score))
	if change.Score > 0 && rounded < 1 {
		rounded = 1
	}
	before := database.TrackerState{}
	if item.MediaType == "rate_manga" {
		manga, _, err := client.Manga.GetByID(ctx, mediaID, malMangaStatusFields)
		if err != nil {
			return err
		}
		if manga == nil || manga.MyListStatus == nil {
			return d.missingRatingEntryError(ctx, item, change)
		}
		state := manga.MyListStatus
		if change.RequireCompleted && state.Status != gomal.MangaStatusCompleted {
			return errors.New("MAL rating is waiting for a completed list entry")
		}
		previous := float64(state.Score)
		before = database.TrackerState{Exists: true, Status: state.Status, Progress: state.NumChaptersRead, Volumes: state.NumVolumesRead, Score: &previous}
	} else {
		anime, _, err := client.Anime.GetByID(ctx, mediaID, malAnimeStatusFields)
		if err != nil {
			return err
		}
		if anime == nil || anime.MyListStatus == nil {
			return d.missingRatingEntryError(ctx, item, change)
		}
		state := anime.MyListStatus
		if change.RequireCompleted && state.Status != gomal.AnimeStatusCompleted {
			return errors.New("MAL rating is waiting for a completed list entry")
		}
		previous := float64(state.Score)
		before = database.TrackerState{Exists: true, Status: state.Status, Progress: state.NumEpisodesWatched, Score: &previous}
	}
	chosen, err := ratingpolicy.Prepare(ctx, d.db, item, change.Score, before.Score, ratingpolicy.IntegerScore)
	if err != nil {
		return err
	}
	rounded = int(math.Round(chosen))
	if chosen > 0 && rounded < 1 {
		rounded = 1
	}
	if *before.Score == float64(rounded) {
		if err := d.db.RecordRatingMatch(ctx, item.ID); err != nil {
			return err
		}
		return outbox.ErrSuperseded
	}
	desired := float64(rounded)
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
	if item.MediaType == "rate_manga" {
		updated, _, err := client.Manga.UpdateStatus(ctx, mediaID, &gomal.UpdateMangaStatusInput{Score: &rounded})
		if err != nil {
			return err
		}
		if updated == nil || updated.Score != rounded {
			return fmt.Errorf("MAL did not confirm the requested score %d", rounded)
		}
	} else {
		updated, _, err := client.Anime.UpdateStatus(ctx, mediaID, &gomal.UpdateStatusInput{Score: &rounded})
		if err != nil {
			return err
		}
		if updated == nil || updated.Score != rounded {
			return fmt.Errorf("MAL did not confirm the requested score %d", rounded)
		}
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
		return errors.New("MAL rating is waiting for an existing list entry")
	}
	if d.db != nil {
		waiting, err := d.db.HasPendingEntryWrite(ctx, item.UserID, item.Tracker, item.MediaItemID, item.TargetMediaID)
		if err != nil {
			return fmt.Errorf("MAL rating: check pending entry write: %w", err)
		}
		if waiting {
			return errors.New("MAL rating is waiting for an existing list entry")
		}
	}
	return fmt.Errorf("%w: MAL rating could not be applied because this title has no MyAnimeList list entry yet; add it without changing reading progress and retry", outbox.ErrPermanent)
}

func isAutomaticRatingKey(key string) bool {
	return strings.HasPrefix(key, "plex-rating:") ||
		strings.HasPrefix(key, "jellyfin-rating:") ||
		strings.HasPrefix(key, "dango-fullscan:") ||
		strings.HasPrefix(key, "dango-playback-rating:")
}
