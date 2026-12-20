package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestTraktHistoricalBatchImportsExactEpisodesAndDates(t *testing.T) {
	for _, mode := range []string{"accepted", "mapped", "uncertain accepted", "ignored", "wrong coordinate", "wrong date", "wrong day"} {
		t.Run(mode, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "batch.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			key := []byte("01234567890123456789012345678901")
			if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"}); err != nil {
				t.Fatal(err)
			}
			token, err := crypto.Encrypt("token", key)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: "user", Tracker: "trakt", ClientID: "client", AccessToken: token, IsEnabled: true}); err != nil {
				t.Fatal(err)
			}
			// An explicit source set must override the optional backfill setting.
			if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: "user", BackfillPreviousEpisodes: true}); err != nil {
				t.Fatal(err)
			}
			season, first, last := 2, 1, 3
			if mode == "mapped" {
				season, first, last = 1, 13, 15
				if err := db.CreateOverride(ctx, &model.OverrideRule{UserID: "user", SourceProvider: "tvdb", SourceID: "123", SourceScope: `{"source_season":2,"target_season":1,"media_type":"show"}`, TargetProvider: "trakt", TargetID: "40", SrcStart: 1, SrcEnd: 3, TargetRange: "13-15"}); err != nil {
					t.Fatal(err)
				}
			}
			at := time.Date(2025, 3, 4, 20, 0, 37, 500000000, time.UTC)
			plays := []*gotrakt.HistoryItem{{ID: 10, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: 0, Number: 7}}}
			writes := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/40":
					_ = json.NewEncoder(w).Encode(plays)
				case r.Method == http.MethodGet && r.URL.Path == "/shows/40/seasons":
					_, _ = w.Write([]byte(`[]`))
				case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
					writes++
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Shows) != 1 || len(input.Shows[0].Seasons) != 1 {
						t.Errorf("invalid batch payload: %+v, %v", input, err)
						http.Error(w, "invalid batch", http.StatusBadRequest)
						return
					}
					batch := input.Shows[0].Seasons[0]
					if batch.Number != season || len(batch.Episodes) != 2 || batch.Episodes[0].Number != first || batch.Episodes[1].Number != last {
						t.Errorf("batch inferred unobserved episode 2 or lost source coordinates: %+v", batch)
					}
					for _, episode := range batch.Episodes {
						if episode.Number == first && episode.WatchedAt != "unknown" {
							t.Error("unknown source date was replaced with a fabricated current timestamp")
						}
						if episode.Number == last && episode.WatchedAt != at.Format(time.RFC3339Nano) {
							t.Errorf("source watched date changed: %s", episode.WatchedAt)
						}
						if mode != "ignored" {
							number, watchedAt := episode.Number, episode.WatchedAt
							if parsed, err := time.Parse(time.RFC3339Nano, watchedAt); err == nil {
								// Real Trakt accepts source seconds but returns 00.000.
								watchedAt = parsed.UTC().Truncate(time.Minute).Format(time.RFC3339Nano)
							}
							if mode == "wrong coordinate" {
								number += 100
							}
							if mode == "wrong date" {
								watchedAt = at.Add(time.Hour).Format(time.RFC3339Nano)
							}
							if mode == "wrong day" {
								watchedAt = at.Add(24 * time.Hour).Format(time.RFC3339Nano)
							}
							plays = append(plays, &gotrakt.HistoryItem{ID: int64(11 + len(plays)), WatchedAt: watchedAt, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: batch.Number, Number: number}})
						}
					}
					if mode == "uncertain accepted" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					_, _ = w.Write([]byte(`{"added":{"episodes":2}}`))
				default:
					t.Errorf("batch should use a single history request, not scrobble: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			d := NewDispatcher(db, key, remote.Client(), gotrakt.WithBaseURL(remote.URL))
			item := model.OutboxItem{ID: "batch", UserID: "user", Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:123", TargetMediaID: "trakt:40", SeriesTitle: "History Batch", SeasonNumber: 2, EpisodeNumber: 1}
			if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:parent:occurrence", Historical: true}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 3, WatchedAt: &at}}); err != nil {
				t.Fatal(err)
			}
			probe := item
			err = d.Dispatch(ctx, &probe)
			failure := mode == "ignored" || mode == "wrong coordinate" || mode == "wrong date" || mode == "wrong day"
			if failure != (err != nil) || writes != 1 {
				t.Fatalf("unexpected batch result: err=%v writes=%d", err, writes)
			}
			snapshot, snapshotErr := db.GetUndoSnapshot(ctx, item.ID)
			if snapshotErr != nil || snapshot == nil || len(snapshot.Before.HistoryIDs) != 1 || snapshot.Before.HistoryIDs[0] != 10 {
				t.Fatalf("original unrelated play was not preserved for exact undo: %+v %v", snapshot, snapshotErr)
			}
			if failure {
				if snapshot.After.WatchStateComplete {
					t.Fatal("unconfirmed batch exposed undo")
				}
				if mode != "ignored" {
					probe = item
					if err := d.Dispatch(ctx, &probe); err == nil || writes != 1 {
						t.Fatalf("uncertain batch retry duplicated writes: %v writes=%d", err, writes)
					}
				}
				return
			}
			if !snapshot.After.WatchStateComplete || len(historyDifference(snapshot.After.HistoryIDs, snapshot.Before.HistoryIDs)) != 2 || len(snapshot.After.Episodes) != 2 {
				t.Fatalf("confirmed exact undo delta missing: %+v", snapshot)
			}
			probe = item
			if err := d.Dispatch(ctx, &probe); err != nil || writes != 1 {
				t.Fatalf("confirmed batch retry duplicated plays: %v writes=%d", err, writes)
			}
			other := item
			other.ID = "next-import"
			if err := db.SavePlaybackObservation(ctx, other.ID, &model.PlaybackObservation{SourceKey: "plex:connection:parent:next", Historical: true}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveHistoryBatch(ctx, other.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 3, WatchedAt: &at}}); err != nil {
				t.Fatal(err)
			}
			if err := d.Dispatch(ctx, &other); !errors.Is(err, outbox.ErrSuperseded) || writes != 1 {
				t.Fatalf("new snapshot duplicated previously imported episodes: %v writes=%d", err, writes)
			}
		})
	}
}

