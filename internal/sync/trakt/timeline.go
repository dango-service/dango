package trakt

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gotrakt "github.com/dango-service/go-trakt"
)

func withoutHistoryPlays(plays []*gotrakt.HistoryItem, excluded []int64) []*gotrakt.HistoryItem {
	owned := make(map[int64]bool, len(excluded))
	for _, id := range excluded {
		owned[id] = true
	}
	var result []*gotrakt.HistoryItem
	for _, play := range plays {
		if play != nil && !owned[play.ID] {
			result = append(result, play)
		}
	}
	return result
}

func (d *Dispatcher) saveHistoryEventStates(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, before, after []*gotrakt.HistoryItem) error {
	wanted := make(map[database.TrackerEpisode]bool)
	catalogIncomplete := false
	if item.MediaType != "movie" {
		id := strings.TrimPrefix(item.TargetMediaID, "trakt:")
		// The native catalog determines completion, not the requested episode.
		// A metadata outage must not consume the confirmed write's deadline.
		catalogCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		seasons, _, catalogErr := client.Shows.GetSeasons(catalogCtx, id)
		cancel()
		if catalogErr == nil {
			for _, season := range seasons {
				if season == nil || season.Number <= 0 {
					continue
				}
				airedInSeason := 0
				for _, ep := range season.Episodes {
					if ep == nil || ep.Number <= 0 {
						continue
					}
					if date, err := time.Parse(time.RFC3339, ep.FirstAired); err == nil && date.After(time.Now()) {
						catalogIncomplete = true
						continue
					}
					wanted[database.TrackerEpisode{Season: season.Number, Number: ep.Number}] = true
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
		}
	}
	return d.db.SaveEventStates(ctx, item.ID, historyEventStateWithCatalog(item, before, wanted, catalogIncomplete), historyEventStateWithCatalog(item, after, wanted, catalogIncomplete))
}

// This is display state derived from individual plays. The exact set of owned
// history IDs used by Undo remains separate in sync_undo_snapshots.
func historyEventState(item *model.OutboxItem, plays []*gotrakt.HistoryItem, wanted map[database.TrackerEpisode]bool) database.TrackerState {
	return historyEventStateWithCatalog(item, plays, wanted, false)
}

func historyEventStateWithCatalog(item *model.OutboxItem, plays []*gotrakt.HistoryItem, wanted map[database.TrackerEpisode]bool, catalogIncomplete bool) database.TrackerState {
	state := database.TrackerState{}
	if item.MediaType != "movie" {
		season := item.SeasonNumber
		if season < 0 {
			season = 1
		}
		state.ProgressSeason = &season
	}
	if len(plays) == 0 {
		return state
	}
	state.Exists = true
	state.Status = "CURRENT"
	counts := make(map[database.TrackerEpisode]int)
	season := item.SeasonNumber
	if season < 0 {
		season = 1
	}
	startSeason := season
	if startSeason <= 0 {
		startSeason = 0
	}
	for coordinate := range wanted {
		if startSeason == 0 || coordinate.Season < startSeason {
			startSeason = coordinate.Season
		}
	}
	if startSeason <= 0 {
		startSeason = 1
	}
	firstEpisode := database.TrackerEpisode{Season: startSeason, Number: 1}
	lastEpisode := database.TrackerEpisode{Season: startSeason, Number: 1}
	for coordinate := range wanted {
		if coordinate.Season > lastEpisode.Season || coordinate.Season == lastEpisode.Season && coordinate.Number > lastEpisode.Number {
			lastEpisode = coordinate
		}
	}
	type viewed struct {
		coordinate database.TrackerEpisode
		at         time.Time
	}
	var records []viewed
	var start, finish time.Time
	for _, play := range plays {
		if play == nil {
			continue
		}
		coordinate := database.TrackerEpisode{Season: season, Number: 1}
		if item.MediaType != "movie" {
			if play.Episode == nil {
				continue
			}
			coordinate = database.TrackerEpisode{Season: play.Episode.Season, Number: play.Episode.Number}
		}
		counts[coordinate]++
		at, _ := time.Parse(time.RFC3339Nano, play.WatchedAt)
		records = append(records, viewed{coordinate, at})
		if coordinate == firstEpisode && at.After(start) {
			start = at
		}
	}
	if !start.IsZero() {
		value := start.UTC().Format(time.DateOnly)
		state.StartedAt = &value
	}
	cycle := make(map[database.TrackerEpisode]bool)
	for _, record := range records {
		if !start.IsZero() && ((!record.at.IsZero() && record.at.Before(start)) || record.at.IsZero() && counts[firstEpisode] > 1) {
			continue
		}
		cycle[record.coordinate] = true
		if record.coordinate.Season == season && record.coordinate.Number > state.Progress {
			state.Progress = record.coordinate.Number
		}
		if (item.MediaType == "movie" || record.coordinate == lastEpisode) && record.at.After(finish) {
			finish = record.at
		}
	}
	complete := item.MediaType == "movie" || (!catalogIncomplete && len(wanted) > 0)
	minimum := len(plays)
	for coordinate := range wanted {
		if !cycle[coordinate] {
			complete = false
		}
		if counts[coordinate] < minimum {
			minimum = counts[coordinate]
		}
	}
	if item.MediaType == "movie" {
		state.Progress = 1
		minimum = len(plays)
	}
	if minimum > 1 && (len(wanted) > 0 || item.MediaType == "movie") {
		state.Repeats = minimum - 1
	}
	if complete {
		state.Status = "COMPLETED"
		if !finish.IsZero() {
			value := finish.UTC().Format(time.DateOnly)
			state.FinishedAt = &value
		}
	} else if len(wanted) > 0 && counts[firstEpisode] > 1 {
		state.Status, state.Rewatching = "REPEATING", true
	}
	for coordinate := range cycle {
		state.Episodes = append(state.Episodes, coordinate)
	}
	sort.Slice(state.Episodes, func(i, j int) bool {
		left, right := state.Episodes[i], state.Episodes[j]
		if left.Season != right.Season {
			return left.Season < right.Season
		}
		return left.Number < right.Number
	})
	return state
}
