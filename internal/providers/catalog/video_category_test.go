package catalog

import (
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
	"testing"
)

func TestTraktAnimeGenre(t *testing.T) {
	for _, tc := range []struct {
		genres []string
		want   bool
	}{{[]string{"animation", "fantasy"}, false}, {nil, false}, {[]string{"animation", "Anime"}, true}} {
		show := &gotrakt.Show{Genres: tc.genres, IDs: gotrakt.IDs{Trakt: 10}}
		if got := TraktSeriesIsAnime(show); got != tc.want {
			t.Errorf("%v: %v", tc.genres, got)
		}
	}
}
func TestSIMKLSeriesEvidence(t *testing.T) {
	anime := &gosimkl.SearchResult{Type: "anime", IDs: gosimkl.IDs{Simkl: 3}}
	tv := &gosimkl.SearchResult{Type: "tv", IDs: gosimkl.IDs{Simkl: 7}}
	linked := &gosimkl.SearchResult{Type: "show", IDs: gosimkl.IDs{Simkl: 7, MAL: "135"}}
	movie := &gosimkl.SearchResult{Type: "movie", IDs: gosimkl.IDs{Simkl: 7, MAL: "135"}}
	for _, tc := range []struct {
		rows []*gosimkl.SearchResult
		want bool
	}{{nil, false}, {[]*gosimkl.SearchResult{anime}, true}, {[]*gosimkl.SearchResult{linked}, true}, {[]*gosimkl.SearchResult{tv}, false}, {[]*gosimkl.SearchResult{movie}, false}, {[]*gosimkl.SearchResult{anime, tv}, false}} {
		if got := SimklSeriesIsAnime(tc.rows); got != tc.want {
			t.Errorf("results %+v: %v", tc.rows, got)
		}
	}
}
