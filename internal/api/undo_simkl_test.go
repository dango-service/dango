package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func simklUndoEpisodes(progress int, special bool) []database.TrackerEpisode {
	episodes := make([]database.TrackerEpisode, 0, progress+1)
	for number := 1; number <= progress; number++ {
		episodes = append(episodes, database.TrackerEpisode{Season: 1, Number: number})
	}
	if special {
		episodes = append(episodes, database.TrackerEpisode{Season: 0, Number: 7})
	}
	return episodes
}

func setupSimklCorrectionUndo(t *testing.T, before, after database.TrackerState) (*Server, *database.DB, *model.OutboxItem, *model.LibraryEntry, string) {
	t.Helper()
	srv, db, user, token := setupTestServer(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	encrypted, err := crypto.Encrypt("simkl-undo-token", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "simkl-undo-auth", UserID: user.ID, Tracker: "simkl", IsEnabled: true, ClientID: "fixture-client", AccessToken: encrypted}); err != nil {
		t.Fatal(err)
	}
	aniID := 186541
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Space Mercenary", Progress: after.Progress, Status: "CURRENT", AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "simkl-library-undo", IdempotencyKey: "library-edit:simkl-library-undo", UserID: user.ID, Tracker: "simkl", MediaType: "edit_anime", MediaItemID: "anilist:186541", TargetMediaID: "simkl:2706956", SeriesTitle: entry.Title, SeasonNumber: 1, EpisodeNumber: after.Progress}
	if err := db.SaveManualCorrection(ctx, item.ID, "simkl-undo-group", entry.ID, "CURRENT", "CURRENT", before.Progress); err != nil {
		t.Fatal(err)
	}
	if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		t.Fatal(err)
	}
	if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	return srv, db, item, entry, token
}

func simklUndoResponse(t *testing.T, req *http.Request, state database.TrackerState) *http.Response {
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
	body, err := json.Marshal(map[string]any{"anime": []any{map[string]any{
		"status": state.Status, "watched_episodes_count": state.Progress,
		"show": map[string]any{"ids": map[string]int{"simkl": 2706956}}, "seasons": rows,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: req}
}

func TestUndoSimklRollbackPreservesSpecialWithSameEpisodeNumber(t *testing.T) {
	before := database.TrackerState{Exists: true, Status: "watching", Progress: 7, Episodes: simklUndoEpisodes(7, true)}
	after := database.TrackerState{Exists: true, Status: "watching", Progress: 6, Episodes: simklUndoEpisodes(6, true)}
	srv, db, item, entry, token := setupSimklCorrectionUndo(t, before, after)
	state := after
	addCalls, removeCalls := 0, 0
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/sync/all-items/anime/all":
			return simklUndoResponse(t, req, state), nil
		case req.Method == http.MethodPost && req.URL.Path == "/sync/history":
			addCalls++
			var input gosimkl.HistoryInput
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			if len(input.Anime) != 1 || input.Anime[0].IDs.PrimaryID() != 2706956 || len(input.Anime[0].Episodes) != 1 || input.Anime[0].Episodes[0].Number != 7 || input.Anime[0].Episodes[0].Season != 0 {
				t.Fatalf("undo must restore only native regular episode 7: %+v", input)
			}
			state.Progress = 7
			state.Episodes = append(state.Episodes, database.TrackerEpisode{Season: 1, Number: 7})
		case req.Method == http.MethodPost && req.URL.Path == "/sync/history/remove":
			removeCalls++
			t.Error("undo removed watch history instead of restoring regular episode 7")
		case req.Method == http.MethodPost && req.URL.Path == "/sync/add-to-list":
			var input struct {
				Anime []gosimkl.SyncItem `json:"anime"`
			}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Anime) != 1 || input.Anime[0].To != "watching" || len(input.Anime[0].Episodes) != 0 {
				t.Fatalf("unexpected status restoration: %+v, %v", input, err)
			}
		default:
			t.Errorf("unexpected Simkl undo request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	})})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
	if rec.Code != http.StatusOK || addCalls != 1 || removeCalls != 0 || !sameSimklEpisodes(state.Episodes, before.Episodes) {
		t.Fatalf("rollback undo failed: %d %s add=%d remove=%d state=%+v", rec.Code, rec.Body.String(), addCalls, removeCalls, state)
	}
	stored, err := db.GetLibraryEntryByID(context.Background(), entry.UserID, entry.ID)
	if err != nil || stored.Progress != 7 {
		t.Fatalf("undo did not restore library progress: %+v, %v", stored, err)
	}
	event, err := db.GetOutboxItemByID(context.Background(), item.ID)
	if err != nil || event == nil || event.Status != "undone" {
		t.Fatalf("undo was not recorded: %+v, %v", event, err)
	}
}

func TestUndoSimklRejectsChangedSpecialsBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name           string
		beforeProgress int
		before, after  []database.TrackerEpisode
		current        []database.TrackerEpisode
		wantError      string
	}{
		{name: "older snapshot removed a special", beforeProgress: 6, before: simklUndoEpisodes(6, true), after: simklUndoEpisodes(6, false), current: simklUndoEpisodes(6, false), wantError: "non-regular"},
		{name: "older snapshot added a special", beforeProgress: 6, before: simklUndoEpisodes(6, false), after: simklUndoEpisodes(6, true), current: simklUndoEpisodes(6, true), wantError: "non-regular"},
		{name: "same numbers changed seasons remotely", beforeProgress: 7, before: simklUndoEpisodes(7, true), after: simklUndoEpisodes(6, true), current: append(simklUndoEpisodes(5, false), database.TrackerEpisode{Season: 1, Number: 7}, database.TrackerEpisode{Season: 0, Number: 6}), wantError: "changed after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := database.TrackerState{Exists: true, Status: "watching", Progress: tc.beforeProgress, Episodes: tc.before}
			after := database.TrackerState{Exists: true, Status: "watching", Progress: 6, Episodes: tc.after}
			srv, _, item, _, token := setupSimklCorrectionUndo(t, before, after)
			current := after
			current.Episodes = tc.current
			writes := 0
			srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/sync/all-items/anime/all" {
					return simklUndoResponse(t, req, current), nil
				}
				writes++
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
			})})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.wantError) || writes != 0 {
				t.Fatalf("unsafe undo was not refused: %d %s writes=%d", rec.Code, rec.Body.String(), writes)
			}
		})
	}
}

func sameSimklEpisodes(left, right []database.TrackerEpisode) bool {
	if len(left) != len(right) {
		return false
	}
	set := make(map[database.TrackerEpisode]int, len(left))
	for _, ep := range left {
		set[ep]++
	}
	for _, ep := range right {
		if set[ep] == 0 {
			return false
		}
		set[ep]--
	}
	return true
}
