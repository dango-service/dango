package trakt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

func permanentCanonicalAuditRemote(t *testing.T, unavailable, multilingual bool) *httptest.Server {
	t.Helper()
	spanish := []string{"El regreso", "La visita", "El viaje"}
	english := []string{"The Return", "The Visit", "The Journey"}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/203":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
		case "/library/metadata/series/allLeaves":
			var episodes []any
			for i := 0; i < 3; i++ {
				ep := map[string]any{"type": "episode", "parentIndex": 2, "index": i + 1, "title": english[i]}
				if multilingual {
					ep["title"] = spanish[i]
				} else {
					ep["Guid"] = []any{map[string]any{"id": fmt.Sprintf("tvdb://%d", 2001+i)}}
				}
				episodes = append(episodes, ep)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
		case "/Users/viewer/Items/203":
			_, _ = w.Write([]byte(`{"Id":"203","Type":"Episode","ParentIndexNumber":2,"IndexNumber":3,"SeriesId":"series"}`))
		case "/Shows/series/Episodes":
			var episodes []any
			for i := 0; i < 3; i++ {
				episodes = append(episodes, map[string]any{"Type": "Episode", "ParentIndexNumber": 2, "IndexNumber": i + 1, "Name": english[i], "ProviderIds": map[string]string{"Tvdb": fmt.Sprint(2001 + i)}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": episodes, "TotalRecordCount": 3})
		case "/shows/40/seasons":
			if unavailable {
				http.Error(w, "catalog unavailable", http.StatusServiceUnavailable)
				return
			}
			var episodes []any
			for i := 0; i < 3; i++ {
				ep := map[string]any{"season": 1, "number": 13 + i, "title": english[i]}
				if !multilingual {
					ep["ids"] = map[string]int{"tvdb": 2001 + i}
				}
				episodes = append(episodes, ep)
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"number": 1, "episodes": episodes}})
		default:
			// Canonical translations are available via the SDK's own route.
			if strings.Contains(r.URL.Path, "/episodes/") && strings.Contains(r.URL.Path, "/translations") {
				parts := strings.Split(r.URL.Path, "/")
				for i, p := range parts {
					if p == "episodes" && i+1 < len(parts) {
						number, _ := strconv.Atoi(parts[i+1])
						if number >= 13 && number <= 15 {
							_ = json.NewEncoder(w).Encode([]any{map[string]any{"language": "es", "title": spanish[number-13]}})
							return
						}
					}
				}
			}
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remote.Close)
	return remote
}

func TestPermanentCanonicalSourceMustNotInventAiredOrder(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			remote := permanentCanonicalAuditRemote(t, false, false)
			_, d, item := setupTraktEpisodeSuggestion(t, provider, true, remote)
			catalog, _, err := d.sourceEpisodeCatalogWithMetadata(context.Background(), item)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("provider=%s order=%s coverage=%s seasons=%+v", provider, catalog.Order, catalog.Coverage, catalog.Seasons)
			if catalog.Order != OrderUnknown {
				t.Fatal("no source order was supplied or independently verified; adapter must not certify aired order")
			}
		})
	}
}

