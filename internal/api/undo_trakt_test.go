package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

// Watch history has independent IDs for repeat plays of the same episode.
// An undo may remove only the exact records created by its synchronization.
func TestUndoTraktRemovesOnlyOwnedHistoryRecords(t *testing.T) {
	for _, fixture := range []struct {
		name, mediaType string
		retry           bool
		animeMovie      bool
	}{{name: "show", mediaType: "show"}, {name: "movie", mediaType: "movie"}, {name: "anime movie", mediaType: "movie", animeMovie: true}, {name: "retry preserves original before state", mediaType: "show", retry: true}} {
		t.Run(fixture.name, func(t *testing.T) {
			mediaType := fixture.mediaType
			srv, db, item, token := setupTraktHistoryUndo(t, mediaType, true)
			if fixture.animeMovie {
				if _, err := db.SQLDB().ExecContext(context.Background(), `UPDATE sync_outbox SET media_type='anime' WHERE id=?`, item.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.SQLDB().ExecContext(context.Background(), `INSERT INTO sync_video_formats(event_id,video_format) VALUES (?, 'movie')`, item.ID); err != nil {
					t.Fatal(err)
				}
			}
			owned := []int64{102, 103}
			if fixture.retry {
				original, err := db.GetUndoSnapshot(context.Background(), item.ID)
				if err != nil {
					t.Fatal(err)
				}
				// A retry can observe the result of an accepted previous attempt.
				// It must not replace the original pre-sync history with that state.
				retry := database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: original.After, After: original.After}
				if err := db.SaveUndoSnapshot(context.Background(), retry); err != nil {
					t.Fatal(err)
				}
				confirmed := original.After
				confirmed.HistoryIDs = []int64{101, 102, 103, 104}
				confirmed.Episodes = append(confirmed.Episodes, database.TrackerEpisode{Season: 1, Number: 4})
				if err := db.ConfirmUndoSnapshot(context.Background(), item.ID, confirmed); err != nil {
					t.Fatal(err)
				}
				owned = append(owned, 104)
			}
			state := append(append([]int64{101}, owned...), 201)
			var removed []int64
			reads := 0
			srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == traktUndoHistoryPath(mediaType):
					reads++
					return traktUndoHistoryResponse(t, req, mediaType, state), nil
				case req.Method == http.MethodPost && req.URL.Path == "/sync/history/remove":
					var payload map[string]json.RawMessage
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || len(payload) != 1 {
						t.Fatalf("undo must remove by exact history IDs, never a whole title/episode: %v, %v", payload, err)
					}
					if err := json.Unmarshal(payload["ids"], &removed); err != nil {
						t.Fatal(err)
					}
					slices.Sort(removed)
					if !reflect.DeepEqual(removed, owned) {
						t.Fatalf("undo targeted prior or subsequent history records: %v", removed)
					}
					state = []int64{101, 201}
					kind := "episodes"
					if mediaType == "movie" {
						kind = "movies"
					}
					return watchlistResponse(req, fmt.Sprintf(`{"deleted":{"%s":%d}}`, kind, len(owned))), nil
				default:
					t.Fatalf("unexpected Trakt undo request: %s %s", req.Method, req.URL)
					return nil, nil
				}
			})})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
			if rec.Code != http.StatusOK || reads < 2 || !reflect.DeepEqual(state, []int64{101, 201}) {
				t.Fatalf("undo did not preserve prior and subsequent plays: %d %s state=%v reads=%d", rec.Code, rec.Body.String(), state, reads)
			}
			stored, err := db.GetOutboxItemByID(context.Background(), item.ID)
			if err != nil || stored == nil || stored.Status != "undone" {
				t.Fatalf("successful undo was not recorded: %+v, %v", stored, err)
			}
			readsBeforeRetry := reads
			repeated := httptest.NewRecorder()
			srv.ServeHTTP(repeated, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
			if repeated.Code != http.StatusConflict || reads != readsBeforeRetry {
				t.Fatalf("repeating a successful undo must not mutate history again: %d %s reads=%d/%d", repeated.Code, repeated.Body.String(), readsBeforeRetry, reads)
			}
		})
	}
}

