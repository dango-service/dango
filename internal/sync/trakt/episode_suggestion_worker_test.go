package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

func setupTraktEpisodeSuggestion(t *testing.T, provider string, enabled bool, remote *httptest.Server) (*database.DB, *Dispatcher, *model.OutboxItem) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "suggestions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: "user", TraktEpisodeSuggestions: enabled}); err != nil {
		t.Fatal(err)
	}
	key := []byte("01234567890123456789012345678901")
	token, err := crypto.Encrypt("fixture", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: "user", Tracker: "trakt", AccessToken: token, ClientID: "client", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "connection", UserID: "user", ServerType: provider, ServerURL: remote.URL, ServerToken: token, RemoteUserID: "viewer", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "event", UserID: "user", Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:410071", TargetMediaID: "trakt:40", SeriesTitle: "Merged Seasons", SeasonNumber: 2, EpisodeNumber: 3, IdempotencyKey: "playback-event"}
	if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: provider + ":connection:203:occurrence"}); err != nil {
		t.Fatal(err)
	}
	return db, NewDispatcher(db, key, remote.Client(), gotrakt.WithBaseURL(remote.URL)), item
}

func TestTraktEpisodeSuggestionsReadSourceCatalogAndWaitForAcceptance(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			reads, writes := 0, 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodGet {
					writes++
					http.Error(w, "unapproved write", http.StatusBadRequest)
					return
				}
				reads++
				switch r.URL.Path {
				case "/library/metadata/203":
					_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
				case "/library/metadata/series/allLeaves":
					episodes := []any{}
					for _, ep := range suggestionCatalog(2, 1, true) {
						episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": ep.Season, "index": ep.Number, "title": ep.Title, "Guid": []any{map[string]any{"id": "tvdb://" + ep.IDs["tvdb"]}}, "grandparentGuid": "tvdb://410071"})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
				case "/Users/viewer/Items/203":
					_, _ = w.Write([]byte(`{"Id":"203","Type":"Episode","ParentIndexNumber":2,"IndexNumber":3,"SeriesId":"series"}`))
				case "/Shows/series/Episodes":
					episodes := []any{}
					for _, ep := range suggestionCatalog(2, 1, true) {
						episodes = append(episodes, map[string]any{"Type": "Episode", "ParentIndexNumber": ep.Season, "IndexNumber": ep.Number, "Name": ep.Title, "ProviderIds": map[string]string{"Tvdb": ep.IDs["tvdb"]}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Items": episodes, "TotalRecordCount": len(episodes)})
				case "/shows/40/seasons":
					episodes := []any{}
					for _, ep := range suggestionCatalog(1, 13, true) {
						episodes = append(episodes, map[string]any{"season": ep.Season, "number": ep.Number, "title": ep.Title, "ids": map[string]any{"tvdb": mustSuggestionNumber(ep.IDs["tvdb"])}})
					}
					_ = json.NewEncoder(w).Encode([]any{map[string]any{"number": 1, "episodes": episodes}})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			db, dispatcher, item := setupTraktEpisodeSuggestion(t, provider, true, remote)
			ctx := context.Background()
			// Enrich a previously created manual review instead of duplicating it.
			if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, db, item, "trakt", "40", "Merged Seasons", 2020, 1); err != nil {
				t.Fatal(err)
			}
			for attempt := 0; attempt < 2; attempt++ {
				if err := dispatcher.Dispatch(ctx, item); !errors.Is(err, resolution.ErrNeedsReview) {
					t.Fatalf("new correspondence must await acceptance: %v", err)
				}
			}
			if writes != 0 || reads != 6 || item.SeasonNumber != 2 || item.EpisodeNumber != 3 {
				t.Fatalf("suggestion changed tracker state or source coordinates: writes=%d reads=%d item=%+v", writes, reads, item)
			}
			reviews, err := db.GetReviews(ctx, item.UserID)
			if err != nil || len(reviews) != 1 {
				t.Fatalf("retries duplicated the proposal: %+v, %v", reviews, err)
			}
			var scope struct {
				SourceServer string                   `json:"source_server"`
				Suggestion   *model.EpisodeSuggestion `json:"episode_suggestion"`
			}
			if err := json.Unmarshal([]byte(reviews[0].SourceScope), &scope); err != nil || scope.Suggestion == nil || scope.SourceServer != provider {
				t.Fatalf("proposal evidence missing: %s, %v", reviews[0].SourceScope, err)
			}
			if reviews[0].ProposedSrcRange != "1-3" || reviews[0].ProposedTargetRange != "13-15" || scope.Suggestion.TargetSeason != 1 || scope.Suggestion.MatchedEpisodes != 3 {
				t.Fatalf("wrong episode proposal: %+v", reviews[0])
			}
			if overrides, err := db.GetOverrides(ctx, item.UserID); err != nil || len(overrides) != 0 {
				t.Fatalf("suggestion must not silently install an override: %+v, %v", overrides, err)
			}
			if changed, err := dispatcher.SuggestReviewEpisodes(ctx, item, &reviews[0]); err != nil || !changed || writes != 0 {
				t.Fatalf("an existing manual review must support a read-only analysis: changed=%t err=%v writes=%d", changed, err, writes)
			}
		})
	}
}

func TestTraktAcceptedSuggestionBackfillDoesNotTouchEarlierSeasonBlock(t *testing.T) {
	writes := 0
	plays := []*gotrakt.HistoryItem{{ID: 1, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: 1, Number: 1}}}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case r.Method == http.MethodGet && r.URL.Path == "/shows/40/seasons":
			_, _ = w.Write([]byte(`[{"number":1,"aired_episodes":15}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
			writes++
			var input gotrakt.SyncItems
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Shows) != 1 || len(input.Shows[0].Seasons) != 1 {
				t.Errorf("invalid history payload: %+v %v", input, err)
				http.Error(w, "invalid history", http.StatusBadRequest)
				return
			}
			season := input.Shows[0].Seasons[0]
			if season.Number != 1 || len(season.Episodes) != 3 {
				t.Errorf("backfill must stay inside accepted source S2 -> target S1E13–15: %+v", season)
			}
			for i, episode := range season.Episodes {
				if episode.Number != 13+i {
					t.Errorf("backfill crossed the accepted episode block: %+v", episode)
				}
				plays = append(plays, &gotrakt.HistoryItem{ID: int64(2 + i), WatchedAt: episode.WatchedAt, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}})
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3},"not_found":{"episodes":[]}}`))
		default:
			t.Errorf("accepted mapping must not reanalyze or write elsewhere: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	db, dispatcher, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	ctx := context.Background()
	if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: "user", TraktEpisodeSuggestions: true, BackfillPreviousEpisodes: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateOverride(ctx, &model.OverrideRule{ID: "accepted", UserID: "user", SourceProvider: "tvdb", SourceID: "410071", SourceScope: `{"source_season":2,"media_type":"show","target_season":1}`, TargetProvider: "trakt", TargetID: "40", SrcStart: 1, SrcEnd: 3, TargetRange: "13-15"}); err != nil {
		t.Fatal(err)
	}
	original := *item
	if err := dispatcher.Dispatch(ctx, item); err != nil {
		t.Fatal(err)
	}
	if writes != 1 || len(plays) != 4 || plays[0].ID != 1 || plays[0].Episode.Number != 1 {
		t.Fatalf("accepted block modified older watched history: writes=%d plays=%+v", writes, plays)
	}
	if err := dispatcher.Dispatch(ctx, &original); err != nil || writes != 1 {
		t.Fatalf("retry must not add watched plays: writes=%d err=%v", writes, err)
	}
}

func TestTraktSuggestionUnavailableSourceFallsBackWithoutNetworkOrWrites(t *testing.T) {
	requests := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; http.NotFound(w, r) }))
	defer remote.Close()
	db, dispatcher, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	// The playback reference cannot select another user's media connection.
	item.UserID = "different-user"
	if err := db.CreateUser(context.Background(), &model.User{ID: item.UserID, Username: item.UserID, PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dispatcher.sourceEpisodeCatalog(context.Background(), item); err == nil || requests != 0 {
		t.Fatalf("unowned source connection must not be contacted: err=%v requests=%d", err, requests)
	}
	item.UserID = "user"
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "connection", UserID: "user", ServerType: "plex", ServerURL: remote.URL, RemoteUserID: "viewer", IsActive: false}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(context.Background(), item); !errors.Is(err, resolution.ErrNeedsReview) || requests != 0 {
		t.Fatalf("unavailable source must preserve manual review without guessing: err=%v requests=%d", err, requests)
	}
	reviews, err := db.GetReviews(context.Background(), item.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("manual review missing: %+v %v", reviews, err)
	}
	var scope map[string]any
	_ = json.Unmarshal([]byte(reviews[0].SourceScope), &scope)
	if scope["episode_suggestion"] != nil || reviews[0].ProposedTargetRange != "" {
		t.Fatalf("unavailable catalog must not fabricate an episode proposal: %+v", reviews[0])
	}
}

