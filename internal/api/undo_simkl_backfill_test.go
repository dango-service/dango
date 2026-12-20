package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestUndoSimklBackfillRestoresOnlyMissingEpisodesAndPreservesSpecials(t *testing.T) {
	for _, kind := range []string{"anime", "show"} {
		t.Run(kind, func(t *testing.T) {
			srv, db, item, before, after, token := setupSimklBackfillUndo(t, kind)
			state := after
			// A subsequent personal rating is independent of watch history.
			latestScore := 9.0
			state.Score = &latestScore
			removes, statusWrites := 0, 0
			srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == simklBackfillHistoryPath(kind):
					return simklBackfillResponse(t, req, kind, state), nil
				case req.Method == http.MethodPost && req.URL.Path == "/sync/history/remove":
					removes++
					var input gosimkl.HistoryInput
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					entries := input.Anime
					if kind == "show" {
						entries = input.Shows
						if len(entries) != 1 || len(entries[0].Episodes) != 0 || len(entries[0].Seasons) != 1 || entries[0].Seasons[0].Number != 2 {
							t.Fatalf("TV undo must select season 2 explicitly: %+v", input)
						}
					}
					if len(entries) != 1 || entries[0].IDs.PrimaryID() != 2706956 {
						t.Fatalf("backfill undo must remove only its episode delta: %+v", input)
					}
					episodes := entries[0].Episodes
					if kind == "show" {
						episodes = entries[0].Seasons[0].Episodes
					}
					if len(episodes) != 2 {
						t.Fatalf("backfill undo must remove only its episode delta: %+v", input)
					}
					removed := make(map[int]bool)
					for _, episode := range episodes {
						if episode.Season != 0 || episode.Number != 1 && episode.Number != 3 {
							t.Fatalf("undo removed an old episode or special: %+v", episode)
						}
						removed[episode.Number] = true
					}
					if !removed[1] || !removed[3] {
						t.Fatalf("wrong delta: %+v", episodes)
					}
					state.Episodes = append([]database.TrackerEpisode(nil), before.Episodes...)
					state.Progress = before.Progress
					return watchlistResponse(req, `{"deleted":{"episodes":2}}`), nil
				case req.Method == http.MethodPost && req.URL.Path == "/sync/add-to-list":
					statusWrites++
					var input struct {
						Anime []*gosimkl.SyncItem `json:"anime"`
						Shows []*gosimkl.SyncItem `json:"shows"`
					}
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					entries := input.Anime
					if kind == "show" {
						entries = input.Shows
					}
					if len(entries) != 1 || entries[0].To != before.Status || len(entries[0].Episodes) != 0 || len(entries[0].Seasons) != 0 {
						t.Fatalf("status restoration must not create/clear history: %+v", input)
					}
					state.Status = before.Status
					return watchlistResponse(req, `{}`), nil
				default:
					t.Fatalf("unexpected Simkl backfill undo request: %s %s", req.Method, req.URL)
					return nil, nil
				}
			})})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
			if rec.Code != http.StatusOK || removes != 1 || statusWrites != 1 || state.Status != before.Status || !sameSimklEpisodes(state.Episodes, before.Episodes) || state.Score == nil || *state.Score != latestScore {
				t.Fatalf("backfill undo did not restore prior watch state independently of rating: %d %s removes=%d statuses=%d state=%+v", rec.Code, rec.Body.String(), removes, statusWrites, state)
			}
			stored, err := db.GetOutboxItemByID(context.Background(), item.ID)
			if err != nil || stored == nil || stored.Status != "undone" {
				t.Fatalf("undo was not recorded: %+v, %v", stored, err)
			}
		})
	}
}

func TestUndoSimklBackfillRefusesSubsequentWatchHistoryBeforeMutation(t *testing.T) {
	for _, kind := range []string{"anime", "show"} {
		t.Run(kind, func(t *testing.T) {
			srv, db, item, _, after, token := setupSimklBackfillUndo(t, kind)
			state := after
			state.Progress++
			state.Episodes = append(append([]database.TrackerEpisode(nil), after.Episodes...), database.TrackerEpisode{Season: 0, Number: 8})
			writes := 0
			srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == simklBackfillHistoryPath(kind) {
					return simklBackfillResponse(t, req, kind, state), nil
				}
				writes++
				return watchlistResponse(req, `{}`), nil
			})})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
			if rec.Code != http.StatusConflict || writes != 0 {
				t.Fatalf("subsequent history must block undo before mutation: %d %s writes=%d", rec.Code, rec.Body.String(), writes)
			}
			stored, err := db.GetOutboxItemByID(context.Background(), item.ID)
			if err != nil || stored == nil || stored.Status != "completed" {
				t.Fatalf("refused undo changed the event: %+v, %v", stored, err)
			}
		})
	}
}

func setupSimklBackfillUndo(t *testing.T, mediaType string) (*Server, *database.DB, *model.OutboxItem, database.TrackerState, database.TrackerState, string) {
	t.Helper()
	srv, db, user, token := setupTestServer(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	encrypted, err := crypto.Encrypt("simkl-backfill-token", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "simkl-backfill-auth", UserID: user.ID, Tracker: "simkl", IsEnabled: true, ClientID: "fixture-client", AccessToken: encrypted}); err != nil {
		t.Fatal(err)
	}
	season := 1
	if mediaType == "show" {
		season = 2
	}
	score := 7.0
	before := database.TrackerState{Exists: true, Status: "hold", Progress: 1, Score: &score, WatchStateComplete: true,
		Episodes: []database.TrackerEpisode{{Season: 0, Number: 7}, {Season: season, Number: 2}}}
	after := database.TrackerState{Exists: true, Status: "watching", Progress: 3, Score: &score, WatchStateComplete: true,
		Episodes: []database.TrackerEpisode{{Season: 0, Number: 7}, {Season: season, Number: 1}, {Season: season, Number: 2}, {Season: season, Number: 3}}}
	item := &model.OutboxItem{ID: "simkl-backfill-undo", IdempotencyKey: "jellyfin:simkl-backfill-undo", UserID: user.ID, Tracker: "simkl", MediaType: mediaType,
		MediaItemID: "tvdb:123", TargetMediaID: "simkl:2706956", SeriesTitle: "Backfill fixture", SeasonNumber: season, EpisodeNumber: 3}
	if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		t.Fatal(err)
	}
	if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	return srv, db, item, before, after, token
}

func simklBackfillHistoryPath(kind string) string {
	if kind == "show" {
		return "/sync/all-items/shows/all"
	}
	return "/sync/all-items/anime/all"
}

func simklBackfillResponse(t *testing.T, req *http.Request, kind string, state database.TrackerState) *http.Response {
	t.Helper()
	seasons := make(map[int][]map[string]int)
	for _, episode := range state.Episodes {
		seasons[episode.Season] = append(seasons[episode.Season], map[string]int{"number": episode.Number})
	}
	rows := []any{}
	for _, season := range []int{0, 1, 2} {
		if episodes := seasons[season]; len(episodes) > 0 {
			rows = append(rows, map[string]any{"number": season, "episodes": episodes})
		}
	}
	score := 0.0
	if state.Score != nil {
		score = *state.Score
	}
	collection := "anime"
	if kind == "show" {
		collection = "shows"
	}
	body, err := json.Marshal(map[string]any{collection: []any{map[string]any{
		"status": state.Status, "watched_episodes_count": state.Progress, "user_rating": score,
		"show": map[string]any{"ids": map[string]int{"simkl": 2706956}}, "seasons": rows,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return watchlistResponse(req, string(body))
}
