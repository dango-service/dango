package simkl

import (
	"strings"

	gosimkl "github.com/dango-service/go-simkl"
)

// Anime episodes are sequential within their native entry, but specials are
// a separate coordinate space. A zero season on a flat SDK episode is omitted
// from JSON, so specials must use an explicit nested season 0.
func nativeAnimeSeason(season int) int {
	if season == 0 {
		return 0
	}
	return 1
}

// HistoryPayload preserves native season coordinates for writes and Undo.
// Regular-only anime retain the API's sequential shorthand. TV and any anime
// payload containing specials use nested seasons, including an explicit zero.
func HistoryPayload(kind string, entry *gosimkl.SyncItem) *gosimkl.HistoryInput {
	input := &gosimkl.HistoryInput{}
	copy := *entry
	anime := strings.EqualFold(kind, "anime") || strings.EqualFold(kind, "edit_anime") || strings.EqualFold(kind, "plan_anime")
	if strings.EqualFold(kind, "movie") {
		input.Movies = []*gosimkl.SyncItem{&copy}
		return input
	}
	nested := !anime
	for _, episode := range entry.Episodes {
		nested = nested || episode.Season == 0
	}
	copy.Episodes = nil
	copy.Seasons = nil
	for _, episode := range entry.Episodes {
		season := episode.Season
		episode.Season = 0
		if !nested {
			copy.Episodes = append(copy.Episodes, episode)
			continue
		}
		index := -1
		for i := range copy.Seasons {
			if copy.Seasons[i].Number == season {
				index = i
				break
			}
		}
		if index < 0 {
			index = len(copy.Seasons)
			copy.Seasons = append(copy.Seasons, gosimkl.SyncSeason{Number: season})
		}
		copy.Seasons[index].Episodes = append(copy.Seasons[index].Episodes, episode)
	}
	if anime {
		input.Anime = []*gosimkl.SyncItem{&copy}
	} else {
		input.Shows = []*gosimkl.SyncItem{&copy}
	}
	return input
}
