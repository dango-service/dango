package simkl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/historyutil"
	gosimkl "github.com/dango-service/go-simkl"
)

func (d *Dispatcher) dispatchHistory(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, ids gosimkl.IDs) error {
	return d.dispatchHistoryWithEpisodes(ctx, client, item, ids, nil)
}

func (d *Dispatcher) dispatchHistoryWithEpisodes(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, ids gosimkl.IDs, explicit []model.HistoryEpisode) error {
	if ids.PrimaryID() <= 0 {
		resolved, err := d.ratingIDs(ctx, client, item)
		if err != nil {
			// An existing list can provide its authoritative Simkl ID even if
			// external-ID search is unavailable. Never use a title guess here.
			listed, listErr := existingHistoryIDs(ctx, client, item.MediaType, ids)
			if listErr != nil {
				return fmt.Errorf("resolve reversible Simkl history: %w (list identity lookup: %v)", err, listErr)
			}
			if listed.PrimaryID() <= 0 {
				return fmt.Errorf("resolve reversible Simkl history: the target cannot be identified before writing: %w", err)
			}
			resolved = listed
		}
		ids = resolved
		item.TargetMediaID = "simkl:" + strconv.Itoa(ids.PrimaryID())
		if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
			return err
		}
	}
	season := item.SeasonNumber
	if strings.EqualFold(item.MediaType, "anime") {
		season = nativeAnimeSeason(season)
	} else if season < 0 {
		season = 1
	}
	before, err := ReadWatchState(ctx, client, item, ids.PrimaryID(), season)
	if err != nil {
		return fmt.Errorf("simkl dispatcher: read history before sync: %w", err)
	}
	if !before.WatchStateComplete {
		return errors.New("Simkl did not expose complete watched episode history; refusing a non-reversible sync")
	}
	if before.Exists && before.Status == "" {
		return errors.New("Simkl omitted the previous list status; refusing a non-reversible sync")
	}
	saved, err := d.db.GetUndoSnapshot(ctx, item.ID)
	if err != nil {
		return err
	}
	backfill := false
	autoResumeAbandoned := true
	autoRewatch := true
	progressEnabled := true
	if d.db != nil && item.UserID != "" {
		if settings, err := d.db.GetSyncSettings(ctx, item.UserID); err == nil && settings != nil {
			backfill = settings.BackfillPreviousEpisodes
			autoResumeAbandoned = settings.AutoResumeAbandoned
			autoRewatch = settings.AutoRewatch
		}
		if rules, err := d.db.GetSyncRules(ctx, item.UserID); err == nil && rules != nil && rules.Progress != nil {
			progressEnabled = *rules.Progress
		}
	}
	var observation *model.PlaybackObservation
	if d.db != nil && item.ID != "" {
		if obs, obsErr := d.db.GetPlaybackObservation(ctx, item.ID); obsErr == nil {
			observation = obs
		} else {
			return obsErr
		}
	}
	historical := observation != nil && observation.Historical
	if saved != nil {
		if saved.TargetMediaID != "" && item.TargetMediaID != "" && saved.TargetMediaID != item.TargetMediaID {
			return fmt.Errorf("simkl retry destination %s does not match saved undo target %s", item.TargetMediaID, saved.TargetMediaID)
		}
		if saved.After.WatchStateComplete && sameWatchState(before, saved.After) {
			return nil
		}
		if saved.Before.WatchStateComplete && sameSimklPendingTargetState(item, explicit, backfill, season, saved.Before, before) {
			if err := d.db.ConfirmUndoSnapshot(ctx, item.ID, before); err != nil {
				return err
			}
			return d.db.ResolvePendingEpisodeReview(ctx, item.UserID, "simkl", item.IdempotencyKey)
		}
		if !saved.Before.WatchStateComplete || !sameWatchState(before, saved.Before) {
			return errors.New("Simkl history changed during an unconfirmed sync; refusing to guess or overwrite it")
		}
		before = saved.Before
	}
	if !progressEnabled {
		return outbox.ErrSuperseded
	}
	if !autoResumeAbandoned && (strings.EqualFold(before.Status, "hold") || strings.EqualFold(before.Status, "dropped")) {
		return outbox.ErrSuperseded
	}
	entry := &gosimkl.SyncItem{Title: item.SeriesTitle, IDs: ids}
	wanted := make(map[database.TrackerEpisode]bool)
	for _, ep := range before.Episodes {
		wanted[ep] = true
	}
	if !strings.EqualFold(item.MediaType, "movie") {
		requested := explicit
		if requested == nil {
			first := item.EpisodeNumber
			if backfill && season != 0 {
				first = 1
			}
			for number := first; number <= item.EpisodeNumber; number++ {
				ep := model.HistoryEpisode{Season: season, Number: number}
				if number == item.EpisodeNumber && observation != nil && observation.WatchedAt != nil {
					ep.WatchedAt = observation.WatchedAt
				}
				requested = append(requested, ep)
			}
		}
		targetCoord := database.TrackerEpisode{Season: season, Number: item.EpisodeNumber}
		for _, episode := range requested {
			coordinate := database.TrackerEpisode{Season: episode.Season, Number: episode.Number}
			if strings.EqualFold(item.MediaType, "anime") {
				coordinate.Season = nativeAnimeSeason(episode.Season)
			}
			if wanted[coordinate] && (historical || !autoRewatch || backfill || coordinate != targetCoord) {
				continue
			}
			wanted[coordinate] = true
			wire := gosimkl.SyncEpisode{Number: episode.Number, Season: coordinate.Season}
			if episode.WatchedAt != nil {
				wire.WatchedAt = episode.WatchedAt.UTC().Format(time.RFC3339Nano)
			}
			entry.Episodes = append(entry.Episodes, wire)
		}
		if len(entry.Episodes) == 0 {
			return outbox.ErrSuperseded
		}
	} else {
		if before.EpisodeWatched && (historical || !autoRewatch) {
			return outbox.ErrSuperseded
		}
	}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: database.TrackerState{}}); err != nil {
		return err
	}
	input := HistoryPayload(item.MediaType, entry)
	result, _, writeErr := client.Sync.AddHistory(ctx, input)
	if writeErr == nil {
		writeErr = checkSyncResult(result)
	}
	if isSimklPremiumError(writeErr) {
		return outbox.ErrSuperseded
	}
	if writeErr != nil {
		// Check an uncertain write before trying the legacy scrobble fallback.
		current, err := ReadWatchState(ctx, client, item, ids.PrimaryID(), season)
		if err != nil {
			return err
		}
		requested := make([]database.TrackerEpisode, 0, len(wanted))
		for ep := range wanted {
			requested = append(requested, ep)
		}
		if superseded := historyutil.SupersedeConflict(isSimklConflictError(writeErr), current, requested, item.MediaType == "movie", "Simkl"); superseded != nil {
			return superseded
		}
		if !sameWatchState(current, before) {
			return fmt.Errorf("Simkl history outcome is unconfirmed; no second write was attempted: %w", writeErr)
		}
		if (backfill || explicit != nil || season == 0) && item.MediaType != "movie" {
			return writeErr
		}
		scrobble := &gosimkl.ScrobbleInput{Progress: 100, Episode: &gosimkl.SyncEpisode{Number: item.EpisodeNumber, Season: season}}
		switch strings.ToLower(item.MediaType) {
		case "anime":
			scrobble.Anime = entry
		case "movie":
			scrobble.Movie, scrobble.Episode = entry, nil
		default:
			scrobble.Show = entry
		}
		if _, _, err := client.Scrobble.Stop(ctx, scrobble); err != nil {
			if isSimklPremiumError(err) {
				return outbox.ErrSuperseded
			}
			return simklScopeHint(err)
		}
	}
	after, err := ReadWatchState(ctx, client, item, ids.PrimaryID(), season)
	if err != nil {
		return fmt.Errorf("simkl dispatcher: verify history after sync: %w", err)
	}
	if !after.WatchStateComplete || !after.Exists || after.Status == "" {
		return errors.New("Simkl did not confirm complete watched history after sync")
	}
	if item.MediaType == "movie" {
		if !after.EpisodeWatched {
			return errors.New("Simkl did not confirm the watched movie")
		}
	} else {
		afterSet := make(map[database.TrackerEpisode]bool, len(after.Episodes))
		for _, ep := range after.Episodes {
			afterSet[ep] = true
		}
		for ep := range wanted {
			if !afterSet[ep] {
				return errors.New("Simkl did not apply exactly the requested episode changes")
			}
		}
	}
	if err := d.db.ConfirmUndoSnapshot(ctx, item.ID, after); err != nil {
		return err
	}
	return d.db.ResolvePendingEpisodeReview(ctx, item.UserID, "simkl", item.IdempotencyKey)
}