func TestTraktBatchEpisodeSuggestionReviewAndAcceptance(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/203":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
		case "/library/metadata/series/allLeaves":
			episodes := []any{}
			for _, ep := range source {
				episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": 2, "index": ep.Number, "title": ep.Title, "Guid": []any{map[string]any{"id": "tvdb://" + ep.IDs["tvdb"]}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
		case "/shows/40/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 1, "episodes": []any{ep(1, 13, 1001, source[0].Title)}},
				map[string]any{"number": 2, "episodes": []any{ep(2, 1, 9999, "An Unrelated Episode"), ep(2, 2, 1002, source[1].Title), ep(2, 3, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			for _, show := range input.Shows {
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	// 1. Unapproved conflicting member S2E1 -> S1E13 must require review before write
	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	item.ID = "test-batch-suggestion"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-review", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}
	err := d.Dispatch(context.Background(), item)
	if writes != 0 || !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("unapproved conflicting member must require review before any batch write: err=%v writes=%d sent=%+v", err, writes, sent)
	}
	reviews, err := db.GetReviews(context.Background(), item.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("expected 1 review: %+v %v", reviews, err)
	}
	sugg := database.ReviewEpisodeSuggestion(&reviews[0])
	if sugg == nil || sugg.TargetSeason != 1 || sugg.TargetStart != 13 {
		t.Fatalf("proposal must be S2E1 -> S1E13: %+v", sugg)
	}

	// 2. Accepting the proposal creates an override. Re-dispatch writes exclusively demonstrated coordinates
	if err := db.CreateOverride(context.Background(), &model.OverrideRule{
		UserID:         item.UserID,
		SourceProvider: "tvdb",
		SourceID:       "410071",
		SourceScope:    `{"source_season":2,"target_season":1,"media_type":"show"}`,
		TargetProvider: "trakt",
		TargetID:       "40",
		SrcStart:       1,
		SrcEnd:         1,
		TargetRange:    "13",
	}); err != nil {
		t.Fatal(err)
	}
	err = d.Dispatch(context.Background(), item)
	if err != nil {
		t.Fatalf("dispatch after accepting suggestion failed: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 batch write, got %d", writes)
	}
	expected := map[database.TrackerEpisode]bool{
		{Season: 1, Number: 13}: true,
		{Season: 2, Number: 2}:  true,
		{Season: 2, Number: 3}:  true,
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Fatalf("sent coordinates mismatch: got %+v, want %+v", sent, expected)
	}
}

func TestTraktBatchRetryDestinationMismatch(t *testing.T) {
	writes := map[string]int{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sync/history/shows/40" || r.URL.Path == "/sync/history/shows/41" {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/sync/history" {
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			target := "40"
			if len(input.Shows) > 0 && input.Shows[0].IDs.Trakt > 0 {
				target = fmt.Sprint(input.Shows[0].IDs.Trakt)
			}
			writes[target]++
			_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": 1}})
			return
		}
		http.NotFound(w, r)
	}))
	defer remote.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "mismatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	key := []byte("01234567890123456789012345678901")
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	token, _ := crypto.Encrypt("token", key)
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: "user", Tracker: "trakt", ClientID: "client", AccessToken: token, IsEnabled: true})
	d := NewDispatcher(db, key, remote.Client(), gotrakt.WithBaseURL(remote.URL))

	item := model.OutboxItem{ID: "event-dest", UserID: "user", Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:100", TargetMediaID: "trakt:40", SeriesTitle: "Show", SeasonNumber: 2, EpisodeNumber: 1}
	_ = db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:201:occurrence", Historical: true})
	_ = db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}})
	_ = db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
		EventID:       item.ID,
		TargetMediaID: "trakt:40",
		Before:        database.TrackerState{WatchStateComplete: true},
	})

	// Retry with TargetMediaID changed to trakt:41 must fail and not write to 41
	item.TargetMediaID = "trakt:41"
	err = d.Dispatch(ctx, &item)
	if err == nil {
		t.Fatal("retry with changed destination must fail")
	}
	if writes["41"] != 0 {
		t.Fatalf("must not write to changed destination: writes=%+v", writes)
	}
	snapshot, _ := db.GetUndoSnapshot(ctx, item.ID)
	if snapshot.TargetMediaID != "trakt:40" {
		t.Fatalf("snapshot destination corrupted: %s", snapshot.TargetMediaID)
	}
}

