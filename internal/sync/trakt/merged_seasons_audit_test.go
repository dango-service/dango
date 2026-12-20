package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

// A contiguous LOCAL prefix is not evidence that a season is complete.
// Even perfect IDs for the observed block cannot prove unobserved coverage.
func TestPermanentMergedLocalPrefixMustNotClaimCompleteCatalogs(t *testing.T) {
	source := append(generateSeasonCatalog(1, 3, 1, 1001), generateSeasonCatalog(2, 1, 1, 2001)...)
	target := append(generateSeasonCatalog(1, 3, 1, 1001), generateSeasonCatalog(1, 1, 4, 2001)...)
	s := suggestEpisodeBlock(source, target, 2, 1)
	if s == nil {
		t.Fatal("observed shared episode ID should support a partial block suggestion")
	}
	t.Logf("source_complete=%t target_complete=%t previous_count=%d verification=%s checks=%+v", s.SourceCatalogComplete, s.TargetCatalogComplete, s.PreviousBlockCount, s.Verification, s.Checks)
	if s.SourceCatalogComplete || s.TargetCatalogComplete {
		t.Error("local contiguous prefix and nonempty target cannot certify complete catalogs without coverage metadata")
	}
	for _, check := range s.Checks {
		if check.Code == "previous_block" && check.Passed && strings.Contains(check.Message, "completo") {
			t.Error("previous-block check claims a complete canonical catalog using only the local prefix")
		}
	}
}

type permMergedFixture struct {
	d         *Dispatcher
	item      *model.OutboxItem
	writes    int
	scrobbles int
	sent      []string
}