func existingHistoryIDs(ctx context.Context, client *gosimkl.Client, mediaType string, wanted gosimkl.IDs) (gosimkl.IDs, error) {
	kind := "shows"
	if mediaType == "anime" {
		kind = "anime"
	} else if mediaType == "movie" {
		kind = "movies"
	}
	collection, _, err := client.Sync.GetAllItems(ctx, kind, "all")
	if err != nil {
		return gosimkl.IDs{}, err
	}
	if collection == nil {
		return gosimkl.IDs{}, errors.New("Simkl returned no list")
	}
	entries := collection.Shows
	if kind == "anime" {
		entries = collection.Anime
	} else if kind == "movies" {
		entries = collection.Movies
	}
	var found gosimkl.IDs
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		media := entry.Show
		if kind == "movies" {
			media = entry.Movie
		}
		if media == nil || media.IDs.PrimaryID() <= 0 {
			continue
		}
		ids := media.IDs
		match := wanted.MAL != "" && wanted.MAL == ids.MAL || wanted.AniList != "" && wanted.AniList == ids.AniList || wanted.AniDB != "" && wanted.AniDB == ids.AniDB || wanted.IMDb != "" && wanted.IMDb == ids.IMDb || wanted.TVDB != "" && wanted.TVDB == ids.TVDB || wanted.TMDB != "" && wanted.TMDB == ids.TMDB
		if !match {
			continue
		}
		if found.PrimaryID() > 0 && found.PrimaryID() != ids.PrimaryID() {
			return gosimkl.IDs{}, errors.New("multiple Simkl entries match this external identity")
		}
		found = ids
	}
	return found, nil
}