func TestPermanentCanonicalTraktPartialRosterMustNotBeCompleteOrEnded(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"number":1,"episode_count":12,"aired_episodes":2,"episodes":[{"season":1,"number":1},{"season":1,"number":2}]}]`))
	}))
	defer remote.Close()
	client := gotrakt.NewClient("client", gotrakt.WithBaseURL(remote.URL), gotrakt.WithHTTPClient(remote.Client()))
	catalog, err := traktEpisodeCatalogWithMetadata(context.Background(), client, gotrakt.IDs{Trakt: 40})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("coverage=%s reason=%s season=%+v episodes=%+v", catalog.Coverage, catalog.CoverageReason, catalog.Seasons[1], catalog.Episodes)
	if catalog.Coverage == CoverageComplete || catalog.CoverageReason == "canonical_ended" || catalog.Seasons[1].IsDefinitive {
		t.Fatal("two returned episodes out of twelve declared do not prove a full or definitively ended season")
	}
}

func TestPermanentCanonicalPreviousCountMustNotDependOnTwelveEpisodeThreshold(t *testing.T) {
	for _, observed := range []int{8, 14} {
		t.Run(fmt.Sprint(observed), func(t *testing.T) {
			source := append(generateSeasonCatalog(1, observed, 1, 1001), generateSeasonCatalog(2, 3, 1, 2001)...)
			target := append(generateSeasonCatalog(1, observed, 1, 1001), generateSeasonCatalog(1, 3, observed+1, 2001)...)
			sourceCat := &EpisodeCatalog{Seasons: map[int]SeasonCoverage{1: {SeasonNumber: 1, AiredEpisodes: 20, IsDefinitive: true, TotalSource: "canonical_catalog"}}}
			s := suggestEpisodeBlock(source, target, 2, 3, sourceCat)
			if s == nil {
				t.Fatal("IDs support an observed block, with an explicitly failed previous-count check")
			}
			for _, check := range s.Checks {
				if check.Code == "previous_block" {
					t.Logf("observed=%d canonical=20 offset=%d previous_check=%+v", observed, s.Offset, check)
					if check.Passed {
						t.Fatal("known canonical total contradicts the observed prefix regardless of whether it is below twelve")
					}
					return
				}
			}
			t.Fatal("previous_block check missing")
		})
	}
}

func TestPermanentCanonicalHistoricalMustPreserveMetadataParity(t *testing.T) {
	remote := permanentCanonicalAuditRemote(t, false, false)
	_, live, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	ctx := context.Background()
	want, _, err := live.readEpisodeSuggestion(ctx, gotrakt.NewClient("client", gotrakt.WithBaseURL(remote.URL), gotrakt.WithHTTPClient(remote.Client())), item, gotrakt.IDs{Trakt: 40})
	if err != nil || want == nil {
		t.Fatalf("live analysis: %v %+v", err, want)
	}
	db, d, batchItem := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	batchItem.ID = "canonical-parity-history"
	if err := db.SavePlaybackObservation(ctx, batchItem.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:parity", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(ctx, batchItem.ID, []model.HistoryEpisode{{Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}
	_ = d.Dispatch(ctx, batchItem)
	reviews, err := db.GetReviews(ctx, batchItem.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("expected review: err=%v reviews=%d", err, len(reviews))
	}
	got := database.ReviewEpisodeSuggestion(&reviews[0])
	if got == nil {
		t.Fatal("historical review has no suggestion")
	}
	t.Logf("live order=%s coverage_reason=%s; historical order=%s coverage_reason=%s", want.SourceOrder, want.TargetCoverageReason, got.SourceOrder, got.TargetCoverageReason)
	if got.SourceOrder != want.SourceOrder || got.TargetCoverageReason != want.TargetCoverageReason || got.TargetCatalogComplete != want.TargetCatalogComplete {
		t.Fatal("historical dispatcher dropped metadata used by live analysis")
	}
}

func TestPermanentCanonicalRefreshMustPersistUnavailableState(t *testing.T) {
	remote := permanentCanonicalAuditRemote(t, true, false)
	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	ctx := context.Background()
	if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, db, item, "trakt", "40", item.SeriesTitle, 0, 1); err != nil {
		t.Fatal(err)
	}
	reviews, err := db.GetReviews(ctx, item.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("create review: %v count=%d", err, len(reviews))
	}
	changed, analysisErr := d.SuggestReviewEpisodes(ctx, item, &reviews[0])
	reviews, err = db.GetReviews(ctx, item.UserID)
	if err != nil {
		t.Fatal(err)
	}
	var scope struct {
		Suggestion *model.EpisodeSuggestion `json:"episode_suggestion"`
	}
	if err := json.Unmarshal([]byte(reviews[0].SourceScope), &scope); err != nil {
		t.Fatal(err)
	}
	t.Logf("changed=%t error=%v stored=%+v", changed, analysisErr, scope.Suggestion)
	if scope.Suggestion == nil || scope.Suggestion.Verification != "unavailable" {
		t.Fatal("explicit analysis failure must persist its unavailable diagnostic for the UI instead of leaving no/stale evidence")
	}
}

func TestPermanentCanonicalTranslationsMustBeFetchedByActualAdapter(t *testing.T) {
	remote := permanentCanonicalAuditRemote(t, false, true)
	_, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	client := gotrakt.NewClient("client", gotrakt.WithBaseURL(remote.URL), gotrakt.WithHTTPClient(remote.Client()))
	s, _, err := d.readEpisodeSuggestion(context.Background(), client, item, gotrakt.IDs{Trakt: 40})
	t.Logf("suggestion=%+v err=%v", s, err)
	if s == nil || s.MatchedByTitleCount != 3 {
		t.Fatal("Spanish source titles and available canonical Spanish translations require adapter enrichment; manually injected ComparisonTitles in unit tests are insufficient")
	}
}

func TestPermanentAirDateSequenceCrossLanguageProposal(t *testing.T) {
	// Source in Plex: Season 2 Episodes 1..5 in Spanish, air dates weekly starting 2025-01-12. No episode TVDB GUIDs.
	// Previous season: Season 1 has 12 episodes.
	// Target in Trakt: Season 1 has 17 episodes (1..12 in 2024, 13..17 in English starting 2025-01-12T15:00:00Z).
	// Trakt has NO Spanish translations.
	plexDates := []string{"2025-01-12", "2025-01-19", "2025-01-26", "2025-02-02", "2025-02-09"}
	traktDates := []string{
		"2025-01-12T15:00:00Z", "2025-01-19T15:00:00Z", "2025-01-26T15:00:00Z",
		"2025-02-02T15:00:00Z", "2025-02-09T15:00:00Z",
	}
	spanishTitles := []string{
		"¡Blutgang, la capital móvil!", "¡Una Escorpio descontrolada!",
		"¡Ha aparecido un galán volador!", "¡Ha aparecido Mizar, el rey herrero!",
		"¡Aparecieron los participantes del...!",
	}
	englishTitles := []string{
		"The Mobile Capital Blutgang", "An Uncontrolled Scorpio",
		"A Flying Gentleman Appears!", "Mizar the Blacksmith King Appears!",
		"The Participants Appear!",
	}

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		t.Logf("mock request: %s %s", r.Method, r.URL.String())
		switch r.URL.Path {
		case "/library/metadata/203", "/library/metadata/205":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []any{
						map[string]any{
							"ratingKey": "203", "type": "episode", "parentIndex": 2, "index": 5,
							"grandparentRatingKey": "series", "originallyAvailableAt": "2025-02-09",
							"duration": 1440000, "title": spanishTitles[4],
						},
					},
				},
			})
		case "/library/metadata/series/allLeaves":
			var leaves []any
			// S1 1..12
			for i := 1; i <= 12; i++ {
				leaves = append(leaves, map[string]any{
					"type": "episode", "parentIndex": 1, "index": i,
					"title": fmt.Sprintf("Episodio %d", i), "originallyAvailableAt": fmt.Sprintf("2024-10-%02d", i),
					"duration": 1440000,
				})
			}
			// S2 1..5
			for i := 1; i <= 5; i++ {
				leaves = append(leaves, map[string]any{
					"type": "episode", "parentIndex": 2, "index": i,
					"title": spanishTitles[i-1], "originallyAvailableAt": plexDates[i-1],
					"duration": 1440000,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": leaves}})
		case "/shows/40/seasons":
			full := false
			for _, level := range strings.Split(r.URL.Query().Get("extended"), ",") {
				if strings.TrimSpace(level) == "full" {
					full = true
				}
			}
			var eps []any
			for i := 1; i <= 12; i++ {
				eps = append(eps, map[string]any{
					"season": 1, "number": i, "title": fmt.Sprintf("Episode %d", i),
					"first_aired": fmt.Sprintf("2024-10-%02dT15:00:00Z", i), "runtime": 24,
				})
			}
			for i := 13; i <= 17; i++ {
				eps = append(eps, map[string]any{
					"season": 1, "number": i, "title": englishTitles[i-13],
					"first_aired": traktDates[i-13], "runtime": 24,
				})
			}
			if !full {
				for _, raw := range eps {
					ep := raw.(map[string]any)
					delete(ep, "first_aired")
					delete(ep, "runtime")
				}
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"number": 1, "episodes": eps}})
		default:
			if strings.Contains(r.URL.Path, "/translations") {
				// No Spanish translations available in Trakt
				_ = json.NewEncoder(w).Encode([]any{})
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remote.Close)

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	item.SeasonNumber = 2
	item.EpisodeNumber = 5
	_ = db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:205:occurrence"})

	ctx := context.Background()
	if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, db, item, "trakt", "40", item.SeriesTitle, 0, 1); err != nil {
		t.Fatal(err)
	}
	reviews, err := db.GetReviews(ctx, item.UserID)
	if err != nil || len(reviews) == 0 {
		t.Fatalf("expected created review: %v", err)
	}

	suggested, err := d.SuggestReviewEpisodes(ctx, item, &reviews[0])
	if err != nil {
		t.Fatalf("unexpected error analyzing episodes: %v", err)
	}
	if !suggested {
		t.Fatalf("expected air-date sequence to generate a suggestion when titles are cross-language and IDs absent")
	}

	reviews, err = db.GetReviews(ctx, item.UserID)
	if err != nil || len(reviews) == 0 {
		t.Fatalf("expected pending review with saved suggestion: %v", err)
	}
	sug := database.ReviewEpisodeSuggestion(&reviews[0])
	if sug == nil {
		t.Fatalf("expected non-nil suggestion stored on review")
	}

	t.Logf("generated suggestion: %+v", sug)
	if sug.SourceSeason != 2 || sug.SourceStart != 1 || sug.SourceEnd != 5 {
		t.Fatalf("expected source S2E1-5, got S%d E%d-%d", sug.SourceSeason, sug.SourceStart, sug.SourceEnd)
	}
	if sug.TargetSeason != 1 || sug.TargetStart != 13 || sug.TargetEnd != 17 {
		t.Fatalf("expected target S1E13-17, got S%d E%d-%d", sug.TargetSeason, sug.TargetStart, sug.TargetEnd)
	}
	if sug.Offset != 12 {
		t.Fatalf("expected offset 12, got %d", sug.Offset)
	}
	if sug.MappingKind != "merged_seasons" {
		t.Fatalf("expected mapping kind merged_seasons, got %s", sug.MappingKind)
	}
	if sug.Verification != "structural_hypothesis" {
		t.Fatalf("expected verification structural_hypothesis, got %s", sug.Verification)
	}

	foundAirDateCheck := false
	for _, chk := range sug.Checks {
		if chk.Code == "air_date_sequence" {
			foundAirDateCheck = true
			if !chk.Passed {
				t.Fatalf("air_date_sequence check must pass")
			}
		}
	}
	if !foundAirDateCheck {
		t.Fatalf("expected air_date_sequence check in checks: %+v", sug.Checks)
	}
}

func TestPermanentAirDateAmbiguousSingleDateMustNotPropose(t *testing.T) {
	// Only 1 episode matches air date; other dates are completely unrelated.
	// An isolated single date must NOT establish an offset.
	source := []catalogEpisode{
		{Season: 2, Number: 1, Title: "Ep 1", AiredDate: "2025-01-12"},
		{Season: 2, Number: 2, Title: "Ep 2", AiredDate: "2025-01-19"},
	}
	target := []catalogEpisode{
		{Season: 1, Number: 13, Title: "Unrelated A", AiredDate: "2025-01-12T15:00:00Z"},
		{Season: 1, Number: 14, Title: "Unrelated B", AiredDate: "2025-06-01T15:00:00Z"}, // 5 months later!
	}

	got := suggestEpisodeBlock(source, target, 2, 1)
	if got != nil {
		t.Fatalf("single isolated air date match must not produce a proposal: %+v", got)
	}
}

func TestPermanentAirDateRegionalPremiereTolerance(t *testing.T) {
	// Japan broadcast date Jan 13 01:00 JST (= Jan 12 16:00 UTC) vs US/UTC Jan 12
	source := []catalogEpisode{
		{Season: 1, Number: 1, Title: "Anterior 1"},
		{Season: 2, Number: 1, Title: "Episodio 1", AiredDate: "2025-01-13"}, // JST date
		{Season: 2, Number: 2, Title: "Episodio 2", AiredDate: "2025-01-20"},
	}
	target := []catalogEpisode{
		{Season: 1, Number: 1, Title: "Previous 1"},
		{Season: 1, Number: 2, Title: "Episode 1", AiredDate: "2025-01-12T16:00:00Z"}, // US streaming date
		{Season: 1, Number: 3, Title: "Episode 2", AiredDate: "2025-01-19T16:00:00Z"},
	}

	got := suggestEpisodeBlock(source, target, 2, 1)
	if got == nil {
		t.Fatalf("regional premiere / timezone tolerance must allow sequence match across 24h difference")
	}
	if got.TargetSeason != 1 || got.TargetStart != 2 || got.TargetEnd != 3 {
		t.Fatalf("expected target S1E2-3, got S%d E%d-%d", got.TargetSeason, got.TargetStart, got.TargetEnd)
	}
	if got.Verification != "structural_hypothesis" {
		t.Fatalf("expected structural_hypothesis verification, got %s", got.Verification)
	}
}

func permanentDateEpisode(season, number int, title, date string) catalogEpisode {
	return catalogEpisode{Season: season, Number: number, Title: title, AiredDate: date, DurationMs: 1440000}
}

func TestPermanentAirDateTiedSequencesMustRemainAmbiguous(t *testing.T) {
	source := []catalogEpisode{
		permanentDateEpisode(2, 1, "Episodio 1", "2025-01-01"),
		permanentDateEpisode(2, 2, "Episodio 2", "2025-01-08"),
	}
	a := []catalogEpisode{permanentDateEpisode(1, 13, "Episode 13", "2025-01-01"), permanentDateEpisode(1, 14, "Episode 14", "2025-01-08")}
	b := []catalogEpisode{permanentDateEpisode(3, 21, "Episode 21", "2025-01-01"), permanentDateEpisode(3, 22, "Episode 22", "2025-01-08")}
	for name, target := range map[string][]catalogEpisode{"A_then_B": append(append([]catalogEpisode{}, a...), b...), "B_then_A": append(append([]catalogEpisode{}, b...), a...)} {
		t.Run(name, func(t *testing.T) {
			s := suggestEpisodeBlock(source, target, 2, 2)
			if s != nil && s.Verification != "unavailable" {
				t.Fatal("two equally supported candidate sequences cannot silently select the first catalog order as an actionable proposal")
			}
		})
	}
}

func TestPermanentAirDateReviewedEpisodeContradictionMustRejectSequence(t *testing.T) {
	source := []catalogEpisode{
		permanentDateEpisode(2, 1, "Episodio 1", "2025-01-01"),
		permanentDateEpisode(2, 2, "Episodio 2", "2025-01-08"),
		permanentDateEpisode(2, 3, "Episodio 3", "2025-06-01"),
	}
	target := []catalogEpisode{
		permanentDateEpisode(1, 13, "Episode 13", "2025-01-01"),
		permanentDateEpisode(1, 14, "Episode 14", "2025-01-08"),
		permanentDateEpisode(1, 15, "Episode 15", "2025-01-15"),
	}
	s := suggestEpisodeBlock(source, target, 2, 3)
	if s != nil && s.Verification != "unavailable" {
		t.Fatal("matching neighbors cannot authorize a reviewed episode whose own known air date contradicts the proposed target")
	}
}

func TestPermanentAirDateUndatedGapMustNotBecomeAirDateEvidence(t *testing.T) {
	source := []catalogEpisode{
		permanentDateEpisode(2, 1, "Episodio 1", "2025-01-01"),
		permanentDateEpisode(2, 2, "Episodio 2", ""),
		permanentDateEpisode(2, 3, "Episodio 3", "2025-01-15"),
	}
	target := []catalogEpisode{
		permanentDateEpisode(1, 13, "Episode 13", "2025-01-01"),
		permanentDateEpisode(1, 14, "Episode 14", ""),
		permanentDateEpisode(1, 15, "Episode 15", "2025-01-15"),
	}
	s := suggestEpisodeBlock(source, target, 2, 2)
	if s == nil {
		return
	}
	for _, ev := range s.Evidence {
		if ev.SourceEpisode == 2 && ev.MatchedBy == "air_date" {
			t.Error("missing dates cannot be labelled as matched air-date evidence")
		}
	}
	for _, check := range s.Checks {
		if check.Code == "air_date_sequence" && check.Passed {
			t.Error("two non-adjacent date anchors do not satisfy the advertised minimum consecutive dated-episode evidence")
		}
	}
}

func TestPermanentAirDateBackwardChronologyMustNotBeMonotone(t *testing.T) {
	source := []catalogEpisode{
		permanentDateEpisode(2, 1, "Episodio 1", "2025-01-02"),
		permanentDateEpisode(2, 2, "Episodio 2", "2025-01-01"),
	}
	target := []catalogEpisode{
		permanentDateEpisode(1, 13, "Episode 13", "2025-01-02"),
		permanentDateEpisode(1, 14, "Episode 14", "2025-01-01"),
	}
	s := suggestEpisodeBlock(source, target, 2, 2)
	if s != nil && s.Verification != "unavailable" {
		t.Fatal("cross-provider date tolerance cannot also certify a backwards sequence as chronological")
	}
}

func TestPermanentAirDateMissingLeafGUIDsMustUsePerEpisodeDetails(t *testing.T) {
	reads := map[string]int{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reads[r.URL.Path]++
		if r.URL.Path == "/library/metadata/series/allLeaves" {
			var eps []any
			for i := 1; i <= 3; i++ {
				eps = append(eps, map[string]any{"ratingKey": fmt.Sprint(200 + i), "type": "episode", "parentIndex": 2, "index": i, "title": fmt.Sprint("Episodio ", i)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": eps}})
			return
		}
		for i := 1; i <= 3; i++ {
			if r.URL.Path == fmt.Sprintf("/library/metadata/%d", 200+i) {
				ep := map[string]any{
					"ratingKey": fmt.Sprint(200 + i), "type": "episode", "parentIndex": 2,
					"index": i, "grandparentRatingKey": "series",
					"Guid": []any{map[string]any{"id": fmt.Sprintf("tvdb://%d", 1000+i)}},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{ep}}})
				return
			}
		}
		t.Errorf("unexpected request %s", r.URL)
		http.NotFound(w, r)
	}))
	defer remote.Close()
	_, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	catalog, _, err := d.sourceEpisodeCatalogWithMetadata(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	withIDs := 0
	for _, ep := range catalog.Episodes {
		if ep.IDs["tvdb"] != "" {
			withIDs++
		}
	}
	if withIDs != 3 {
		t.Fatalf("expected 3 episodes with external IDs, got %d", withIDs)
	}
}

func TestPermanentAirDateDetailAttemptBudgetMustIncludeFailures(t *testing.T) {
	for _, outcome := range []string{"http_503", "wrong_series"} {
		t.Run(outcome, func(t *testing.T) {
			attempts := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/library/metadata/203":
					_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
				case "/library/metadata/series/allLeaves":
					var episodes []any
					for i := 1; i <= 60; i++ {
						episodes = append(episodes, map[string]any{"ratingKey": fmt.Sprint(1000 + i), "type": "episode", "parentIndex": 2, "index": i, "title": fmt.Sprint("Episodio ", i)})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
				default:
					if !strings.HasPrefix(r.URL.Path, "/library/metadata/") {
						t.Errorf("unexpected request: %s", r.URL)
						http.NotFound(w, r)
						return
					}
					attempts++
					if outcome == "http_503" {
						http.Error(w, "temporary failure", http.StatusServiceUnavailable)
						return
					}
					var key int
					_, _ = fmt.Sscanf(r.URL.Path, "/library/metadata/%d", &key)
					_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{map[string]any{"ratingKey": fmt.Sprint(key), "type": "episode", "parentIndex": 2, "index": key - 1000, "grandparentRatingKey": "another-series"}}}})
				}
			}))
			defer remote.Close()
			_, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
			catalog, _, err := d.sourceEpisodeCatalogWithMetadata(context.Background(), item)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("outcome=%s detail_attempts=%d advertised_max=50 episodes=%d", outcome, attempts, len(catalog.Episodes))
			if attempts > 50 {
				t.Fatalf("expected at most 50 detail attempts, got %d", attempts)
			}
		})
	}
}


func TestPermanentFullMetadataRequestAndDecode(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		levels := map[string]bool{}
		for _, level := range strings.Split(r.URL.Query().Get("extended"), ",") {
			levels[strings.TrimSpace(level)] = true
		}
		if !levels["episodes"] || !levels["full"] {
			t.Errorf("catalog requires episodes and full metadata; got %q", r.URL.Query().Get("extended"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"number":1,"episode_count":17,"aired_episodes":17,"episodes":[{"season":1,"number":17,"title":"The Participants Appear!","first_aired":"2025-02-09T15:00:00Z","runtime":24,"ids":{"tvdb":12345,"tmdb":67890}}]}]`))
	}))
	defer remote.Close()
	client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(remote.URL))
	catalog, err := traktEpisodeCatalogWithMetadata(context.Background(), client, gotrakt.IDs{Trakt: 40})
	if err != nil || catalog == nil || len(catalog.Episodes) != 1 {
		t.Fatalf("catalog=%+v err=%v", catalog, err)
	}
	ep := catalog.Episodes[0]
	if ep.AiredDate != "2025-02-09T15:00:00Z" || ep.DurationMs != 1440000 || ep.IDs["tvdb"] != "12345" || ep.IDs["tmdb"] != "67890" {
		t.Fatalf("metadata lost in adapter: %+v", ep)
	}
	t.Logf("HTTP -> catalog: date=%s duration_ms=%d ids=%v", ep.AiredDate, ep.DurationMs, ep.IDs)
}
