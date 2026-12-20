package mappings

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenSourceDoesNotClampToFiniteTarget(t *testing.T) {
	mapping := TargetMapping{EpRanges: []EpisodeRange{{SourceStart: 1, TargetStart: 1, TargetEnd: 12}}}
	if got, ok := mapping.mapEpisode(12); !ok || got != 12 {
		t.Fatalf("episode 12: %d %v", got, ok)
	}
	if _, ok := mapping.mapEpisode(500); ok {
		t.Fatal("episode 500 was clamped to episode 12")
	}
}

type mockRoundTripper func(r *http.Request) (*http.Response, error)

func (m mockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return m(r)
}

func TestMappingsService_OptionalAndDormant(t *testing.T) {
	tempDir := t.TempDir()
	svc := NewService(tempDir, nil)

	// Initially dormant
	if svc.IsLoaded() {
		t.Error("expected mappings service to be dormant and not loaded")
	}
	if svc.Count() != 0 {
		t.Errorf("expected 0 entries, got %d", svc.Count())
	}

	// Lookups return nil safely without panics or errors
	if entry := svc.FindByTitle("Sousou no Frieren"); entry != nil {
		t.Errorf("expected nil entry when dormant, got %+v", entry)
	}
	if entry := svc.FindByTVDB("12345"); entry != nil {
		t.Errorf("expected nil entry when dormant, got %+v", entry)
	}
	if entry := svc.FindByMAL(52991); entry != nil {
		t.Errorf("expected nil entry when dormant, got %+v", entry)
	}
	if entry := svc.Resolve("Solo Leveling", nil); entry != nil {
		t.Errorf("expected nil resolve when dormant, got %+v", entry)
	}
}

func TestCurrentAnimeDatasetOverridesLegacyEpisodeRanges(t *testing.T) {
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0755); err != nil {
		t.Fatal(err)
	}
	old := `{"tvdb_show:475306:s1":{"mal:63712":{"1-6":"1-6"},"anilist:209219":{"1-7":"1-7"}}}`
	current := `{"tvdb_show:475306:s1":{"anidb:19942:R":{"1-12":"1-12"},"anilist:209219":{"1-12":"1-12"},"mal:63712":{"1-12":"1-12"},"tmdb_show:316694:s1":{"1-12":"1-12"}}}`
	for name, data := range map[string]string{"mappings.min.json": old, "anime_mapping.json": current} {
		if err := os.WriteFile(filepath.Join(mappingsDir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(dir, nil)
	for _, tc := range []struct{ tracker, wantID string }{{"mal", "63712"}, {"anilist", "209219"}, {"simkl", ""}} {
		_, id, season, episode, review := svc.ResolveEpisodeMapping("475306", tc.tracker, 1, 7)
		if review || id != tc.wantID || season != 1 || episode != 7 {
			t.Fatalf("%s S01E07: id=%q season=%d episode=%d review=%t", tc.tracker, id, season, episode, review)
		}
	}
}

func TestMappingsService_RebuildNormalizesLegacyAniBridgeURL(t *testing.T) {
	tempDir := t.TempDir()
	requestedURL := ""
	mockClient := &http.Client{
		Transport: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			requestedURL = r.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(bytes.NewReader([]byte(`{
					"tvdb_show:123:s1": {"mal:456": {"1-12": "1-12"}}
				}`))),
			}, nil
		}),
	}

	svc := NewService(tempDir, mockClient)
	if err := svc.Rebuild(context.Background(), legacyAnimeMappingURL, "anime"); err != nil {
		t.Fatalf("Rebuild returned error: %v", err)
	}
	if requestedURL != DefaultAnimeMappingURL {
		t.Fatalf("expected legacy URL to use %q, got %q", DefaultAnimeMappingURL, requestedURL)
	}
	if svc.Count() != 1 {
		t.Fatalf("expected AniBridge dataset to load one entry, got %d", svc.Count())
	}
}