func sameWatchState(left, right database.TrackerState) bool {
	return left.Exists == right.Exists && left.Status == right.Status && left.Progress == right.Progress && sameEpisodeHistory(left.Episodes, right.Episodes)
}

func sameSimklPendingTargetState(item *model.OutboxItem, explicit []model.HistoryEpisode, backfill bool, season int, savedBefore, current database.TrackerState) bool {
	if !current.WatchStateComplete || !current.Exists || current.Status == "" {
		return false
	}
	if strings.EqualFold(item.MediaType, "movie") {
		return !savedBefore.EpisodeWatched && current.EpisodeWatched
	}
	expected := make(map[database.TrackerEpisode]bool, len(savedBefore.Episodes)+len(explicit)+1)
	for _, ep := range savedBefore.Episodes {
		expected[ep] = true
	}
	if explicit != nil {
		for _, ep := range explicit {
			coord := database.TrackerEpisode{Season: ep.Season, Number: ep.Number}
			if strings.EqualFold(item.MediaType, "anime") {
				coord.Season = nativeAnimeSeason(ep.Season)
			}
			expected[coord] = true
		}
	} else {
		first := item.EpisodeNumber
		if backfill && season != 0 {
			first = 1
		}
		for number := first; number <= item.EpisodeNumber; number++ {
			coord := database.TrackerEpisode{Season: season, Number: number}
			if strings.EqualFold(item.MediaType, "anime") {
				coord.Season = nativeAnimeSeason(season)
			}
			expected[coord] = true
		}
	}
	if len(current.Episodes) != len(expected) || len(current.Episodes) == len(savedBefore.Episodes) {
		return false
	}
	for _, ep := range current.Episodes {
		if !expected[ep] {
			return false
		}
	}
	return true
}

func isSimklConflictError(err error) bool {
	var response *gosimkl.ErrorResponse
	if !errors.As(err, &response) {
		return false
	}
	status := response.Code
	if response.Response != nil {
		status = response.Response.StatusCode
	}
	return status == http.StatusConflict
}

func isSimklPremiumError(err error) bool {
	var response *gosimkl.ErrorResponse
	if !errors.As(err, &response) {
		return false
	}
	status := response.Code
	if response.Response != nil {
		status = response.Response.StatusCode
	}
	if status != http.StatusForbidden && status != http.StatusPaymentRequired {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(response.ErrorType+" "+response.Message+" "+response.ErrorDescription), func(r rune) bool { return !unicode.IsLetter(r) })
	for _, word := range words {
		switch word {
		case "vip", "pro", "premium", "rewatch":
			return true
		}
	}
	return false
}
