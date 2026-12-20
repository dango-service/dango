package trakt

import (
	"fmt"
	"testing"
)

func suggestionCatalog(season, start int, ids bool) []catalogEpisode {
	titles := []string{"The Beginning", "A New Discovery", "The Long Journey"}
	var episodes []catalogEpisode
	for i, title := range titles {
		ep := catalogEpisode{Season: season, Number: start + i, Title: title}
		if ids {
			ep.IDs = map[string]string{"tvdb": fmt.Sprint(1001 + i)}
		}
		episodes = append(episodes, ep)
	}
	return episodes
}

func TestTraktEpisodeSuggestionRequiresCatalogEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source []catalogEpisode
		target []catalogEpisode
		want   bool
		by     string
	}{
		{name: "exact episode identities", source: suggestionCatalog(2, 1, true), target: suggestionCatalog(1, 13, true), want: true, by: "id"},
		{name: "unique consistent titles", source: suggestionCatalog(2, 1, false), target: suggestionCatalog(1, 13, false), want: true, by: "title"},
		{name: "same total is insufficient", source: []catalogEpisode{{Season: 2, Number: 1, Title: "Episode 1"}, {Season: 2, Number: 2, Title: "Episode 2"}, {Season: 2, Number: 3, Title: "Episode 3"}}, target: []catalogEpisode{{Season: 1, Number: 13, Title: "Episode 1"}, {Season: 1, Number: 14, Title: "Episode 2"}, {Season: 1, Number: 15, Title: "Episode 3"}}},
		{name: "unrelated names", source: suggestionCatalog(2, 1, false), target: []catalogEpisode{{Season: 1, Number: 13, Title: "Unknown One"}, {Season: 1, Number: 14, Title: "Unknown Two"}, {Season: 1, Number: 15, Title: "Unknown Three"}}},
		{name: "duplicated destination title", source: suggestionCatalog(2, 1, false), target: append(suggestionCatalog(1, 13, false), catalogEpisode{Season: 3, Number: 1, Title: "The Long Journey"})},
		{name: "duplicated source coordinate", source: append(suggestionCatalog(2, 1, true), catalogEpisode{Season: 2, Number: 3, Title: "Duplicate"}), target: suggestionCatalog(1, 13, true)},
		{name: "duplicated target coordinate", source: suggestionCatalog(2, 1, true), target: append(suggestionCatalog(1, 13, true), catalogEpisode{Season: 1, Number: 15, Title: "Duplicate"})},
		{name: "single title is insufficient", source: suggestionCatalog(2, 1, false)[2:], target: suggestionCatalog(1, 13, false)[2:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := suggestEpisodeBlock(tc.source, tc.target, 2, 3)
			if (got != nil) != tc.want {
				t.Fatalf("suggestion=%+v, want=%t", got, tc.want)
			}
			if got == nil {
				return
			}
			if got.SourceSeason != 2 || got.SourceStart != 1 || got.SourceEnd != 3 || got.TargetSeason != 1 || got.TargetStart != 13 || got.TargetEnd != 15 || got.MatchedEpisodes != 3 || len(got.Evidence) != 3 {
				t.Fatalf("wrong observed episode block: %+v", got)
			}
			for _, evidence := range got.Evidence {
				if evidence.MatchedBy != tc.by || evidence.TargetEpisode != evidence.SourceEpisode+12 {
					t.Fatalf("wrong evidence: %+v", evidence)
				}
			}
		})
	}
}

func TestTraktEpisodeSuggestionDoesNotInferAcrossGapsOrConflictingIDs(t *testing.T) {
	source, target := suggestionCatalog(2, 1, true), suggestionCatalog(1, 13, true)
	// Conflicting providers must not be resolved by falling back to the title.
	source[2].IDs["tmdb"] = "9999"
	target[0].IDs["tmdb"] = "9999"
	if got := suggestEpisodeBlock(source, target, 2, 3); got != nil {
		t.Fatalf("conflicting exact episode identities must require manual review: %+v", got)
	}
	source, target = suggestionCatalog(2, 1, true), suggestionCatalog(1, 13, true)
	target[2].IDs["tvdb"] = "9998"
	if got := suggestEpisodeBlock(source, target, 2, 3); got != nil {
		t.Fatalf("a shared title cannot override different episode IDs: %+v", got)
	}
	source, target = suggestionCatalog(2, 1, true), suggestionCatalog(1, 13, true)
	source[2].IDs["tmdb"], target[2].IDs["tmdb"] = "123", "456"
	if got := suggestEpisodeBlock(source, target, 2, 3); got != nil {
		t.Fatalf("matching one ID cannot override another conflicting provider ID: %+v", got)
	}
	source, target = suggestionCatalog(2, 1, false), suggestionCatalog(1, 13, false)
	target[1].Season = 2
	if got := suggestEpisodeBlock(source, target, 2, 3); got != nil {
		t.Fatalf("a single title after a destination-season gap cannot establish an offset: %+v", got)
	}
	if got := suggestEpisodeBlock(suggestionCatalog(2, 1, true), suggestionCatalog(1, 13, true), 1, 3); got != nil {
		t.Fatalf("the source season must be exact: %+v", got)
	}
}