func TestTraktBatchExplicitUnknownDateVerification(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	wireDate := ""
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/shows/40/seasons":
			_, _ = w.Write([]byte(`[{"number":2,"episodes":[{"season":2,"number":1}]}]`))
		case "/sync/history":
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			wireDate = input.Shows[0].Seasons[0].Episodes[0].WatchedAt
			plays = []*gotrakt.HistoryItem{{ID: 100, WatchedAt: "", Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: 2, Number: 1}}}
			_, _ = w.Write([]byte(`{"added":{"episodes":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "unk.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	key := []byte("01234567890123456789012345678901")
	_ = db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"})
	token, _ := crypto.Encrypt("token", key)
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: "user", Tracker: "trakt", ClientID: "client", AccessToken: token, IsEnabled: true})
	d := NewDispatcher(db, key, remote.Client(), gotrakt.WithBaseURL(remote.URL))

	item := model.OutboxItem{ID: "audit-unk", UserID: "user", Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:100", TargetMediaID: "trakt:40", SeriesTitle: "Show", SeasonNumber: 2, EpisodeNumber: 1}
	_ = db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:201:unk", Historical: true})
	_ = db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}}) // WatchedAt is nil

	err = d.Dispatch(ctx, &item)
	if err != nil {
		t.Fatalf("dispatch with unknown date failed: %v", err)
	}
	if wireDate != "unknown" {
		t.Fatalf("wire date must be explicit unknown: %q", wireDate)
	}

	// Fabricated known date must fail exactBatchHistory
	coord := database.TrackerEpisode{Season: 2, Number: 1}
	wanted := map[database.TrackerEpisode]model.HistoryEpisode{coord: {Season: 2, Number: 1}}
	before := database.TrackerState{WatchStateComplete: true}
	after := database.TrackerState{WatchStateComplete: true, HistoryIDs: []int64{100}}
	fabricated := []*gotrakt.HistoryItem{{ID: 100, WatchedAt: "2026-11-20T12:00:00Z", Episode: &gotrakt.Episode{Season: 2, Number: 1}}}
	if exactBatchHistory(before, after, fabricated, wanted) {
		t.Fatal("exactBatchHistory accepted a fabricated timestamp for an unknown date")
	}
}

func TestTraktBatchOtherTrackerMapMustRequireReview(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/203":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
		case "/library/metadata/series/allLeaves":
			episodes := []any{}
			for _, ep := range source {
				episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": 2, "index": ep.Number, "title": ep.Title, "Guid": []any{map[string]any{"id": "tvdb://" + ep.IDs["tvdb"]}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
		case "/shows/40/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 1, "episodes": []any{ep(1, 13, 1001, source[0].Title)}},
				map[string]any{"number": 2, "episodes": []any{ep(2, 1, 9999, "An Unrelated Episode"), ep(2, 2, 1002, source[1].Title), ep(2, 3, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			for _, show := range input.Shows {
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"mal:100":{"1-3":"1-3"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	item.ID = "audit-batch-other-tracker"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-audit", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if writes != 0 || !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("unapproved conflicting member must require review before any batch write: err=%v writes=%d sent=%+v", err, writes, sent)
	}
	reviews, err := db.GetReviews(context.Background(), item.UserID)
	if err != nil || len(reviews) == 0 {
		t.Fatalf("expected a review for conflicting member: %+v %v", reviews, err)
	}
}

func TestTraktBatchDisabledSuggestionsProceeds(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/shows/40/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 1, 1001, source[0].Title), ep(2, 2, 1002, source[1].Title), ep(2, 3, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, show := range input.Shows {
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	// Suggestions disabled: TraktEpisodeSuggestions = false
	db, d, item := setupTraktEpisodeSuggestion(t, "plex", false, remote)
	item.ID = "audit-batch-disabled-suggestions"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-disabled", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err != nil {
		t.Fatalf("dispatch with disabled suggestions must proceed: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 write, got %d", writes)
	}
	expected := map[database.TrackerEpisode]bool{
		{Season: 2, Number: 1}: true,
		{Season: 2, Number: 2}: true,
		{Season: 2, Number: 3}: true,
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Fatalf("sent coordinates mismatch: got %+v, want %+v", sent, expected)
	}
}

func TestTraktBatchValidTraktCommunityMapAuthoritative(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/shows/40/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 13, 1001, source[0].Title), ep(2, 14, 1002, source[1].Title), ep(2, 15, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, show := range input.Shows {
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	// Mapping fixture explicitly targets trakt:40 with remapping 1-3 -> 13-15
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"trakt:40":{"1-3":"13-15"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	item.ID = "audit-batch-trakt-map"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-trakt-map", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err != nil {
		t.Fatalf("dispatch with valid Trakt community mapping must succeed: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 write, got %d", writes)
	}
	expected := map[database.TrackerEpisode]bool{
		{Season: 2, Number: 13}: true,
		{Season: 2, Number: 14}: true,
		{Season: 2, Number: 15}: true,
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Fatalf("sent coordinates mismatch: got %+v, want %+v", sent, expected)
	}
}

func TestTraktBatchAnimeConsistentMapAuthoritative(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/shows/40/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 1, 1001, source[0].Title), ep(2, 2, 1002, source[1].Title), ep(2, 3, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, show := range input.Shows {
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 40}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	item.MediaType = "anime"
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	// Anime consistent map: only MAL target is declared, all constrained targets agree on 1-3 -> 1-3
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"mal:100":{"1-3":"1-3"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	item.ID = "audit-batch-anime-consistent"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-anime", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err != nil {
		t.Fatalf("dispatch for anime consistent map must succeed under anime contract: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 write, got %d", writes)
	}
	expected := map[database.TrackerEpisode]bool{
		{Season: 2, Number: 1}: true,
		{Season: 2, Number: 2}: true,
		{Season: 2, Number: 3}: true,
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Fatalf("sent coordinates mismatch: got %+v, want %+v", sent, expected)
	}
}

func TestTraktBatchMapDestinationMismatchMustNotWriteWrongDestination(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/shows/40/seasons", "/shows/41/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 13, 1001, source[0].Title), ep(2, 14, 1002, source[1].Title), ep(2, 15, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40", "/sync/history/shows/41":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, show := range input.Shows {
				if show.IDs.Trakt != 41 {
					t.Errorf("coordinates declared for trakt:41 sent to wrong destination: %+v", show.IDs)
				}
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: show.IDs}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	// Mapping fixture explicitly targets trakt:41 with remapping 1-3 -> 13-15
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"trakt:41":{"1-3":"13-15"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	item.ID = "audit-batch-trakt-map-mismatch"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-trakt-map", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err != nil && writes == 0 {
		return
	}
	if err != nil {
		t.Fatalf("dispatch with valid Trakt community mapping must succeed: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 write, got %d", writes)
	}
	expected := map[database.TrackerEpisode]bool{
		{Season: 2, Number: 13}: true,
		{Season: 2, Number: 14}: true,
		{Season: 2, Number: 15}: true,
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Fatalf("sent coordinates mismatch: got %+v, want %+v", sent, expected)
	}
}

func TestTraktBatchAcceptedOverridePrevailsOverConflictingCommunityMap(t *testing.T) {
	var plays []*gotrakt.HistoryItem
	writes := 0
	sent := map[database.TrackerEpisode]bool{}
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/shows/40/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 1, 1001, source[0].Title), ep(2, 2, 1002, source[1].Title), ep(2, 3, 1003, source[2].Title)}},
			})
		case "/sync/history/shows/40":
			_ = json.NewEncoder(w).Encode(plays)
		case "/sync/history":
			writes++
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, show := range input.Shows {
				if show.IDs.Trakt != 40 {
					t.Errorf("override for trakt:40 was sent to wrong destination: %+v", show.IDs)
				}
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						sent[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
						plays = append(plays, &gotrakt.HistoryItem{ID: int64(100 + len(plays)), Show: &gotrakt.Show{IDs: show.IDs}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}, WatchedAt: episode.WatchedAt})
					}
				}
			}
			_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	// Mapping fixture explicitly targets trakt:41 with remapping 1-3 -> 13-15
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"trakt:41":{"1-3":"13-15"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	// Accepted override for S2E1 -> S2E1 under trakt:40 must prevail over the community map for 41
	if err := db.CreateOverride(context.Background(), &model.OverrideRule{
		UserID:         item.UserID,
		SourceProvider: "tvdb",
		SourceID:       "410071",
		SourceScope:    `{"source_season":2,"target_season":2,"media_type":"show"}`,
		TargetProvider: "trakt",
		TargetID:       "40",
		SrcStart:       1,
		SrcEnd:         1,
		TargetRange:    "1",
	}); err != nil {
		t.Fatal(err)
	}

	item.ID = "audit-batch-override-prevails"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-override-prevails", Historical: true}); err != nil {
		t.Fatal(err)
	}
	// Single-episode batch for S2E1 where override exists
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}}); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err != nil {
		t.Fatalf("dispatch with accepted override must succeed: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 write, got %d", writes)
	}
	expected := map[database.TrackerEpisode]bool{
		{Season: 2, Number: 1}: true,
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Fatalf("sent coordinates mismatch: got %+v, want %+v", sent, expected)
	}
}

func TestTraktBatchReviewCandidatePersistenceFailureAndRecovery(t *testing.T) {
	writes := 0
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/203":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
		case "/library/metadata/series/allLeaves":
			episodes := []any{}
			for _, ep := range source {
				episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": 2, "index": ep.Number, "title": ep.Title, "Guid": []any{map[string]any{"id": "tvdb://" + ep.IDs["tvdb"]}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
		case "/shows/40/seasons", "/shows/41/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 13, 1001, source[0].Title)}},
			})
		case "/sync/history/shows/40", "/sync/history/shows/41":
			_ = json.NewEncoder(w).Encode([]any{})
		case "/sync/history":
			writes++
			_, _ = w.Write([]byte(`{"added":{"episodes":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"trakt:41":{"1-3":"13-15"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	item.ID = "batch-review-fail-recovery"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-fail", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}}); err != nil {
		t.Fatal(err)
	}

	// 1. Injected persistence failure during review candidate insertion
	if _, err := db.SQLDB().ExecContext(context.Background(), `CREATE TRIGGER fail_review_insert BEFORE INSERT ON user_reviews BEGIN SELECT RAISE(ABORT, 'injected insert failure'); END`); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err == nil {
		t.Fatal("dispatch must fail when review persistence fails")
	}
	if errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("must not claim ErrNeedsReview when persistence fails: %v", err)
	}
	if writes != 0 {
		t.Fatalf("remote writes must be 0: %d", writes)
	}
	reviews, _ := db.GetReviews(context.Background(), item.UserID)
	if len(reviews) != 0 {
		t.Fatalf("no reviews should exist after insert failure: %+v", reviews)
	}

	// 2. Recovery: drop the failure trigger and retry
	if _, err := db.SQLDB().ExecContext(context.Background(), `DROP TRIGGER fail_review_insert`); err != nil {
		t.Fatal(err)
	}

	err = d.Dispatch(context.Background(), item)
	if !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("recovered dispatch must return ErrNeedsReview: %v", err)
	}
	if writes != 0 {
		t.Fatalf("remote writes must remain 0 during review creation: %d", writes)
	}
	reviews, err = db.GetReviews(context.Background(), item.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("exactly 1 review must exist after recovery: %+v (err=%v)", reviews, err)
	}
}

func TestTraktBatchReviewSuggestionUpdateFailureAndRecovery(t *testing.T) {
	writes := 0
	source := suggestionCatalog(2, 1, true)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/203":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"203","type":"episode","parentIndex":2,"index":3,"grandparentRatingKey":"series"}]}}`))
		case "/library/metadata/series/allLeaves":
			episodes := []any{}
			for _, ep := range source {
				episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": 2, "index": ep.Number, "title": ep.Title, "Guid": []any{map[string]any{"id": "tvdb://" + ep.IDs["tvdb"]}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}})
		case "/shows/40/seasons", "/shows/41/seasons":
			ep := func(season, number, tvdb int, title string) map[string]any {
				return map[string]any{"season": season, "number": number, "title": title, "ids": map[string]int{"tvdb": tvdb}}
			}
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"number": 2, "episodes": []any{ep(2, 13, 1001, source[0].Title)}},
			})
		case "/sync/history/shows/40", "/sync/history/shows/41":
			_ = json.NewEncoder(w).Encode([]any{})
		case "/sync/history":
			writes++
			_, _ = w.Write([]byte(`{"added":{"episodes":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	db, d, item := setupTraktEpisodeSuggestion(t, "plex", true, remote)
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:410071:s2":{"trakt:41":{"1-3":"13-15"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.mappingsSvc = mappings.NewService(mapDir, nil)
	if !d.mappingsSvc.IsLoaded() {
		t.Fatal("mapping fixture failed to load")
	}

	item.ID = "batch-sugg-fail-recovery"
	if err := db.SavePlaybackObservation(context.Background(), item.ID, &model.PlaybackObservation{SourceKey: "plex:connection:203:batch-sugg-fail", Historical: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveHistoryBatch(context.Background(), item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}}); err != nil {
		t.Fatal(err)
	}

	// 1. Injected persistence failure during review suggestion update
	if _, err := db.SQLDB().ExecContext(context.Background(), `CREATE TRIGGER fail_review_update BEFORE UPDATE ON user_reviews BEGIN SELECT RAISE(ABORT, 'injected update failure'); END`); err != nil {
		t.Fatal(err)
	}

	err := d.Dispatch(context.Background(), item)
	if err == nil {
		t.Fatal("dispatch must fail when review suggestion update fails")
	}
	if errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("must not claim ErrNeedsReview when update fails: %v", err)
	}
	if writes != 0 {
		t.Fatalf("remote writes must be 0: %d", writes)
	}

	// 2. Recovery: drop the failure trigger and retry
	if _, err := db.SQLDB().ExecContext(context.Background(), `DROP TRIGGER fail_review_update`); err != nil {
		t.Fatal(err)
	}

	err = d.Dispatch(context.Background(), item)
	if !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("recovered dispatch must return ErrNeedsReview: %v", err)
	}
	if writes != 0 {
		t.Fatalf("remote writes must remain 0 during review creation: %d", writes)
	}
	reviews, err := db.GetReviews(context.Background(), item.UserID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("exactly 1 review must exist without duplicates: %+v (err=%v)", reviews, err)
	}
	sugg := database.ReviewEpisodeSuggestion(&reviews[0])
	if sugg == nil {
		t.Fatal("review must have suggestion attached after recovered dispatch")
	}
}
