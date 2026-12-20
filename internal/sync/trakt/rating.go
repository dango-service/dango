package trakt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/ratingpolicy"
	gotrakt "github.com/dango-service/go-trakt"
)

func (d *Dispatcher) dispatchRating(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem) error {
	return d.dispatchRatingWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchRatingWithRequest(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	var change *model.RatingChange
	fromDB := false
	if d.db != nil && item.ID != "" {
		var err error
		change, err = d.db.GetRatingChange(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("trakt dispatcher: read rating change: %w", err)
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
		return errors.New("trakt dispatcher: valid rating change is required")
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
	if probe.MediaType == "anime" {
		// Trakt separates anime series (show catalog) and anime movies (movie catalog).
		if strings.EqualFold(item.VideoFormat, "movie") {
			probe.MediaType = "movie"
		} else {
			probe.MediaType = "show"
		}
	}
	if probe.MediaType != "show" && probe.MediaType != "movie" {
		return fmt.Errorf("%w: trakt dispatcher: %s does not support ratings", contracts.ErrNotSupported, probe.MediaType)
	}
	ids, err := exactRatingIDs(ctx, client, &probe)
	if err != nil {
		return fmt.Errorf("trakt dispatcher: resolve rating target: %w", err)
	}
	if traktIDString(ids) == "" {
		return errors.New("trakt dispatcher: rating target has no Trakt ID")
	}
	item.TargetMediaID = "trakt:" + traktIDString(ids)
	if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
		return err
	}
	if change.RequireCompleted {
		completed, err := completedRatingTarget(ctx, client, &probe, ids)
		if err != nil {
			return fmt.Errorf("trakt dispatcher: check completed rating target: %w", err)
		}
		if !completed {
			return errors.New("trakt dispatcher: rating is waiting for completed watch history")
		}
	}
	before, err := ReadRating(ctx, client, item)
	if err != nil {
		return fmt.Errorf("trakt dispatcher: read previous rating: %w", err)
	}
	if before.Score != nil {
		if written, err := ratingAlreadyWrittenByEvent(ctx, d.db, item.ID, item.TargetMediaID, *before.Score); err != nil {
			return err
		} else if written {
			if fromDB {
				if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
					return err
				} else if !current {
					return outbox.ErrSuperseded
				}
			}
			// An earlier attempt of this same event wrote the score but its
			// verification read was stale. Keep the original Undo snapshot.
			return nil
		}
	}
	chosen, err := ratingpolicy.Prepare(ctx, d.db, item, change.Score, before.Score, ratingpolicy.IntegerScore)
	if err != nil {
		return err
	}
	score := normalizeRating(chosen)
	if before.Score != nil && *before.Score == score {
		if err := d.db.RecordRatingMatch(ctx, item.ID); err != nil {
			return err
		}
		return outbox.ErrSuperseded
	}
	after := before
	after.Score = &score
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return fmt.Errorf("trakt dispatcher: save rating undo state: %w", err)
	}
	if fromDB {
		if current, err := d.db.IsRatingChangeCurrent(ctx, item.ID); err != nil {
			return err
		} else if !current {
			return outbox.ErrSuperseded
		}
	}
	if err := SetRating(ctx, client, item, score); err != nil {
		return fmt.Errorf("trakt dispatcher: update rating: %w", err)
	}
	// Trakt's ratings list is eventually consistent; re-read briefly before
	// declaring that an accepted write was not applied.
	var verified database.TrackerState
	for attempt := 0; ; attempt++ {
		verified, err = ReadRating(ctx, client, item)
		if err == nil && verified.Score != nil && *verified.Score == score {
			return nil
		}
		if attempt >= 2 {
			if err != nil {
				return fmt.Errorf("trakt dispatcher: verify rating: %w", err)
			}
			return errors.New("trakt dispatcher: requested rating was not applied")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(ratingVerifyDelay):
		}
	}
}

var ratingVerifyDelay = 750 * time.Millisecond

