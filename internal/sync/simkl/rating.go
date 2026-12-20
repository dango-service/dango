package simkl

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/ratingpolicy"
	"github.com/dango-service/dango/internal/sync/resolution"
	gosimkl "github.com/dango-service/go-simkl"
)

func (d *Dispatcher) dispatchRating(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) error {
	return d.dispatchRatingWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchRatingWithRequest(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	var change *model.RatingChange
	fromDB := false
	if d.db != nil && item.ID != "" {
		var err error
		change, err = d.db.GetRatingChange(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("simkl dispatcher: read rating change: %w", err)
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
	if change == nil || math.IsNaN(change.Score) || math.IsInf(change.Score, 0) || change.Score < 0 || change.Score > 10 {
		return errors.New("simkl dispatcher: valid rating change is required")
	}
	if fromDB {
		if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
			return err
		} else if !current {
			return outbox.ErrSuperseded
		}
	}
	probe := *item
	probe.MediaType = strings.TrimPrefix(item.MediaType, "rate_")
	if probe.MediaType != "anime" && probe.MediaType != "show" && probe.MediaType != "movie" {
		return fmt.Errorf("%w: simkl dispatcher: %s does not support ratings", contracts.ErrNotSupported, probe.MediaType)
	}
	ids, err := d.ratingIDs(ctx, client, &probe)
	if err != nil {
		return fmt.Errorf("simkl dispatcher: resolve rating target: %w", err)
	}
	id := ids.PrimaryID()
	if id <= 0 {
		return errors.New("simkl dispatcher: rating target has no Simkl ID")
	}
	item.TargetMediaID = "simkl:" + strconv.Itoa(id)
	if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
		return err
	}
	before, err := ReadRating(ctx, client, item)
	if err != nil {
		return fmt.Errorf("simkl dispatcher: read rating state: %w", err)
	}
	// Simkl automatically adds an absent item to a watchlist when it is rated.
	// Requiring an existing entry keeps rating-only tasks from changing status.
	if !before.Exists && change.Score == 0 {
		if err := d.db.RecordRatingMatch(ctx, item.ID); err != nil {
			return err
		}
		return outbox.ErrSuperseded
	}
	if change.RequireCompleted && (!before.Exists || before.Status != "completed") {
		return errors.New("simkl dispatcher: rating is waiting for a completed list entry")
	}
	if !before.Exists {
		return d.missingRatingEntryError(ctx, item, change)
	}
	chosen, err := ratingpolicy.Prepare(ctx, d.db, item, change.Score, before.Score, ratingpolicy.IntegerScore)
	if err != nil {
		return err
	}
	score := math.Round(chosen)
	if chosen > 0 && score == 0 {
		score = 1
	}
	if before.Score != nil && *before.Score == score {
		if err := d.db.RecordRatingMatch(ctx, item.ID); err != nil {
			return err
		}
		return outbox.ErrSuperseded
	}
	after := before
	after.Score = &score
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return fmt.Errorf("simkl dispatcher: save rating undo state: %w", err)
	}
	if fromDB {
		if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
			return err
		} else if !current {
			return outbox.ErrSuperseded
		}
	}
	if err := SetRating(ctx, client, item, score); err != nil {
		return fmt.Errorf("simkl dispatcher: update rating: %w", err)
	}
	verified, err := ReadRating(ctx, client, item)
	if err != nil {
		return fmt.Errorf("simkl dispatcher: verify rating: %w", err)
	}
	if !verified.Exists || verified.Score == nil || *verified.Score != score || verified.Status != before.Status || verified.Progress != before.Progress || !sameEpisodeHistory(verified.Episodes, before.Episodes) {
		return errors.New("simkl dispatcher: rating was not applied without changing watch state")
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
	if change.RequireCompleted || strings.HasPrefix(item.IdempotencyKey, "plex-rating:") || strings.HasPrefix(item.IdempotencyKey, "jellyfin-rating:") || strings.HasPrefix(item.IdempotencyKey, "dango-fullscan:") || strings.HasPrefix(item.IdempotencyKey, "dango-playback-rating:") {
		return errors.New("simkl dispatcher: rating is waiting for an existing list entry")
	}
	if d.db != nil {
		waiting, err := d.db.HasPendingEntryWrite(ctx, item.UserID, item.Tracker, item.MediaItemID, item.TargetMediaID)
		if err != nil {
			return fmt.Errorf("Simkl rating: check pending entry write: %w", err)
		}
		if waiting {
			return errors.New("simkl dispatcher: rating is waiting for an existing list entry")
		}
	}
	return fmt.Errorf("%w: Simkl rating could not be applied because this title has no Simkl list entry yet; add it without changing watch progress and retry", outbox.ErrPermanent)
}