func mustSuggestionNumber(value string) int {
	var number int
	_, _ = fmt.Sscan(value, &number)
	return number
}

func TestTraktEpisodeSuggestionsRespectOptInAndAcceptedMappings(t *testing.T) {
	requests := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; http.NotFound(w, r) }))
	defer remote.Close()
	db, dispatcher, item := setupTraktEpisodeSuggestion(t, "plex", false, remote)
	client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(remote.Client()), gotrakt.WithBaseURL(remote.URL))
	if _, err := dispatcher.resolveShowIDs(context.Background(), client, item); err != nil || requests != 0 {
		t.Fatalf("disabled setting must preserve existing resolution without catalog requests: %v requests=%d", err, requests)
	}
	if err := db.UpsertSyncSettings(context.Background(), &model.SyncSettings{UserID: "user", TraktEpisodeSuggestions: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateOverride(context.Background(), &model.OverrideRule{ID: "accepted", UserID: "user", SourceProvider: "tvdb", SourceID: "410071", SourceScope: `{"source_season":2,"media_type":"show","target_season":1}`, TargetProvider: "trakt", TargetID: "40", SrcStart: 1, SrcEnd: 3, TargetRange: "13-15"}); err != nil {
		t.Fatal(err)
	}
	source := *item
	if _, err := dispatcher.resolveShowIDs(context.Background(), client, item); err != nil || requests != 0 || item.SeasonNumber != 1 || item.EpisodeNumber != 15 {
		t.Fatalf("accepted map must precede suggestions: %+v %v requests=%d", item, err, requests)
	}
	if start, err := dispatcher.acceptedBackfillStart(context.Background(), &source); err != nil || start != 13 {
		t.Fatalf("backfill must begin at accepted destination block: start=%d err=%v", start, err)
	}
}

func TestDirectVideoShowScrobbleSkipsReviewAndBackfillsWhenEpisodeExistsOnTrakt(t *testing.T) {
	writes := 0
	var added []int
	plays := []*gotrakt.HistoryItem{
		{ID: 1, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 283328}}, Episode: &gotrakt.Episode{Season: 1, Number: 1}},
		{ID: 2, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 283328}}, Episode: &gotrakt.Episode{Season: 1, Number: 2}},
		{ID: 3, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 283328}}, Episode: &gotrakt.Episode{Season: 1, Number: 3}},
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/shows/283328/seasons":
			_, _ = w.Write([]byte(`[{"number":1,"aired_episodes":6,"episodes":[{"season":1,"number":1},{"season":1,"number":2},{"season":1,"number":3},{"season":1,"number":4},{"season":1,"number":5},{"season":1,"number":6}]}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/283328":
			_ = json.NewEncoder(w).Encode(plays)
		case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
			writes++
			var input gotrakt.SyncItems
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Shows) != 1 || len(input.Shows[0].Seasons) != 1 {
				t.Errorf("invalid history payload: %+v %v", input, err)
				http.Error(w, "invalid history", http.StatusBadRequest)
				return
			}
			season := input.Shows[0].Seasons[0]
			for i, ep := range season.Episodes {
				added = append(added, ep.Number)
				plays = append(plays, &gotrakt.HistoryItem{
					ID:        int64(10 + i),
					WatchedAt: ep.WatchedAt,
					Show:      &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 283328}},
					Episode:   &gotrakt.Episode{Season: season.Number, Number: ep.Number},
				})
			}
			_, _ = fmt.Fprintf(w, `{"added":{"episodes":%d},"not_found":{"episodes":[]}}`, len(season.Episodes))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "direct.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: "user", TraktEpisodeSuggestions: true, BackfillPreviousEpisodes: true}); err != nil {
		t.Fatal(err)
	}
	key := []byte("01234567890123456789012345678901")
	token, err := crypto.Encrypt("fixture", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: "user", Tracker: "trakt", AccessToken: token, ClientID: "client", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{
		ID:             "direct-event",
		UserID:         "user",
		Tracker:        "trakt",
		MediaType:      "show",
		MediaItemID:    "tvdb:462856",
		TargetMediaID:  "trakt:283328",
		SeriesTitle:    "CIA (2026)",
		SeasonNumber:   1,
		EpisodeNumber:  5,
		IdempotencyKey: model.DirectVideoKeyPrefix + "cia-s01e05",
	}
	if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "direct-video:mpv:cia-s01e05"}); err != nil {
		t.Fatal(err)
	}

	dispatcher := NewDispatcher(db, key, remote.Client(), gotrakt.WithBaseURL(remote.URL))
	if err := dispatcher.Dispatch(ctx, item); err != nil {
		t.Fatalf("direct-video show scrobble should sync without manual review: %v", err)
	}
	if reviews, err := db.GetReviews(ctx, item.UserID); err != nil || len(reviews) != 0 {
		t.Fatalf("expected zero reviews, got %+v (err=%v)", reviews, err)
	}
	if writes != 1 || len(added) != 2 || added[0] != 4 || added[1] != 5 {
		t.Fatalf("expected backfill of missing episodes [4 5], got writes=%d added=%v", writes, added)
	}
}

func TestAcceptedBackfillStartAllowsFullSeasonForIdentitySameSeasonOverride(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "backfill.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	dispatcher := NewDispatcher(db, []byte("01234567890123456789012345678901"), nil)

	if err := db.CreateOverride(ctx, &model.OverrideRule{
		ID:             "identity-s1-e5-plus",
		UserID:         "user",
		SourceProvider: "tvdb",
		SourceID:       "462856",
		SourceScope:    `{"source_season":1,"media_type":"show","target_season":1}`,
		TargetProvider: "trakt",
		TargetID:       "283328",
		SrcStart:       5,
		SrcEnd:         0,
		TargetRange:    "5-",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateOverride(ctx, &model.OverrideRule{
		ID:             "merged-s2-to-s1",
		UserID:         "user",
		SourceProvider: "tvdb",
		SourceID:       "410071",
		SourceScope:    `{"source_season":2,"media_type":"show","target_season":1}`,
		TargetProvider: "trakt",
		TargetID:       "40",
		SrcStart:       1,
		SrcEnd:         3,
		TargetRange:    "13-15",
	}); err != nil {
		t.Fatal(err)
	}

	identityItem := &model.OutboxItem{UserID: "user", MediaItemID: "tvdb:462856", SeriesTitle: "CIA (2026)", MediaType: "show", SeasonNumber: 1, EpisodeNumber: 5}
	if start, err := dispatcher.acceptedBackfillStart(ctx, identityItem); err != nil || start != 1 {
		t.Fatalf("identity same-season override S1E5- -> S1E5- must backfill from 1: start=%d err=%v", start, err)
	}
	mergedItem := &model.OutboxItem{UserID: "user", MediaItemID: "tvdb:410071", SeriesTitle: "Merged Seasons", MediaType: "show", SeasonNumber: 2, EpisodeNumber: 3}
	if start, err := dispatcher.acceptedBackfillStart(ctx, mergedItem); err != nil || start != 13 {
		t.Fatalf("merged-season override S2E1-3 -> S1E13-15 must backfill from 13: start=%d err=%v", start, err)
	}
}