// ratingAlreadyWrittenByEvent reports whether a previous attempt of this event
// saved an Undo snapshot that changed the remote score to the observed value.
func ratingAlreadyWrittenByEvent(ctx context.Context, db *database.DB, eventID, targetMediaID string, score float64) (bool, error) {
	if db == nil || eventID == "" {
		return false, nil
	}
	snapshot, err := db.GetUndoSnapshot(ctx, eventID)
	if err != nil || snapshot == nil || snapshot.UndoneAt != nil || snapshot.After.Score == nil {
		return false, err
	}
	if targetMediaID != "" && snapshot.TargetMediaID != targetMediaID {
		return false, nil
	}
	if *snapshot.After.Score != score {
		return false, nil
	}
	return snapshot.Before.Score == nil || *snapshot.Before.Score != score, nil
}

func exactRatingIDs(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem) (gotrakt.IDs, error) {
	for _, candidate := range []string{item.TargetMediaID, item.MediaItemID} {
		if raw, ok := strings.CutPrefix(candidate, "trakt:"); ok {
			ids := gotrakt.IDs{}
			if setTraktTargetID(&ids, raw) {
				return ids, nil
			}
		}
	}
	for _, candidate := range []string{item.TargetMediaID, item.MediaItemID} {
		provider, id, _ := strings.Cut(candidate, ":")
		if provider != "tvdb" && provider != "tmdb" && provider != "imdb" {
			continue
		}
		results, _, err := client.Search.FindByExternalID(ctx, provider, id, gotrakt.WithSearchType(item.MediaType))
		if err != nil {
			return gotrakt.IDs{}, err
		}
		var ids gotrakt.IDs
		for _, result := range results {
			if result == nil {
				continue
			}
			var found gotrakt.IDs
			if item.MediaType == "movie" && result.Movie != nil {
				found = result.Movie.IDs
			} else if item.MediaType == "show" && result.Show != nil {
				found = result.Show.IDs
			}
			if traktIDString(found) == "" {
				continue
			}
			if traktIDString(ids) != "" && !sameRatingTarget(ids, found) {
				return gotrakt.IDs{}, errors.New("multiple Trakt items match the rating target")
			}
			ids = found
		}
		if traktIDString(ids) != "" {
			return ids, nil
		}
	}
	return gotrakt.IDs{}, errors.New("rating needs an exact Trakt or external catalog ID")
}

// ReadRating reads only the authenticated user's score, never a catalog average.
// A zero score represents no personal rating and is safe to store for Undo.
func ReadRating(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem) (database.TrackerState, error) {
	state := database.TrackerState{Exists: true}
	score := float64(0)
	state.Score = &score
	ids := gotrakt.IDs{}
	if raw, ok := strings.CutPrefix(item.TargetMediaID, "trakt:"); !ok || !setTraktTargetID(&ids, raw) {
		return state, errors.New("rating needs a resolved Trakt target")
	}
	mediaType := "shows"
	if traktRatingIsMovie(item) {
		mediaType = "movies"
	}
	for page := 1; page <= 1000; page++ {
		ratings, response, err := client.Sync.GetRatings(ctx, mediaType, gotrakt.WithSyncPage(page), gotrakt.WithSyncLimit(100))
		if err != nil {
			return state, err
		}
		for _, rating := range ratings {
			if rating == nil {
				continue
			}
			var found gotrakt.IDs
			if mediaType == "movies" && rating.Movie != nil {
				found = rating.Movie.IDs
			} else if mediaType == "shows" && rating.Show != nil {
				found = rating.Show.IDs
			}
			if sameRatingTarget(ids, found) {
				if rating.Rating < 1 || rating.Rating > 10 {
					return state, errors.New("Trakt returned an invalid personal rating")
				}
				score = float64(rating.Rating)
				return state, nil
			}
		}
		if ratingPageDone(response, page, len(ratings)) {
			return state, nil
		}
	}
	return state, errors.New("Trakt ratings exceeded the pagination limit")
}

// SetRating changes only the rating endpoint. Zero removes the personal score.
func SetRating(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, score float64) error {
	if math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 10 {
		return errors.New("Trakt rating must be between zero and ten")
	}
	ids := gotrakt.IDs{}
	if raw, ok := strings.CutPrefix(item.TargetMediaID, "trakt:"); !ok || !setTraktTargetID(&ids, raw) {
		return errors.New("rating needs a resolved Trakt target")
	}
	score = normalizeRating(score)
	input := &gotrakt.SyncItems{}
	if traktRatingIsMovie(item) {
		input.Movies = []*gotrakt.SyncMovie{{IDs: ids, Rating: int(score)}}
	} else {
		input.Shows = []*gotrakt.SyncShow{{IDs: ids, Rating: int(score)}}
	}
	var result *gotrakt.SyncResult
	var err error
	if score == 0 {
		result, _, err = client.Sync.RemoveRatings(ctx, input)
	} else {
		result, _, err = client.Sync.AddRatings(ctx, input)
	}
	if err != nil {
		return err
	}
	if result == nil {
		return errors.New("Trakt returned no rating result")
	}
	for kind, rejected := range result.NotFound {
		if rejected == nil {
			continue
		}
		if entries, ok := rejected.([]any); ok && len(entries) == 0 {
			continue
		}
		return fmt.Errorf("Trakt did not find requested %s rating (not_found)", kind)
	}
	return nil
}