// ReadRating reads the authenticated user's score with the watch state needed
// to ensure a score edit cannot implicitly add an item to a list.
func ReadRating(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) (database.TrackerState, error) {
	probe := *item
	probe.MediaType = strings.TrimPrefix(probe.MediaType, "rate_")
	if probe.MediaType != "anime" && probe.MediaType != "show" && probe.MediaType != "movie" {
		return database.TrackerState{}, errors.New("rating needs an anime, show, or movie target")
	}
	raw, ok := strings.CutPrefix(item.TargetMediaID, "simkl:")
	id, err := strconv.Atoi(raw)
	if !ok || err != nil || id <= 0 {
		return database.TrackerState{}, errors.New("rating needs a resolved Simkl target")
	}
	season := probe.SeasonNumber
	if probe.MediaType == "anime" {
		season = 0
	}
	state, err := ReadWatchState(ctx, client, &probe, id, season)
	if err != nil {
		return state, err
	}
	if state.Exists {
		if state.Score == nil {
			zero := 0.0
			state.Score = &zero
		}
		if math.IsNaN(*state.Score) || math.IsInf(*state.Score, 0) || *state.Score < 0 || *state.Score > 10 {
			return state, errors.New("Simkl returned an invalid personal rating")
		}
	}
	return state, nil
}

// SetRating writes only the rating endpoint. The caller must first confirm the
// item exists: Simkl can otherwise create a list entry when adding a rating.
func SetRating(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, score float64) error {
	if math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 10 {
		return errors.New("Simkl rating must be between zero and ten")
	}
	raw, ok := strings.CutPrefix(item.TargetMediaID, "simkl:")
	id, err := strconv.Atoi(raw)
	if !ok || err != nil || id <= 0 {
		return errors.New("rating needs a resolved Simkl target")
	}
	rounded := math.Round(score)
	if score > 0 && rounded == 0 {
		rounded = 1
	}
	score = rounded
	entry := &gosimkl.SyncItem{IDs: gosimkl.IDs{Simkl: id}, Rating: score}
	input := &gosimkl.RatingsInput{}
	switch strings.TrimPrefix(item.MediaType, "rate_") {
	case "anime":
		input.Anime = []*gosimkl.SyncItem{entry}
	case "movie":
		input.Movies = []*gosimkl.SyncItem{entry}
	case "show":
		input.Shows = []*gosimkl.SyncItem{entry}
	default:
		return errors.New("rating needs an anime, show, or movie target")
	}
	var result *gosimkl.SyncResult
	if score == 0 {
		result, _, err = client.Sync.RemoveRatings(ctx, input)
	} else {
		result, _, err = client.Sync.AddRatings(ctx, input)
	}
	if err != nil {
		return simklScopeHint(err)
	}
	return checkSyncResult(result)
}

func (d *Dispatcher) ratingIDs(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) (gosimkl.IDs, error) {
	if raw, ok := strings.CutPrefix(item.TargetMediaID, "simkl:"); ok {
		if id, err := strconv.Atoi(raw); err == nil && id > 0 {
			return gosimkl.IDs{Simkl: id}, nil
		}
	}
	if item.MediaType != "anime" {
		return exactRatingIDs(ctx, client, item)
	}
	candidates := []string{item.TargetMediaID, item.MediaItemID}
	if item.EpisodeNumber > 0 && d.mappingsSvc != nil {
		for _, tracker := range []string{"simkl", "mal", "anilist"} {
			probe := *item
			target, applied, err := resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, &probe, tracker)
			if err != nil {
				return gosimkl.IDs{}, err
			}
			if applied && target != "" {
				if tracker == "simkl" {
					if id, err := strconv.Atoi(target); err == nil && id > 0 {
						return gosimkl.IDs{Simkl: id}, nil
					}
				}
				candidates = append(candidates, tracker+":"+target)
			}
		}
	}
	for _, candidate := range candidates {
		provider, id, _ := strings.Cut(candidate, ":")
		if provider != "anilist" && provider != "mal" && provider != "anidb" {
			continue
		}
		found, _, err := client.Search.FindByExternalID(ctx, provider, id)
		if err != nil {
			return gosimkl.IDs{}, err
		}
		var resolved gosimkl.IDs
		for _, result := range found {
			if result == nil || result.Type != "anime" || result.IDs.PrimaryID() <= 0 {
				continue
			}
			if resolved.PrimaryID() > 0 && resolved.PrimaryID() != result.IDs.PrimaryID() {
				return gosimkl.IDs{}, errors.New("multiple Simkl anime match the rating target")
			}
			resolved = result.IDs
		}
		if resolved.PrimaryID() > 0 {
			return resolved, nil
		}
	}
	return gosimkl.IDs{}, errors.New("rating needs an exact Simkl, AniList, MAL, or AniDB anime ID")
}

func exactRatingIDs(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) (gosimkl.IDs, error) {
	for _, candidate := range []string{item.TargetMediaID, item.MediaItemID} {
		provider, id, _ := strings.Cut(candidate, ":")
		if provider != "tvdb" && provider != "tmdb" && provider != "imdb" {
			continue
		}
		results, _, err := client.Search.FindByExternalID(ctx, provider, id, func(params url.Values) {
			if provider == "tmdb" {
				params.Set("type", item.MediaType)
			}
		})
		if err != nil {
			return gosimkl.IDs{}, err
		}
		var ids gosimkl.IDs
		for _, result := range results {
			if result == nil || result.IDs.PrimaryID() <= 0 || !simklResultMatchesType(result.Type, item.MediaType) {
				continue
			}
			if ids.PrimaryID() > 0 && ids.PrimaryID() != result.IDs.PrimaryID() {
				return gosimkl.IDs{}, errors.New("multiple Simkl items match the rating target")
			}
			ids = result.IDs
		}
		if ids.PrimaryID() > 0 {
			return ids, nil
		}
	}
	return gosimkl.IDs{}, errors.New("rating needs an exact Simkl or external catalog ID")
}
