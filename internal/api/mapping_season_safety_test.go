package api

import (
	"os"
	"path/filepath"
	"testing"

	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/go-plex"
)

func loadTestAnimeMappings(t *testing.T, data string) *mappings.Service {
	t.Helper()
	dataDir := t.TempDir()
	mappingDir := filepath.Join(dataDir, "mappings")
	if err := os.MkdirAll(mappingDir, 0755); err != nil {
		t.Fatalf("create mapping directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappingDir, "mappings_anime.json"), []byte(data), 0600); err != nil {
		t.Fatalf("write mapping fixture: %v", err)
	}
	svc := mappings.NewService(dataDir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected anime mapping fixture to load")
	}
	return svc
}

func TestFindCommunityMappingDoesNotFallBackAcrossSeasonsWhenPlexIDExists(t *testing.T) {
	svc := loadTestAnimeMappings(t, `{
		"tvdb_show:12345:s1": {"mal:100": {"1-12": "1-12"}},
		"Shared Title": {"title": "Shared Title", "type": "anime", "mal_id": 200}
	}`)

	entry, season, source := findCommunityMappingForEpisode(svc, "anime", "12345", "", "", "", "Shared Title", 2, 5)
	if entry != nil {
		t.Fatalf("season 2 incorrectly fell back to another title mapping: %+v (source %q)", entry, source)
	}
	if season != 2 {
		t.Fatalf("unmapped source season changed from 2 to %d", season)
	}
}

func TestFullScanDoesNotUseOriginalTitleAfterProviderIDMiss(t *testing.T) {
	svc := loadTestAnimeMappings(t, `{
		"tvdb_show:12345:s1": {"mal:100": {"1-12": "1-12"}},
		"Shared Title": {"title": "Shared Title", "type": "anime", "mal_id": 200}
	}`)

	entry, season, source := findFullScanCommunityMapping(svc, "anime", "unknown-tvdb", "", "", "", "Localized Title", "Shared Title", 2, 5)
	if entry != nil {
		t.Fatalf("full scan incorrectly used OriginalTitle after a provider-ID miss: %+v (source %q)", entry, source)
	}
	if season != 2 {
		t.Fatalf("unmapped source season changed from 2 to %d", season)
	}
}

func TestFullScanUsesOriginalTitleWhenProviderIDsAreMissing(t *testing.T) {
	svc := loadTestAnimeMappings(t, `{
		"Shared Title": {"title": "Shared Title", "type": "anime", "mal_id": 200}
	}`)

	entry, season, source := findFullScanCommunityMapping(svc, "anime", "", "", "", "", "Localized Title", "Shared Title", 1, 5)
	if entry == nil || entry.MALID != 200 || season != 1 || source != "title" {
		t.Fatalf("expected title fallback with no provider IDs, got entry=%+v season=%d source=%q", entry, season, source)
	}
}

func TestFindCommunityMappingRecognizesPlexEpisode20AsSpecials(t *testing.T) {
	svc := loadTestAnimeMappings(t, `{
		"tvdb_show:295897:s0": {"mal:33712": {"14-18": "1-5", "20": "6"}},
		"tvdb_show:295897:s1": {"mal:30782": {"1-12": "1-12"}}
	}`)

	entry, season, source := findCommunityMappingForEpisode(svc, "anime", "295897", "", "", "", "Bikini Warriors", 1, 20)
	if entry == nil || season != 0 || source != "tvdb" {
		t.Fatalf("expected TVDB S01E20 to resolve to the community Specials row; got entry=%+v season=%d source=%q", entry, season, source)
	}
	targetID, targetEpisode, ok := entry.FindTarget("mal", 20)
	if !ok || targetID != "33712" || targetEpisode != 6 {
		t.Fatalf("expected MAL 33712 episode 6, got id=%q episode=%d ok=%t", targetID, targetEpisode, ok)
	}
}

func TestCommunityMappingKeepsCatalogIDsOutsideEpisodeRange(t *testing.T) {
	svc := loadTestAnimeMappings(t, `{
		"tvdb_show:470347:s1": {
			"anilist:202250": {"1-6": "1-6"},
			"mal:62922": {"1-6": "1-6"}
		}
	}`)
	entry, season, source := findCommunityMappingForEpisode(svc, "anime", "470347", "", "", "", "Kashita Maryoku wa Revo Barai de Kyousei Choushuu", 1, 7)
	if entry == nil || entry.AniListID != 202250 || entry.MALID != 62922 || season != 1 || source != "tvdb" {
		t.Fatalf("expected both catalog IDs for TVDB season 1, got entry=%+v season=%d source=%q", entry, season, source)
	}
	if id, _, ok := entry.FindTarget("mal", 7); ok || id != "" {
		t.Fatalf("episode 7 must remain outside the declared MAL range, got %q", id)
	}
	if id, _, ok := entry.FindTarget("anilist", 7); ok || id != "" {
		t.Fatalf("episode 7 must remain outside the declared AniList range, got %q", id)
	}
}

func TestPreDispatchEpisodeReviewLetsCatalogsResolveIdentity(t *testing.T) {
	for _, tracker := range []string{"simkl", "trakt", "mal", "myanimelist", "anilist"} {
		if needsPreDispatchEpisodeReview(nil, "anime", tracker, 2, 6, false) {
			t.Errorf("%s should resolve its catalog identity before making an episode review", tracker)
		}
	}
	if !needsPreDispatchEpisodeReview(nil, "anime", "kitsu", 2, 6, false) {
		t.Fatal("Kitsu still requires pre-dispatch episode review")
	}
}

func TestMergePlexExternalIDsPrefersFetchedSeriesMetadata(t *testing.T) {
	event := &plexconn.ScrobbleEvent{
		MediaType: "anime",
		TVDB:      "episode-tvdb-id",
		TMDB:      "episode-tmdb-id",
	}
	seriesMetadata := &plex.MetadataItem{Type: "show", Guids: []plex.Guid{
		{ID: "tvdb://series-tvdb-id"},
		{ID: "tmdb://series-tmdb-id"},
	}}

	mergePlexExternalIDs(event, seriesMetadata)
	if event.TVDB != "series-tvdb-id" || event.TMDB != "series-tmdb-id" {
		t.Fatalf("expected fetched show IDs to replace episode GUIDs, got TVDB=%q TMDB=%q", event.TVDB, event.TMDB)
	}
	mergePlexExternalIDs(event, &plex.MetadataItem{Type: "episode", Guids: []plex.Guid{{ID: "tvdb://wrong-episode-id"}}})
	if event.TVDB != "series-tvdb-id" {
		t.Fatalf("episode ID replaced series ID: %q", event.TVDB)
	}
}

func TestSeriesClassificationRequiresScopedAnimeEvidence(t *testing.T) {
	svc := loadTestAnimeMappings(t, `{"tvdb_show:12345:s1":{"mal:100":{"1-12":"1-12"}}, "Shared Title":{"title":"Shared Title","type":"anime","mal_id":200}}`)
	s := &Server{mappingsSvc: svc}
	for _, tc := range []struct {
		typ    string
		ids    map[string]string
		season int
		want   bool
	}{
		{"show", map[string]string{"tvdb": "12345"}, 1, true},
		{"show", map[string]string{"tvdb": "12345"}, 2, false},
		{"show", map[string]string{"mal": "42"}, 2, true},
		{"show", map[string]string{"anilist": "17"}, 1, true},
		{"show", map[string]string{"trakt": "17", "mal": "0"}, 1, false},
		{"novel", map[string]string{"mal": "42"}, 1, false},
		{"movie", map[string]string{"tmdb": "12345"}, 1, false},
	} {
		if got := s.isCatalogAnimeSeries(tc.typ, tc.ids, tc.season, 3); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
	for _, typ := range []string{"show", "anime"} {
		entry, _, src := resolvePlaybackMapping(svc, typ, map[string]string{"mal": "999"}, "Shared Title", "Shared Title", 1, 3)
		if entry != nil {
			t.Fatalf("%s matched unrelated adaptation by %s", typ, src)
		}
	}
}