func traktRatingIsMovie(item *model.OutboxItem) bool {
	if item == nil {
		return false
	}
	base := strings.TrimPrefix(item.MediaType, "rate_")
	return base == "movie" || (base == "anime" && strings.EqualFold(item.VideoFormat, "movie"))
}

func normalizeRating(score float64) float64 {
	rounded := math.Round(score)
	if score > 0 && rounded == 0 {
		return 1
	}
	return rounded
}

func sameRatingTarget(want, found gotrakt.IDs) bool {
	return (want.Trakt > 0 && want.Trakt == found.Trakt) || (want.Slug != "" && want.Slug == found.Slug)
}

func ratingPageDone(response *gotrakt.Response, page, count int) bool {
	if response != nil && response.Response != nil {
		if pages, err := strconv.Atoi(response.Header.Get("X-Pagination-Page-Count")); err == nil && pages >= page {
			return page >= pages
		}
	}
	return count < 100
}

// Trakt has no completed list bucket. A movie is completed when it has real
// watch history; a finished show requires every catalog episode to be watched.
func completedRatingTarget(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, ids gotrakt.IDs) (bool, error) {
	wanted := make(map[database.TrackerEpisode]bool)
	mediaType := "movies"
	if !traktRatingIsMovie(item) {
		mediaType = "episodes"
		show, _, err := client.Shows.GetByID(ctx, traktIDString(ids))
		if err != nil {
			return false, err
		}
		seasons, _, err := client.Shows.GetSeasons(ctx, traktIDString(ids))
		if err != nil {
			return false, err
		}
		now := time.Now()
		catalogIncomplete := false
		for _, season := range seasons {
			if season == nil || season.Number <= 0 {
				continue
			}
			airedInSeason := 0
			for _, episode := range season.Episodes {
				if episode == nil || episode.Number <= 0 {
					continue
				}
				if date, err := time.Parse(time.RFC3339, episode.FirstAired); err == nil && date.After(now) {
					catalogIncomplete = true
					continue
				}
				wanted[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
				airedInSeason++
			}
			if len(season.Episodes) == 0 && season.AiredEpisodes > 0 {
				for number := 1; number <= season.AiredEpisodes; number++ {
					wanted[database.TrackerEpisode{Season: season.Number, Number: number}] = true
				}
				airedInSeason = season.AiredEpisodes
			}
			if season.EpisodeCount > 0 && airedInSeason < season.EpisodeCount {
				catalogIncomplete = true
			}
		}
		if len(wanted) == 0 || catalogIncomplete {
			return false, nil
		}
		if show != nil && show.AiredEpisodes > 0 && len(wanted) != show.AiredEpisodes {
			return false, nil
		}
	}
	for page := 1; page <= 1000; page++ {
		history, response, err := client.Sync.GetHistory(ctx, mediaType, gotrakt.WithSyncPage(page), gotrakt.WithSyncLimit(100))
		if err != nil {
			return false, err
		}
		for _, watched := range history {
			if watched == nil {
				continue
			}
			if mediaType == "movies" && watched.Movie != nil && sameRatingTarget(ids, watched.Movie.IDs) {
				return true, nil
			}
			if mediaType == "episodes" && watched.Show != nil && watched.Episode != nil && sameRatingTarget(ids, watched.Show.IDs) {
				delete(wanted, database.TrackerEpisode{Season: watched.Episode.Season, Number: watched.Episode.Number})
				if len(wanted) == 0 {
					return true, nil
				}
			}
		}
		if ratingPageDone(response, page, len(history)) {
			return false, nil
		}
	}
	return false, errors.New("Trakt watch history exceeded the pagination limit")
}