func permMergedFixtureFor(t *testing.T, historical bool, community string, sameCoordinates ...bool) *permMergedFixture {
	t.Helper()
	f := &permMergedFixture{}
	source := append(generateSeasonCatalog(1, 12, 1, 1001), generateSeasonCatalog(2, 3, 1, 2001)...)
	target := append(generateSeasonCatalog(1, 12, 1, 1001), generateSeasonCatalog(1, 3, 13, 2001)...)
	if len(sameCoordinates) > 0 && sameCoordinates[0] {
		target = source
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/203":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
		case "/library/metadata/series/allLeaves":
			var episodes []any
			for _, ep := range source {
				episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": ep.Season, "index": ep.Number, "title": ep.Title, "Guid": []any{map[string]any{"id": "tvdb://" + ep.IDs["tvdb"]}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
		case "/shows/40/seasons":
			var episodes []any
			for _, ep := range target {
				episodes = append(episodes, map[string]any{"season": ep.Season, "number": ep.Number, "title": ep.Title, "ids": map[string]any{"tvdb": mustSuggestionNumber(ep.IDs["tvdb"])}})
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"number": 1, "episodes": episodes}})
		case "/sync/history/shows/40":
			_, _ = w.Write([]byte(`[]`))
		case "/scrobble/stop":
			f.scrobbles++
			// Unsupported scrobble endpoint exercises the existing history fallback.
			http.NotFound(w, r)
		case "/sync/history":
			f.writes++
			var input gotrakt.SyncItems
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			for _, show := range input.Shows {
				for _, season := range show.Seasons {
					for _, ep := range season.Episodes {
						f.sent = append(f.sent, positionForPermAudit(season.Number, ep.Number))
					}
				}
			}
			// Realistic rejection: only S1 exists in this complete fixture.
			_, _ = w.Write([]byte(`{"added":{"episodes":0},"not_found":{"episodes":[{"season":2,"number":3}]}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remote.Close)
	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	item.MediaType = "anime"
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mappings", "mappings_anime.json"), []byte(community), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(dir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("fixture mapping not loaded")
	}
	if historical {
		item.ID = "historical-merged-audit"
		if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:occurrence", Historical: true}); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 3}}); err != nil {
			t.Fatal(err)
		}
	}
	f.d, f.item = d, item
	return f
}

func positionForPermAudit(season, number int) string {
	b, _ := json.Marshal([]int{season, number})
	return string(b)
}

func TestPermanentMergedTrustedMapMustNotWriteAbsentSeason(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "live"
		if historical {
			name = "historical"
		}
		for label, community := range map[string]string{
			"explicit_trakt":               `{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"1-3"}}}`,
			"anime_other_tracker_contract": `{"tvdb_show:410071:s2":{"mal:100":{"1-3":"1-3"}}}`,
		} {
			t.Run(name+"/"+label, func(t *testing.T) {
				f := permMergedFixtureFor(t, historical, community)
				original := *f.item
				attempts := 1
				if historical {
					attempts = 2
				}
				var err error
				for attempt := 1; attempt <= attempts; attempt++ {
					item := original // worker reloads original source coordinates on retry
					err = f.d.Dispatch(context.Background(), &item)
					t.Logf("attempt=%d history_writes=%d sent=%v err=%v", attempt, f.writes, f.sent, err)
				}
				reviews, readErr := f.d.db.GetReviews(context.Background(), f.item.UserID)
				if readErr != nil {
					t.Fatal(readErr)
				}
				t.Logf("history_writes=%d scrobble_writes=%d sent=[season,episode]%v reviews=%d err=%v", f.writes, f.scrobbles, f.sent, len(reviews), err)
				if f.writes != 0 || f.scrobbles != 0 || !errors.Is(err, resolution.ErrNeedsReview) || len(reviews) == 0 {
					t.Fatal("catalog contradicts authoritative community map: must persist a mapping review before any write")
				}
			})
		}
	}
}

func TestPermanentMergedProviderRejectionMustRemainVisible(t *testing.T) {
	// Coordinates exist, but the provider explicitly rejects this write.
	// This keeps the diagnosis assertion independent of the missing-season fix.
	f := permMergedFixtureFor(t, true, `{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"1-3"}}}`, true)
	err := f.d.Dispatch(context.Background(), f.item)
	t.Logf("writes=%d sent=%v err=%v", f.writes, f.sent, err)
	if f.writes != 1 {
		t.Fatal("valid authoritative coordinates must exercise exactly one provider rejection")
	}
	if err == nil || !strings.Contains(err.Error(), "provider_rejected_entries") {
		t.Fatal("provider not_found episode rejection was hidden by the history-count verification error")
	}
}

func TestPermanentMergedAnimeWithoutCommunityMapMustBuildSuggestion(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "live"
		if historical {
			name = "historical"
		}
		t.Run(name, func(t *testing.T) {
			f := permMergedFixtureFor(t, historical, `{"tvdb_show:999999:s1":{"trakt:99":{"1-3":"1-3"}}}`)
			err := f.d.Dispatch(context.Background(), f.item)
			reviews, readErr := f.d.db.GetReviews(context.Background(), f.item.UserID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !errors.Is(err, resolution.ErrNeedsReview) || f.writes != 0 || len(reviews) != 1 {
				t.Fatalf("expected a single review without writes: err=%v writes=%d reviews=%d", err, f.writes, len(reviews))
			}
			suggestion := database.ReviewEpisodeSuggestion(&reviews[0])
			t.Logf("historical=%t suggestion=%+v", historical, suggestion)
			if suggestion == nil || suggestion.TargetSeason != 1 || suggestion.TargetStart != 13 || suggestion.Offset != 12 {
				t.Fatal("shared episode IDs prove S2E1-3 -> S1E13-15; generic review must be enriched with this suggestion")
			}
		})
	}
}

func TestPermanentMergedFollowupSameCoordinatesIDProofMustNotRequireReview(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "live"
		if historical {
			name = "historical"
		}
		t.Run(name, func(t *testing.T) {
			f := permMergedFixtureFor(t, historical, `{"tvdb_show:999999:s1":{"trakt:99":{"1-3":"1-3"}}}`, true)
			err := f.d.Dispatch(context.Background(), f.item)
			reviews, readErr := f.d.db.GetReviews(context.Background(), f.item.UserID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			t.Logf("historical=%t writes=%d reviews=%d err=%v", historical, f.writes, len(reviews), err)
			if errors.Is(err, resolution.ErrNeedsReview) || len(reviews) != 0 || f.writes != 1 {
				t.Fatal("same-coordinate ID evidence must permit dispatch in live and historical modes without a redundant mapping review")
			}
		})
	}
}

func TestPermanentMergedFollowupInvalidAcceptedOverrideMustNotWriteAbsentSeason(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "live"
		if historical {
			name = "historical"
		}
		t.Run(name, func(t *testing.T) {
			f := permMergedFixtureFor(t, historical, `{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"1-3"}}}`)
			if err := f.d.db.CreateOverride(context.Background(), &model.OverrideRule{
				UserID: f.item.UserID, SourceProvider: "tvdb", SourceID: "410071",
				SourceScope:    `{"source_season":2,"target_season":2,"media_type":"anime"}`,
				TargetProvider: "trakt", TargetID: "40", SrcStart: 1, SrcEnd: 3, TargetRange: "1-3",
			}); err != nil {
				t.Fatal(err)
			}
			err := f.d.Dispatch(context.Background(), f.item)
			reviews, readErr := f.d.db.GetReviews(context.Background(), f.item.UserID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			t.Logf("historical=%t history_writes=%d scrobbles=%d reviews=%d err=%v", historical, f.writes, f.scrobbles, len(reviews), err)
			if f.writes != 0 || f.scrobbles != 0 || !errors.Is(err, resolution.ErrNeedsReview) || len(reviews) != 1 {
				t.Fatal("accepted override retains priority, but absent target coordinates must stop writes and require explicit correction")
			}
		})
	}
}

// Source coordinates are valid in Trakt, but the selected rule changes them
// to absent coordinates. Source identity must not authorize a different final
// destination, nor may a helper's "no review needed" become sync success.
func TestPermanentMergedCoordinateConflictMustNotUseSourceIdentityForInvalidMappedTarget(t *testing.T) {
	for _, historical := range []bool{false, true} {
		mode := "live"
		if historical {
			mode = "historical"
		}
		for _, kind := range []string{"override", "community"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				community := `{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"1-3"}}}`
				if kind == "community" {
					community = `{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"13-15"}}}`
				}
				// The target contains S2E1-3, with exactly the source episode IDs.
				// It contains neither S3 nor S2E13-15.
				f := permMergedFixtureFor(t, historical, community, true)
				if kind == "override" {
					if err := f.d.db.CreateOverride(context.Background(), &model.OverrideRule{
						UserID: f.item.UserID, SourceProvider: "tvdb", SourceID: "410071",
						SourceScope:    `{"source_season":2,"target_season":3,"media_type":"anime"}`,
						TargetProvider: "trakt", TargetID: "40", SrcStart: 1, SrcEnd: 3, TargetRange: "1-3",
					}); err != nil {
						t.Fatal(err)
					}
				}
				err := f.d.Dispatch(context.Background(), f.item)
				reviews, readErr := f.d.db.GetReviews(context.Background(), f.item.UserID)
				if readErr != nil {
					t.Fatal(readErr)
				}
				t.Logf("mode=%s rule=%s history_writes=%d scrobbles=%d sent=%v reviews=%d err=%v", mode, kind, f.writes, f.scrobbles, f.sent, len(reviews), err)
				if err == nil {
					t.Error("dispatcher returned success without any confirmed history change despite an invalid selected destination")
				}
				if !errors.Is(err, resolution.ErrNeedsReview) || f.writes != 0 || f.scrobbles != 0 || len(reviews) != 1 {
					t.Error("selected destination contradicts source identity: must persist a conflict review before any external write")
				}
			})
		}
	}
}

func TestPermanentMergedCoordinateConflictOutboxEngineTransitionsToReview(t *testing.T) {
	f := permMergedFixtureFor(t, false, `{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"13-15"}}}`, true)
	ctx := context.Background()
	repo := outbox.NewRepository(f.d.db.SQLDB())
	if err := repo.Enqueue(ctx, f.item); err != nil {
		t.Fatal(err)
	}
	ready, err := repo.FetchReady(ctx, 10, 0)
	if err != nil || len(ready) == 0 {
		t.Fatalf("expected ready item: %v (err: %v)", ready, err)
	}
	item := &ready[0]
	claimed, err := repo.MarkProcessing(ctx, item)
	if err != nil || !claimed {
		t.Fatalf("failed to claim item: claimed=%t, err=%v", claimed, err)
	}
	dispatchErr := f.d.Dispatch(ctx, item)
	if !errors.Is(dispatchErr, resolution.ErrNeedsReview) {
		t.Fatalf("expected ErrNeedsReview, got %v", dispatchErr)
	}
	if err := repo.MarkForReview(ctx, item.ID, dispatchErr); err != nil {
		t.Fatalf("failed to mark for review: %v", err)
	}
	stored, err := f.d.db.GetOutboxItemByID(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "review" {
		t.Fatalf("outbox item status must be review, got %s", stored.Status)
	}
	reviews, err := f.d.db.GetReviews(ctx, f.item.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("expected 1 review item, got %d (err: %v)", len(reviews), err)
	}
}
