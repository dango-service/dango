package trakt

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/historyutil"
	gotrakt "github.com/dango-service/go-trakt"
)

// ReadHistory returns individual plays in the event's exact episode scope.
// Keeping history IDs, rather than only episode numbers, preserves rewatches.
func ReadHistory(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, scope []database.TrackerEpisode) (database.TrackerState, error) {
	return readHistory(ctx, client, item, scope, nil)
}

func readHistory(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, scope []database.TrackerEpisode, plays *[]*gotrakt.HistoryItem) (database.TrackerState, error) {
	state := database.TrackerState{WatchStateComplete: true}
	if item.MediaType != "movie" {
		season := item.SeasonNumber
		if season < 0 {
			season = 1
		}
		state.ProgressSeason = &season
	}
	id, ok := strings.CutPrefix(item.TargetMediaID, "trakt:")
	if !ok || id == "" {
		return state, errors.New("history needs a resolved Trakt target")
	}
	wantedIDs := gotrakt.IDs{}
	if !setTraktTargetID(&wantedIDs, id) {
		return state, errors.New("history needs a valid Trakt target")
	}
	kind := "shows"
	if item.MediaType == "movie" {
		kind = "movies"
	}
	wanted := make(map[database.TrackerEpisode]bool, len(scope))
	for _, episode := range scope {
		wanted[episode] = true
	}
	seen := make(map[int64]bool)
	episodes := make(map[database.TrackerEpisode]bool)
	for page := 1; page <= 1000; page++ {
		history, response, err := client.Sync.GetItemHistory(ctx, kind, id, gotrakt.WithSyncPage(page), gotrakt.WithSyncLimit(100))
		if err != nil {
			return state, err
		}
		newItems := 0
		for _, play := range history {
			if play == nil || play.ID <= 0 {
				return state, errors.New("Trakt returned a history play without an ID")
			}
			if seen[play.ID] {
				continue
			}
			seen[play.ID] = true
			newItems++
			var actualIDs gotrakt.IDs
			if kind == "movies" && play.Movie != nil {
				actualIDs = play.Movie.IDs
			} else if kind != "movies" && play.Show != nil {
				actualIDs = play.Show.IDs
			}
			if actualIDs.Trakt == 0 && actualIDs.Slug == "" {
				return state, errors.New("Trakt returned history without catalog identity")
			}
			if !sameRatingTarget(wantedIDs, actualIDs) {
				continue
			}
			if plays != nil {
				*plays = append(*plays, play)
			}
			if kind != "movies" {
				if play.Episode == nil {
					return state, errors.New("Trakt returned episode history without episode coordinates")
				}
				ep := database.TrackerEpisode{Season: play.Episode.Season, Number: play.Episode.Number}
				if !wanted[ep] {
					continue
				}
				episodes[ep] = true
				if ep.Season == *state.ProgressSeason && ep.Number > state.Progress {
					state.Progress = ep.Number
				}
			}
			state.HistoryIDs = append(state.HistoryIDs, play.ID)
		}
		if ratingPageDone(response, page, len(history)) {
			state.Exists = len(state.HistoryIDs) > 0
			state.EpisodeWatched = state.Exists
			for ep := range episodes {
				state.Episodes = append(state.Episodes, ep)
			}
			sort.Slice(state.HistoryIDs, func(i, j int) bool { return state.HistoryIDs[i] < state.HistoryIDs[j] })
			return state, nil
		}
		if newItems == 0 {
			return state, errors.New("Trakt repeated a history page")
		}
	}
	return state, errors.New("Trakt history exceeded the pagination limit")
}

func (d *Dispatcher) dispatchHistory(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, ids gotrakt.IDs, backfill bool) error {
	return d.dispatchHistoryWithinRangeWithRequest(ctx, client, item, ids, backfill, 1, nil)
}

func (d *Dispatcher) dispatchHistoryWithinRange(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, ids gotrakt.IDs, backfill bool, firstEpisode int) error {
	return d.dispatchHistoryWithinRangeWithRequest(ctx, client, item, ids, backfill, firstEpisode, nil)
}