func TestTraktEpisodeSuggestionOrderIncompatibility(t *testing.T) {
	source, target := suggestionCatalog(2, 1, true), suggestionCatalog(1, 13, true)
	sourceCat := &EpisodeCatalog{Order: OrderDVD}
	targetCat := &EpisodeCatalog{Order: OrderAired}

	got := suggestEpisodeBlock(source, target, 2, 3, sourceCat, targetCat)
	if got == nil {
		t.Fatalf("expected non-nil suggestion with unavailable verification")
	}
	if got.Verification != "unavailable" {
		t.Fatalf("expected verification=unavailable for mixed orders, got %s", got.Verification)
	}
	hasOrderCheck := false
	for _, chk := range got.Checks {
		if chk.Code == "order_compatibility" {
			hasOrderCheck = true
			if chk.Passed {
				t.Fatalf("order_compatibility check must fail for DVD vs Aired")
			}
		}
	}
	if !hasOrderCheck {
		t.Fatalf("expected order_compatibility check in suggestion checks")
	}
}

func TestTraktEpisodeSuggestionCrossLanguageTitle(t *testing.T) {
	// Source with 12 episodes in Season 1, and Season 2 with Spanish primary title and English comparison title
	var source []catalogEpisode
	for i := 1; i <= 12; i++ {
		source = append(source, catalogEpisode{Season: 1, Number: i, Title: fmt.Sprintf("Previous Episode %d", i)})
	}
	source = append(source,
		catalogEpisode{Season: 2, Number: 1, Title: "El Regreso", ComparisonTitles: map[string]string{"en": "The Return"}},
		catalogEpisode{Season: 2, Number: 2, Title: "La Visita", ComparisonTitles: map[string]string{"en": "The Visit"}},
		catalogEpisode{Season: 2, Number: 3, Title: "El Viaje", ComparisonTitles: map[string]string{"en": "The Journey"}},
	)

	var target []catalogEpisode
	for i := 1; i <= 12; i++ {
		target = append(target, catalogEpisode{Season: 1, Number: i, Title: fmt.Sprintf("Previous Episode %d", i)})
	}
	target = append(target,
		catalogEpisode{Season: 1, Number: 13, Title: "The Return"},
		catalogEpisode{Season: 1, Number: 14, Title: "The Visit"},
		catalogEpisode{Season: 1, Number: 15, Title: "The Journey"},
	)

	got := suggestEpisodeBlock(source, target, 2, 3)
	if got == nil {
		t.Fatalf("expected valid suggestion via cross-language title match")
	}
	if got.MatchedByTitleCount != 3 || got.MatchedEpisodes != 3 {
		t.Fatalf("expected 3 title matches, got %d", got.MatchedByTitleCount)
	}
	if got.Verification != "partial" {
		for _, chk := range got.Checks {
			t.Logf("check: %+v", chk)
		}
		t.Fatalf("expected partial verification for title match, got %s", got.Verification)
	}
	for _, ev := range got.Evidence {
		if ev.MatchedBy != "title" {
			t.Fatalf("expected matchedBy=title, got %s", ev.MatchedBy)
		}
		if ev.Language != "en" {
			t.Fatalf("expected language=en for translated title match, got %s", ev.Language)
		}
	}
}