func TestUndoTraktRejectsMissingOwnedHistoryWithoutMutation(t *testing.T) {
	srv, db, item, token := setupTraktHistoryUndo(t, "show", true)
	writes := 0
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == traktUndoHistoryPath("show") {
			// A different client removed a record after Dango wrote it. The
			// snapshot no longer describes the change that would be undone.
			return traktUndoHistoryResponse(t, req, "show", []int64{101, 103, 201}), nil
		}
		writes++
		return watchlistResponse(req, `{}`), nil
	})})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
	if rec.Code != http.StatusConflict || writes != 0 {
		t.Fatalf("changed history must block undo before any mutation: %d %s writes=%d", rec.Code, rec.Body.String(), writes)
	}
	stored, err := db.GetOutboxItemByID(context.Background(), item.ID)
	if err != nil || stored == nil || stored.Status != "completed" {
		t.Fatalf("refused undo changed the local event: %+v, %v", stored, err)
	}
}

func TestUndoTraktVerifiesIgnoredRemovalBeforeRecordingSuccess(t *testing.T) {
	srv, db, item, token := setupTraktHistoryUndo(t, "movie", true)
	writes := 0
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == traktUndoHistoryPath("movie") {
			return traktUndoHistoryResponse(t, req, "movie", []int64{101, 102, 103, 201}), nil
		}
		if req.Method == http.MethodPost && req.URL.Path == "/sync/history/remove" {
			writes++
			return watchlistResponse(req, `{"deleted":{"movies":0}}`), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		return nil, nil
	})})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
	if rec.Code != http.StatusConflict || writes != 1 {
		t.Fatalf("an ignored removal must not be reported as undone: %d %s writes=%d", rec.Code, rec.Body.String(), writes)
	}
	stored, err := db.GetOutboxItemByID(context.Background(), item.ID)
	if err != nil || stored == nil || stored.Status != "completed" {
		t.Fatalf("failed remote undo was recorded locally: %+v, %v", stored, err)
	}
}

func TestUndoTraktRefusesLegacySnapshotWithoutExactHistoryIDs(t *testing.T) {
	srv, _, item, token := setupTraktHistoryUndo(t, "show", false)
	requests := 0
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return watchlistResponse(req, `[]`), nil
	})})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
	if rec.Code != http.StatusConflict || requests != 0 {
		t.Fatalf("older progress-only snapshot must not guess a history removal: %d %s requests=%d", rec.Code, rec.Body.String(), requests)
	}
}

func setupTraktHistoryUndo(t *testing.T, mediaType string, complete bool) (*Server, *database.DB, *model.OutboxItem, string) {
	t.Helper()
	srv, db, user, token := setupTestServer(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	encrypted, err := crypto.Encrypt("trakt-undo-token", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-undo-auth", UserID: user.ID, Tracker: "trakt", IsEnabled: true, ClientID: "fixture-client", AccessToken: encrypted}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "trakt-history-undo", IdempotencyKey: "plex:trakt-history-undo", UserID: user.ID, Tracker: "trakt", MediaType: mediaType,
		MediaItemID: "tvdb:123", TargetMediaID: "trakt:1234", SeriesTitle: "History fixture", SeasonNumber: 1, EpisodeNumber: 3}
	if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	before := database.TrackerState{Exists: true, HistoryIDs: []int64{101}, WatchStateComplete: complete}
	after := database.TrackerState{Exists: true, HistoryIDs: []int64{101, 102, 103}, WatchStateComplete: complete}
	if mediaType != "movie" {
		before.Episodes = []database.TrackerEpisode{{Season: 1, Number: 1}}
		after.Episodes = []database.TrackerEpisode{{Season: 1, Number: 1}, {Season: 1, Number: 2}, {Season: 1, Number: 3}}
	}
	if !complete {
		before.HistoryIDs, after.HistoryIDs = nil, nil
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		t.Fatal(err)
	}
	if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	return srv, db, item, token
}

func traktUndoHistoryPath(mediaType string) string {
	if mediaType == "movie" {
		return "/sync/history/movies/1234"
	}
	return "/sync/history/shows/1234"
}

func traktUndoHistoryResponse(t *testing.T, req *http.Request, mediaType string, ids []int64) *http.Response {
	t.Helper()
	rows := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		entry := map[string]any{"id": id, "watched_at": "2026-11-18T12:00:00Z", "action": "watch"}
		if mediaType == "movie" {
			entry["type"] = "movie"
			entry["movie"] = map[string]any{"ids": map[string]int{"trakt": 1234}}
		} else {
			entry["type"] = "episode"
			entry["show"] = map[string]any{"ids": map[string]int{"trakt": 1234}}
			number := int(id - 100)
			if id == 201 {
				number = 2 // A subsequent repeat play of the same episode.
			}
			entry["episode"] = map[string]int{"season": 1, "number": number}
		}
		rows = append(rows, entry)
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	response := watchlistResponse(req, string(data))
	response.Header.Set("X-Pagination-Page-Count", "1")
	return response
}
