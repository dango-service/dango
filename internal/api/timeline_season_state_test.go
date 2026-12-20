package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func timelineSeasonEpisodes(season, count int) []database.TrackerEpisode {
	episodes := make([]database.TrackerEpisode, 0, count)
	for number := 1; number <= count; number++ {
		episodes = append(episodes, database.TrackerEpisode{Season: season, Number: number})
	}
	return episodes
}

func TestTimelineTVStatesUseNativeSeasonAndPreserveUndo(t *testing.T) {
	seasonOne, seasonTwo, specials := 1, 2, 0
	seasonHistory := func(secondSeasonCount int) []database.TrackerEpisode {
		return append(timelineSeasonEpisodes(1, 12), timelineSeasonEpisodes(2, secondSeasonCount)...)
	}
	for _, scenario := range []struct {
		name                  string
		tracker               string
		sourceSeason          int
		before, after         database.TrackerState
		explicitEventState    bool
		failed                bool
		wantSeason            *int
		wantBefore, wantAfter any
	}{
		{name: "SIMKL existing full series snapshot", tracker: "simkl", sourceSeason: 2,
			before:     database.TrackerState{Exists: true, Status: "watching", Progress: 15, Episodes: seasonHistory(3), WatchStateComplete: true},
			after:      database.TrackerState{Exists: true, Status: "watching", Progress: 17, Episodes: seasonHistory(5), WatchStateComplete: true},
			wantSeason: &seasonTwo, wantBefore: float64(3), wantAfter: float64(5)},
		{name: "SIMKL explicit display states", tracker: "simkl", sourceSeason: 2, explicitEventState: true,
			before:     database.TrackerState{Exists: true, Status: "watching", Progress: 15, ProgressSeason: &seasonTwo, Episodes: seasonHistory(3), WatchStateComplete: true},
			after:      database.TrackerState{Exists: true, Status: "watching", Progress: 17, ProgressSeason: &seasonTwo, Episodes: seasonHistory(5), WatchStateComplete: true},
			wantSeason: &seasonTwo, wantBefore: float64(3), wantAfter: float64(5)},
		{name: "Trakt legacy source S2 mapped to native S1E13", tracker: "trakt", sourceSeason: 2,
			before:     database.TrackerState{Exists: true, Progress: 12, Episodes: timelineSeasonEpisodes(1, 12), WatchStateComplete: true},
			after:      database.TrackerState{Exists: true, Progress: 13, Episodes: timelineSeasonEpisodes(1, 13), WatchStateComplete: true, HistoryIDs: []int64{13}},
			wantSeason: &seasonOne, wantBefore: float64(12), wantAfter: float64(13)},
		{name: "immutable native season overrides source bucket", tracker: "trakt", sourceSeason: 2, explicitEventState: true,
			before:     database.TrackerState{Exists: true, Progress: 12, ProgressSeason: &seasonOne, Episodes: seasonHistory(3), WatchStateComplete: true},
			after:      database.TrackerState{Exists: true, Progress: 13, ProgressSeason: &seasonOne, Episodes: append(timelineSeasonEpisodes(1, 13), timelineSeasonEpisodes(2, 3)...), WatchStateComplete: true, HistoryIDs: []int64{13}},
			wantSeason: &seasonOne, wantBefore: float64(12), wantAfter: float64(13)},
		{name: "legacy mapped multi-season delta derives native season", tracker: "trakt", sourceSeason: 2,
			before:     database.TrackerState{Exists: true, Progress: 12, Episodes: seasonHistory(3), WatchStateComplete: true},
			after:      database.TrackerState{Exists: true, Progress: 13, Episodes: append(timelineSeasonEpisodes(1, 13), timelineSeasonEpisodes(2, 3)...), WatchStateComplete: true, HistoryIDs: []int64{13}},
			wantSeason: &seasonOne, wantBefore: float64(12), wantAfter: float64(13)},
		{name: "specials remain season zero", tracker: "simkl", sourceSeason: 0,
			before:     database.TrackerState{Exists: true, Progress: 13, ProgressSeason: &specials, Episodes: append(timelineSeasonEpisodes(1, 12), timelineSeasonEpisodes(0, 1)...), WatchStateComplete: true},
			after:      database.TrackerState{Exists: true, Progress: 14, ProgressSeason: &specials, Episodes: append(timelineSeasonEpisodes(1, 12), timelineSeasonEpisodes(0, 2)...), WatchStateComplete: true},
			wantSeason: &specials, wantBefore: float64(1), wantAfter: float64(2)},
		{name: "ambiguous legacy native season is unknown", tracker: "simkl", sourceSeason: 3,
			before: database.TrackerState{Exists: true, Progress: 15, Episodes: seasonHistory(3), WatchStateComplete: true},
			after:  database.TrackerState{Exists: true, Progress: 17, Episodes: seasonHistory(5), WatchStateComplete: true}},
		{name: "legacy global counters cannot become episode numbers", tracker: "simkl", sourceSeason: 2,
			before: database.TrackerState{Exists: true, Progress: 15}, after: database.TrackerState{Exists: true, Progress: 17}},
		{name: "failed unconfirmed zero remains absent", tracker: "simkl", sourceSeason: 2, failed: true,
			before:     database.TrackerState{Exists: true, Progress: 15, Episodes: seasonHistory(3), WatchStateComplete: true},
			wantSeason: &seasonTwo, wantBefore: float64(3)},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			item := &model.OutboxItem{ID: "season-event", IdempotencyKey: "plex:season:playback", UserID: user.ID,
				Tracker: scenario.tracker, MediaType: "show", MediaItemID: "tvdb:410071", TargetMediaID: scenario.tracker + ":40",
				SeriesTitle: "Gilly and Keeves", SeasonNumber: scenario.sourceSeason, EpisodeNumber: 5, MaxRetries: 1}
			if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: scenario.before, After: scenario.after}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveProgressChange(ctx, item.ID, scenario.before.Progress); err != nil {
				t.Fatal(err)
			}
			if scenario.explicitEventState {
				if err := db.SaveEventStates(ctx, item.ID, scenario.before, scenario.after); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.failed {
				if err := srv.outboxRepo.MarkFailed(ctx, item.ID, errors.New("tracker outcome unconfirmed"), 0); err != nil {
					t.Fatal(err)
				}
			} else if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/api/v1/events", "/api/v1/events/" + item.ID} {
				response := httptest.NewRecorder()
				srv.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, session, nil))
				if response.Code != http.StatusOK {
					t.Fatalf("GET %s: %d %s", path, response.Code, response.Body.String())
				}
				var event map[string]any
				if path == "/api/v1/events" {
					var events []map[string]any
					if err := json.Unmarshal(response.Body.Bytes(), &events); err != nil || len(events) != 1 {
						t.Fatalf("timeline: %s (%v)", response.Body.String(), err)
					}
					event = events[0]
				} else if err := json.Unmarshal(response.Body.Bytes(), &event); err != nil {
					t.Fatal(err)
				}
				assertState := func(key string, wantProgress any, raw database.TrackerState) {
					t.Helper()
					state, ok := event[key].(map[string]any)
					if !ok || state["progress"] != wantProgress || state["progress_scope"] != "season" {
						t.Fatalf("%s must expose native season progress %v: %+v", key, wantProgress, event[key])
					}
					if scenario.wantSeason == nil {
						if _, present := state["progress_season"]; present {
							t.Fatalf("ambiguous season was guessed: %+v", state)
						}
					} else if state["progress_season"] != float64(*scenario.wantSeason) {
						t.Fatalf("%s has wrong native season: %+v", key, state)
					}
					if scenario.tracker == "simkl" && state["series_watched_count"] != float64(raw.Progress) {
						t.Fatalf("series count lost its explicit scope: %+v", state)
					}
					if episodes, ok := state["episodes"].([]any); ok {
						for _, value := range episodes {
							if scenario.wantSeason == nil || value.(map[string]any)["season"] != float64(*scenario.wantSeason) {
								t.Fatalf("%s leaked episodes from another season: %+v", key, state)
							}
						}
					}
				}
				assertState("undo_before", scenario.wantBefore, scenario.before)
				if scenario.explicitEventState {
					assertState("sync_before", scenario.wantBefore, scenario.before)
				}
				if scenario.failed {
					if _, exists := event["sync_after"]; exists {
						t.Fatalf("unconfirmed placeholder became a reset: %+v", event)
					}
				} else {
					assertState("sync_after", scenario.wantAfter, scenario.after)
				}
				if scenario.wantBefore == nil {
					if _, exists := event["previous_progress"]; exists {
						t.Fatalf("unknown season has a competing global progress value: %+v", event)
					}
				} else if event["previous_progress"] != scenario.wantBefore {
					t.Fatalf("previous_progress remained global: %+v", event)
				}
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || !reflect.DeepEqual(snapshot.Before, scenario.before) || !reflect.DeepEqual(snapshot.After, scenario.after) {
				t.Fatalf("HTTP projection changed persisted Undo state: %+v (%v)", snapshot, err)
			}
			if scenario.explicitEventState {
				state, err := db.GetEventStates(ctx, item.ID)
				if err != nil || state == nil || !reflect.DeepEqual(state.Before, scenario.before) || !reflect.DeepEqual(state.After, scenario.after) {
					t.Fatalf("HTTP projection changed persisted observed state: %+v (%v)", state, err)
				}
			}
		})
	}
}
