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

func TestTimelineProgressDiffIncludesTVSeason(t *testing.T) {
	for _, scenario := range []struct {
		mediaType string
		season    int
		want      string
	}{
		{mediaType: "show", season: 2, want: "S2E6"},
		{mediaType: "series", season: 2, want: "S2E6"},
		{mediaType: "show", season: 0, want: "S0E6"},
		{mediaType: "show", season: -1, want: "S1E6"},
		{mediaType: "anime", season: 2, want: "E6"},
	} {
		t.Run(scenario.mediaType+"/"+scenario.want, func(t *testing.T) {
			event := formatEventItem(model.OutboxItem{MediaType: scenario.mediaType, SeasonNumber: scenario.season, EpisodeNumber: 6})
			if event["progress_diff"] != scenario.want {
				t.Fatalf("progress_diff=%v, want %s", event["progress_diff"], scenario.want)
			}
		})
	}
}

func TestTimelinePublishesOnlyKnownAfterStates(t *testing.T) {
	removedScore := 0.0
	previousScore := 8.0
	for _, scenario := range []struct {
		name      string
		tracker   string
		mediaType string
		status    string
		after     database.TrackerState
		observed  *database.TrackerState
		wantAfter bool
		wantUndo  bool
	}{
		{name: "failed Simkl placeholder", tracker: "simkl", mediaType: "show", status: "dead"},
		{name: "pending Trakt placeholder", tracker: "trakt", mediaType: "show", status: "pending"},
		{name: "completed legacy placeholder", tracker: "simkl", mediaType: "show", status: "completed"},
		{name: "confirmed history", tracker: "simkl", mediaType: "show", status: "completed",
			after: database.TrackerState{Exists: true, Progress: 16, WatchStateComplete: true}, wantAfter: true, wantUndo: true},
		{name: "confirmed absence", tracker: "simkl", mediaType: "show", status: "completed",
			after: database.TrackerState{WatchStateComplete: true}, wantAfter: true},
		{name: "zero progress entry", tracker: "anilist", mediaType: "anime", status: "completed",
			after: database.TrackerState{Exists: true, Status: "PLANNING"}, wantAfter: true, wantUndo: true},
		{name: "rating removed", tracker: "trakt", mediaType: "rate_show", status: "completed",
			after: database.TrackerState{Score: &removedScore}, wantAfter: true, wantUndo: true},
		{name: "explicit event state overrides undo", tracker: "simkl", mediaType: "show", status: "completed",
			after:    database.TrackerState{Exists: true, Progress: 16, WatchStateComplete: true},
			observed: &database.TrackerState{Exists: true, Progress: 18}, wantAfter: true, wantUndo: true},
		{name: "explicit absent event state", tracker: "trakt", mediaType: "show", status: "dead",
			observed: &database.TrackerState{}, wantAfter: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			item := &model.OutboxItem{ID: "timeline-event", IdempotencyKey: "plex:season-two-episode-four", UserID: user.ID,
				Tracker: scenario.tracker, MediaType: scenario.mediaType, MediaItemID: "tvdb:410071", TargetMediaID: scenario.tracker + ":123",
				SeriesTitle: "Gilly and Keeves", SeasonNumber: 2, EpisodeNumber: 4, MaxRetries: 1}
			if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			switch scenario.status {
			case "completed":
				if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
					t.Fatal(err)
				}
			case "dead":
				if err := srv.outboxRepo.MarkFailed(ctx, item.ID, errors.New("tracker outcome unconfirmed"), 0); err != nil {
					t.Fatal(err)
				}
			}
			before := database.TrackerState{Exists: true, Status: "watching", Progress: 15, Score: &previousScore, WatchStateComplete: true}
			if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID,
				Before: before, After: scenario.after}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveProgressChange(ctx, item.ID, before.Progress); err != nil {
				t.Fatal(err)
			}
			if scenario.observed != nil {
				if err := db.SaveEventStates(ctx, item.ID, before, *scenario.observed); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{"/api/v1/events", "/api/v1/events/" + item.ID} {
				t.Run(path, func(t *testing.T) {
					response := httptest.NewRecorder()
					srv.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, session, nil))
					if response.Code != http.StatusOK {
						t.Fatalf("GET %s: %d %s", path, response.Code, response.Body.String())
					}
					var event map[string]any
					if path == "/api/v1/events" {
						var events []map[string]any
						if err := json.Unmarshal(response.Body.Bytes(), &events); err != nil || len(events) != 1 {
							t.Fatalf("unexpected timeline: %s (%v)", response.Body.String(), err)
						}
						event = events[0]
					} else if err := json.Unmarshal(response.Body.Bytes(), &event); err != nil {
						t.Fatal(err)
					}
					if _, present := event["sync_after"]; present != scenario.wantAfter {
						t.Fatalf("sync_after present=%t, want %t: %+v", present, scenario.wantAfter, event)
					}
					seasonal := scenario.mediaType == "show" || scenario.mediaType == "series"
					wantBefore := any(float64(15))
					if seasonal {
						// These legacy fixtures have a series counter but no
						// episode coordinates from which to establish a season.
						wantBefore = nil
					}
					if event["previous_progress"] != wantBefore || event["undo_before"].(map[string]any)["progress"] != wantBefore {
						t.Fatalf("previous progress must respect its observed scope: %+v", event)
					}
					if event["can_undo"] != scenario.wantUndo {
						t.Fatalf("can_undo=%v, want %t", event["can_undo"], scenario.wantUndo)
					}
					if scenario.wantAfter {
						want := scenario.after
						if scenario.observed != nil {
							want = *scenario.observed
							if event["sync_before"].(map[string]any)["progress"] != wantBefore {
								t.Fatalf("explicit before state was not preserved: %+v", event)
							}
						}
						encoded, err := json.Marshal(want)
						if err != nil {
							t.Fatal(err)
						}
						var expected map[string]any
						if err := json.Unmarshal(encoded, &expected); err != nil {
							t.Fatal(err)
						}
						if !seasonal && !reflect.DeepEqual(event["sync_after"], expected) {
							t.Fatalf("sync_after=%+v, want %+v", event["sync_after"], expected)
						}
						if seasonal && event["sync_after"].(map[string]any)["progress_scope"] != "season" {
							t.Fatalf("TV states must declare their season scope: %+v", event["sync_after"])
						}
					}
				})
			}
		})
	}
}