func TestMappingsService_RebuildAndParseCommunityMapping(t *testing.T) {
	tempDir := t.TempDir()

	communityMappingJSON := `[
		{
			"title": "Sousou no Frieren",
			"type": "anime",
			"anilist_id": 154587,
			"mal_id": 52991,
			"kitsu_id": 46474,
			"tvdb_id": "409899"
		},
		{
			"title": "Solo Leveling",
			"type": "manhwa",
			"anilist_id": 105398,
			"mal_id": 121496,
			"kitsu_id": 38486,
			"volumes": {
				"1": 47,
				"2": 68
			},
			"synonyms": [
				"Na Honjaman Rebeleop",
				"I Alone Level Up"
			]
		}
	]`

	mockClient := &http.Client{
		Transport: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader([]byte(communityMappingJSON))),
			}, nil
		}),
	}

	svc := NewService(tempDir, mockClient)
	ctx := context.Background()

	// Rebuild from upstream
	if err := svc.Rebuild(ctx, DefaultCommunityMappingURL); err != nil {
		t.Fatalf("unexpected rebuild error: %v", err)
	}

	if !svc.IsLoaded() {
		t.Fatal("expected service to be loaded after rebuild")
	}
	if svc.Count() != 2 {
		t.Fatalf("expected 2 entries, got %d", svc.Count())
	}

	// Verify lookups
	frieren := svc.FindByTitle("Sousou no Frieren")
	if frieren == nil {
		t.Fatal("expected to find Sousou no Frieren by title")
	}
	if frieren.AniListID != 154587 || frieren.MALID != 52991 || frieren.TVDBID != "409899" {
		t.Fatalf("unexpected frieren IDs: %+v", frieren)
	}

	// Look up by Synonym
	slBySyn := svc.FindByTitle("I Alone Level Up")
	if slBySyn == nil || slBySyn.MALID != 121496 {
		t.Fatalf("expected to find Solo Leveling by synonym: %+v", slBySyn)
	}

	// Test Resolve helper
	resAL := svc.Resolve("", map[string]any{"anilist_id": 105398})
	if resAL == nil || resAL.MALID != 121496 {
		t.Fatalf("expected Resolve by AniList ID, got %+v", resAL)
	}

	// Test CalculateVolume
	if vol := CalculateVolume(slBySyn, 10); vol != 1 {
		t.Errorf("expected Chapter 10 to be Volume 1, got %d", vol)
	}
	if vol := CalculateVolume(slBySyn, 47); vol != 1 {
		t.Errorf("expected Chapter 47 to be Volume 1, got %d", vol)
	}
	if vol := CalculateVolume(slBySyn, 48); vol != 2 {
		t.Errorf("expected Chapter 48 to be Volume 2, got %d", vol)
	}
	if vol := CalculateVolume(slBySyn, 68); vol != 2 {
		t.Errorf("expected Chapter 68 to be Volume 2, got %d", vol)
	}
	if vol := CalculateVolume(slBySyn, 80); vol != 0 {
		t.Errorf("expected Chapter 80 to cap at Volume 2, got %d", vol)
	}

	// Persistence: New service instance in same tempDir should auto-load from disk
	svc2 := NewService(tempDir, nil)
	if !svc2.IsLoaded() || svc2.Count() != 2 {
		t.Fatalf("expected persistent load from disk, loaded=%t, count=%d", svc2.IsLoaded(), svc2.Count())
	}
}

func TestMappingsService_LegacyAniBridgeFormat(t *testing.T) {
	tempDir := t.TempDir()

	anibridgeJSON := `[
		{
			"title": "Clannad",
			"thetvdb": "80646",
			"mal": "2167",
			"anilist": "2167"
		}
	]`

	mappingsPath := filepath.Join(tempDir, "mappings")
	_ = os.MkdirAll(mappingsPath, 0755)
	_ = os.WriteFile(filepath.Join(mappingsPath, "community_mapping.json"), []byte(anibridgeJSON), 0644)

	svc := NewService(tempDir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected service to load anibridge format from disk")
	}

	clannad := svc.FindByTVDB("80646")
	if clannad == nil {
		t.Fatal("expected lookup by TVDB 80646 in anibridge dataset")
	}
	if clannad.AniListID != 2167 || clannad.MALID != 2167 {
		t.Fatalf("unexpected clannad IDs: %+v", clannad)
	}
}