func (d *Dispatcher) dispatchHistoryWithinRangeWithRequest(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, ids gotrakt.IDs, backfill bool, firstEpisode int, req *contracts.SyncRequest) error {
	if item.TargetMediaID == "" || !strings.HasPrefix(item.TargetMediaID, "trakt:") {
		return errors.New("Trakt watch history needs a resolved catalog ID before it can be reversed")
	}
	season := item.SeasonNumber
	if season < 0 {
		season = 1
	}
	scope := []database.TrackerEpisode{{Season: season, Number: item.EpisodeNumber}}
	if backfill && item.MediaType != "movie" && season != 0 {
		scope = nil
		if firstEpisode < 1 || firstEpisode > item.EpisodeNumber {
			return errors.New("Trakt backfill episode range is outside the accepted mapping")
		}
		for number := firstEpisode; number <= item.EpisodeNumber; number++ {
			scope = append(scope, database.TrackerEpisode{Season: season, Number: number})
		}
	}
	var beforePlays []*gotrakt.HistoryItem
	before, err := readHistory(ctx, client, item, scope, &beforePlays)
	if err != nil {
		return fmt.Errorf("trakt dispatcher: read history before sync: %w", err)
	}
	saved, err := d.db.GetUndoSnapshot(ctx, item.ID)
	if err != nil {
		return err
	}
	if saved != nil {
		if saved.TargetMediaID != "" && item.TargetMediaID != "" && saved.TargetMediaID != item.TargetMediaID {
			return fmt.Errorf("trakt retry destination %s does not match saved undo target %s", item.TargetMediaID, saved.TargetMediaID)
		}
		if !saved.Before.WatchStateComplete {
			return errors.New("Trakt retry has no complete original history snapshot")
		}
		if saved.After.WatchStateComplete {
			owned := historyDifference(saved.After.HistoryIDs, saved.Before.HistoryIDs)
			if len(owned) > 0 && historyContains(before.HistoryIDs, owned) {
				return d.saveHistoryEventStates(ctx, client, item, withoutHistoryPlays(beforePlays, owned), beforePlays)
			}
		}
		if !sameHistory(before.HistoryIDs, saved.Before.HistoryIDs) {
			return errors.New("Trakt history changed during an unconfirmed sync; refusing to duplicate or guess the previous write")
		}
		before = saved.Before
	}
	autoRewatch := true
	progressEnabled := true
	if d.db != nil && item.UserID != "" {
		if settings, err := d.db.GetSyncSettings(ctx, item.UserID); err == nil && settings != nil {
			autoRewatch = settings.AutoRewatch
		}
		if rules, err := d.db.GetSyncRules(ctx, item.UserID); err == nil && rules != nil && rules.Progress != nil {
			progressEnabled = *rules.Progress
		}
	}
	if !progressEnabled {
		return outbox.ErrSuperseded
	}
	var observation *model.PlaybackObservation
	if d.db != nil && item.ID != "" {
		observation, err = d.db.GetPlaybackObservation(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	historical := (observation != nil && observation.Historical) || (observation == nil && req != nil && req.Historical)
	// A library snapshot proves that an episode was watched, not that another
	// play occurred. Live observations can still record genuine rewatches when
	// AutoRewatch is enabled.
	if (historical || !autoRewatch) && (!backfill || item.MediaType == "movie") && before.EpisodeWatched {
		return outbox.ErrSuperseded
	}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: database.TrackerState{}}); err != nil {
		return err
	}
	if !historical && (!backfill || item.MediaType == "movie") {
		input := &gotrakt.ScrobbleInput{Progress: 100}
		if item.MediaType == "movie" {
			input.Movie = &gotrakt.SyncMovie{Title: item.SeriesTitle, IDs: ids}
		} else {
			input.Show = &gotrakt.SyncShow{Title: item.SeriesTitle, IDs: ids}
			input.Episode = &gotrakt.SyncEpisode{Season: season, Number: item.EpisodeNumber}
		}
		result, _, err := client.Scrobble.Stop(ctx, input)
		if err == nil && result != nil && result.Action == "scrobble" && result.ID > 0 {
			if historyContains(before.HistoryIDs, []int64{result.ID}) {
				return fmt.Errorf("%w: Trakt returned a play already present in this title’s history", outbox.ErrSuperseded)
			}
			after := before
			after.Exists, after.EpisodeWatched, after.Progress = true, true, item.EpisodeNumber
			after.Episodes = append([]database.TrackerEpisode(nil), scope...)
			after.HistoryIDs = append(append([]int64(nil), before.HistoryIDs...), result.ID)
			if err := d.db.ConfirmUndoSnapshot(ctx, item.ID, after); err != nil {
				return err
			}
			// Scrobble timestamps belong to Trakt, not the queued observation.
			// Keep the confirmed ID for retry safety, then read its actual date.
			var afterPlays []*gotrakt.HistoryItem
			confirmed, err := readHistory(ctx, client, item, scope, &afterPlays)
			if err != nil {
				return fmt.Errorf("trakt dispatcher: read confirmed scrobble: %w", err)
			}
			if !historyContains(confirmed.HistoryIDs, []int64{result.ID}) {
				return errors.New("Trakt confirmed scrobble has not appeared in watch history yet")
			}
			return d.saveHistoryEventStates(ctx, client, item, beforePlays, afterPlays)
		}
		// A failed HTTP response can still follow an accepted write. Read first;
		// do not turn an ambiguous outcome into another watched play.
		current, readErr := ReadHistory(ctx, client, item, scope)
		if readErr != nil {
			return fmt.Errorf("trakt dispatcher: inspect uncertain scrobble: %w", readErr)
		}
		if errors.Is(err, gotrakt.ErrConflict) && current.EpisodeWatched {
			return fmt.Errorf("%w: Trakt declined a duplicate scrobble for this watched item", outbox.ErrSuperseded)
		}
		if !sameHistory(current.HistoryIDs, before.HistoryIDs) {
			return errors.New("Trakt scrobble outcome is unconfirmed; history changed, so no duplicate history was added")
		}
	}
	input := &gotrakt.SyncItems{}
	watchedAt := item.CreatedAt
	if observation != nil && observation.WatchedAt != nil {
		watchedAt = *observation.WatchedAt
	}
	if watchedAt.IsZero() {
		watchedAt = time.Now().UTC()
	}
	var requestedEpisodes []database.TrackerEpisode
	if item.MediaType == "movie" {
		input.Movies = []*gotrakt.SyncMovie{{Title: item.SeriesTitle, IDs: ids, WatchedAt: watchedAt.Format(time.RFC3339Nano)}}
	} else {
		episodes := make([]*gotrakt.SyncEpisode, 0, len(scope))
		alreadyWatched := make(map[database.TrackerEpisode]bool, len(before.Episodes))
		for _, ep := range before.Episodes {
			alreadyWatched[ep] = true
		}
		currentEp := database.TrackerEpisode{Season: season, Number: item.EpisodeNumber}
		for _, ep := range scope {
			if backfill && alreadyWatched[ep] && (historical || !autoRewatch || ep != currentEp) {
				continue
			}
			requestedEpisodes = append(requestedEpisodes, ep)
			episodes = append(episodes, &gotrakt.SyncEpisode{Number: ep.Number, WatchedAt: watchedAt.Format(time.RFC3339Nano)})
		}
		if len(episodes) == 0 {
			return outbox.ErrSuperseded
		}
		input.Shows = []*gotrakt.SyncShow{{Title: item.SeriesTitle, IDs: ids, Seasons: []*gotrakt.SyncSeason{{Number: season, Episodes: episodes}}}}
	}
	isMovie := item.MediaType == "movie"
	result, _, err := client.Sync.AddHistory(ctx, input)
	if err != nil {
		if errors.Is(err, gotrakt.ErrConflict) {
			if current, readErr := ReadHistory(ctx, client, item, scope); readErr == nil {
				if superseded := historyutil.SupersedeConflict(true, current, requestedEpisodes, isMovie, "Trakt"); superseded != nil {
					return superseded
				}
			}
		}
		return fmt.Errorf("trakt dispatcher: add reversible history: %w", err)
	}
	if result == nil || len(result.NotFound) > 0 && hasRejectedHistory(result.NotFound) {
		return errors.New("Trakt did not accept the requested history items")
	}
	var afterPlays []*gotrakt.HistoryItem
	after, err := readHistory(ctx, client, item, scope, &afterPlays)
	if err != nil {
		return fmt.Errorf("trakt dispatcher: verify added history: %w", err)
	}
	want := len(scope)
	if backfill && !isMovie {
		want = len(input.Shows[0].Seasons[0].Episodes)
	}
	if isMovie {
		want = 1
	}
	added := historyDifference(after.HistoryIDs, before.HistoryIDs)
	if len(added) != want || !historyContains(after.HistoryIDs, before.HistoryIDs) {
		if superseded := historyutil.SupersedeDeduplicated(len(added), before, after, requestedEpisodes, isMovie, "Trakt"); superseded != nil {
			return superseded
		}
		return errors.New("Trakt history was not confirmed with exactly the requested individual plays")
	}
	after.Episodes = append([]database.TrackerEpisode(nil), scope...)
	if err := d.db.ConfirmUndoSnapshot(ctx, item.ID, after); err != nil {
		return err
	}
	return d.saveHistoryEventStates(ctx, client, item, beforePlays, afterPlays)
}

func hasRejectedHistory(rejected map[string]any) bool {
	for _, value := range rejected {
		if items, ok := value.([]any); ok && len(items) == 0 || value == nil {
			continue
		}
		return true
	}
	return false
}

func historyDifference(after, before []int64) []int64 { return historyutil.Difference(after, before) }
func historyContains(have, wanted []int64) bool       { return historyutil.Contains(have, wanted) }
func sameHistory(left, right []int64) bool            { return historyutil.SameIDs(left, right) }
