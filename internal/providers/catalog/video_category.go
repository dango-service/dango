package catalog

import (
	"strconv"
	"strings"

	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
)

// Only use an exact series lookup as category evidence. In particular, a
// mixed SIMKL result must not classify every TV series sharing a numeric ID.
func SimklSeriesIsAnime(results []*gosimkl.SearchResult) bool {
	found := false
	for _, r := range results {
		if r == nil || r.IDs.PrimaryID() <= 0 {
			continue
		}
		mal, _ := strconv.Atoi(r.IDs.MAL)
		anilist, _ := strconv.Atoi(r.IDs.AniList)
		scopedSeries := strings.EqualFold(r.Type, "show") || strings.EqualFold(r.Type, "tv")
		if !strings.EqualFold(r.Type, "anime") && !(scopedSeries && (mal > 0 || anilist > 0)) {
			return false
		}
		found = true
	}
	return found
}

func TraktSeriesIsAnime(show *gotrakt.Show) bool {
	if show == nil || show.IDs.Trakt <= 0 {
		return false
	}
	for _, genre := range show.Genres {
		if strings.EqualFold(strings.TrimSpace(genre), "anime") {
			return true
		}
	}
	return false
}