func TestMappingsService_AniBridgeV3HubFormat(t *testing.T) {
	tempDir := t.TempDir()

	anibridgeV3JSON := `{
		"$meta": { "schema_version": "3.0.3" },
		"anidb:18831:R": {
			"anilist:180523": { "1-12": "1-12" },
			"mal:59644": { "1-12": "1-12" },
			"tmdb_show:280042:s1": { "1-12": "1-12" },
			"tvdb_show:453694:s1": { "1-12": "1-12" }
		},
		"anilist:21192": {
			"anidb:11251:R": { "1-12": "1-12" },
			"mal:30782": { "1-12": "1-12" },
			"tvdb_show:295897:s1": { "1-12": "1-12" }
		}
	}`

	mappingsPath := filepath.Join(tempDir, "mappings")
	_ = os.MkdirAll(mappingsPath, 0755)
	_ = os.WriteFile(filepath.Join(mappingsPath, "mappings_anime.json"), []byte(anibridgeV3JSON), 0644)

	svc := NewService(tempDir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected service to load anibridge v3 format from disk")
	}

	// 1. A Wild Last Boss Appeared (TVDB 453694 -> AniList 180523, MAL 59644)
	boss := svc.FindByTVDB("453694")
	if boss == nil {
		t.Fatal("expected to find TVDB 453694 in anibridge v3 dataset")
	}
	if boss.AniListID != 180523 || boss.MALID != 59644 {
		t.Fatalf("unexpected boss IDs: %+v", boss)
	}

	// 2. Bikini Warriors (TVDB 295897 -> AniList 21192, MAL 30782)
	bikini := svc.FindByTVDB("295897")
	if bikini == nil {
		t.Fatal("expected to find TVDB 295897 in anibridge v3 dataset")
	}
	if bikini.AniListID != 21192 || bikini.MALID != 30782 {
		t.Fatalf("unexpected bikini IDs: %+v", bikini)
	}

	// Cross-lookup by MAL
	bikiniMAL := svc.FindByMAL(30782)
	if bikiniMAL == nil || bikiniMAL.AniListID != 21192 {
		t.Fatalf("expected lookup by MAL 30782, got: %+v", bikiniMAL)
	}
}

func TestMappingsService_AniBridgeSeasonAndEpisodeRemapping(t *testing.T) {
	tempDir := t.TempDir()

	anibridgeV3JSON := `{
		"$meta": { "schema_version": "3.0.3" },
		"tvdb_show:295897:s0": {
			"anilist:21387": { "13": "1" },
			"anilist:87480": { "14-18": "1-5", "20": "6" },
			"mal:31283": { "13": "1" },
			"mal:33712": { "14-18": "1-5", "20": "6" }
		},
		"tvdb_show:295897:s1": {
			"anilist:21192": { "1-12": "1-12" },
			"mal:30782": { "1-12": "1-12" }
		}
	}`

	mappingsPath := filepath.Join(tempDir, "mappings")
	_ = os.MkdirAll(mappingsPath, 0755)
	_ = os.WriteFile(filepath.Join(mappingsPath, "mappings_anime.json"), []byte(anibridgeV3JSON), 0644)

	svc := NewService(tempDir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected service to load anibridge v3 format from disk")
	}

	// 1. Query TVDB Season 0 (OVAs)
	s0 := svc.FindByTVDB("295897", 0)
	if s0 == nil {
		t.Fatal("expected to find TVDB 295897 Season 0")
	}

	// Test TVDB Episode 20 -> should remap to AniList 87480 ep 6 and MAL 33712 ep 6
	alID, alEp, ok := s0.FindTarget("anilist", 20)
	if !ok || alID != "87480" || alEp != 6 {
		t.Fatalf("expected AniList target 87480 ep 6 for TVDB s0e20, got id=%s ep=%d ok=%t", alID, alEp, ok)
	}
	malID, malEp, ok := s0.FindTarget("mal", 20)
	if !ok || malID != "33712" || malEp != 6 {
		t.Fatalf("expected MAL target 33712 ep 6 for TVDB s0e20, got id=%s ep=%d ok=%t", malID, malEp, ok)
	}

	// Test TVDB Episode 13 -> should remap to AniList 21387 ep 1 and MAL 31283 ep 1
	alID13, alEp13, ok := s0.FindTarget("anilist", 13)
	if !ok || alID13 != "21387" || alEp13 != 1 {
		t.Fatalf("expected AniList target 21387 ep 1 for TVDB s0e13, got id=%s ep=%d ok=%t", alID13, alEp13, ok)
	}

	// 2. Query TVDB Season 1 (Main TV series)
	s1 := svc.FindByTVDB("295897", 1)
	if s1 == nil {
		t.Fatal("expected to find TVDB 295897 Season 1")
	}
	alIDMain, alEpMain, ok := s1.FindTarget("anilist", 5)
	if !ok || alIDMain != "21192" || alEpMain != 5 {
		t.Fatalf("expected AniList target 21192 ep 5 for TVDB s1e5, got id=%s ep=%d ok=%t", alIDMain, alEpMain, ok)
	}
}