func TestTraktEpisodeSuggestionCanonicalVsObservedIncomplete(t *testing.T) {
	// Season 1 has 3 observed episodes, but canonical catalog specifies 12 episodes for season 1
	source := []catalogEpisode{
		{Season: 1, Number: 1, Title: "S1E1"},
		{Season: 1, Number: 2, Title: "S1E2"},
		{Season: 1, Number: 3, Title: "S1E3"},
		{Season: 2, Number: 1, Title: "S2E1", IDs: map[string]string{"tvdb": "201"}},
		{Season: 2, Number: 2, Title: "S2E2", IDs: map[string]string{"tvdb": "202"}},
		{Season: 2, Number: 3, Title: "S2E3", IDs: map[string]string{"tvdb": "203"}},
	}
	target := []catalogEpisode{
		{Season: 1, Number: 13, Title: "S1E13", IDs: map[string]string{"tvdb": "201"}},
		{Season: 1, Number: 14, Title: "S1E14", IDs: map[string]string{"tvdb": "202"}},
		{Season: 1, Number: 15, Title: "S1E15", IDs: map[string]string{"tvdb": "203"}},
	}
	sourceCat := &EpisodeCatalog{
		Seasons: map[int]SeasonCoverage{
			1: {SeasonNumber: 1, AiredEpisodes: 12, IsDefinitive: true},
		},
	}

	got := suggestEpisodeBlock(source, target, 2, 3, sourceCat)
	if got == nil {
		t.Fatalf("expected suggestion returned")
	}
	// previousBlockCount is 3, offset is 12 -> previous_block check must fail
	for _, chk := range got.Checks {
		if chk.Code == "previous_block" {
			if chk.Passed {
				t.Fatalf("previous_block must fail when observed episodes (3) != offset (12)")
			}
		}
	}
	if got.Verification == "verified" {
		t.Fatalf("verification must not be 'verified' when previous block count does not match offset")
	}
}

func TestTraktEpisodeSuggestionTargetSeasonExistsWithoutIDProof(t *testing.T) {
	source := []catalogEpisode{
		{Season: 2, Number: 1, Title: "The Return"},
		{Season: 2, Number: 2, Title: "The Visit"},
		{Season: 2, Number: 3, Title: "The Journey"},
	}
	// Target has Season 1 AND Season 2
	target := []catalogEpisode{
		{Season: 1, Number: 13, Title: "The Return"},
		{Season: 1, Number: 14, Title: "The Visit"},
		{Season: 1, Number: 15, Title: "The Journey"},
		{Season: 2, Number: 1, Title: "Other Season 2 Ep 1"},
	}

	got := suggestEpisodeBlock(source, target, 2, 3)
	if got == nil {
		t.Fatalf("expected suggestion to be generated")
	}
	hasSeasonCheck := false
	for _, chk := range got.Checks {
		if chk.Code == "target_season_exists" {
			hasSeasonCheck = true
			if chk.Passed {
				t.Fatalf("target_season_exists check must fail when target has S2 and matches are only by title")
			}
		}
	}
	if !hasSeasonCheck {
		t.Fatalf("expected target_season_exists check")
	}
	if got.Verification == "verified" {
		t.Fatalf("must not be verified without ID proof when Trakt already has season 2")
	}
}

func TestTraktEpisodeSuggestionOngoingSeries(t *testing.T) {
	source := []catalogEpisode{
		{Season: 1, Number: 1, Title: "S1E1"},
		{Season: 1, Number: 2, Title: "S1E2"},
		{Season: 2, Number: 1, Title: "S2E1", IDs: map[string]string{"tvdb": "301"}},
	}
	target := []catalogEpisode{
		{Season: 1, Number: 3, Title: "S1E3", IDs: map[string]string{"tvdb": "301"}},
	}
	sourceCat := &EpisodeCatalog{
		Seasons: map[int]SeasonCoverage{
			1: {SeasonNumber: 1, AiredEpisodes: 2, IsDefinitive: false, TotalSource: "ongoing_series"},
		},
	}

	got := suggestEpisodeBlock(source, target, 2, 1, sourceCat)
	if got == nil {
		t.Fatalf("expected suggestion to be generated")
	}
	for _, chk := range got.Checks {
		if chk.Code == "previous_block" {
			if chk.Passed {
				t.Fatalf("previous_block must fail for ongoing series")
			}
		}
	}
}

func TestTraktEpisodeSuggestionTargetCatalogUnavailable(t *testing.T) {
	source := suggestionCatalog(2, 1, true)
	target := suggestionCatalog(1, 13, true)
	targetCat := &EpisodeCatalog{Coverage: CoverageUnavailable}

	got := suggestEpisodeBlock(source, target, 2, 3, nil, targetCat)
	if got == nil {
		t.Fatalf("expected suggestion with unavailable status")
	}
	if got.Verification != "unavailable" {
		t.Fatalf("expected verification=unavailable, got %s", got.Verification)
	}
	hasCatCheck := false
	for _, chk := range got.Checks {
		if chk.Code == "target_catalog_available" {
			hasCatCheck = true
			if chk.Passed {
				t.Fatalf("target_catalog_available must fail when catalog is unavailable")
			}
		}
	}
	if !hasCatCheck {
		t.Fatalf("expected target_catalog_available check")
	}
}
