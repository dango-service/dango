package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

func authenticatedRequest(method, path, token string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, path, body)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	return req
}

func TestManualWatchlistEntryIsUnavailable(t *testing.T) {
	srv, db, user, token := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: uuid.NewString(), UserID: user.ID, Tracker: "anilist", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: uuid.NewString(), UserID: user.ID, Tracker: "myanimelist", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"title":"Test Manga","media_type":"manga","anilist_id":123,"mal_id":456}`)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/watchlist", token, bytes.NewReader(data)))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("manual watchlist input should not be available: %d %s", rec.Code, rec.Body.String())
	}
	var queued int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND media_type = 'plan_manga'`, user.ID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Fatalf("manual input queued %d plan tasks", queued)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestUndoMALRemovesNewEntryAndSuppressesReplay(t *testing.T) {
	srv, db, user, token := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	encrypted, err := crypto.Encrypt("test-mal-token", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: uuid.NewString(), UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, ClientID: "test-client", AccessToken: encrypted}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{IdempotencyKey: "test:ep1", UserID: user.ID, Tracker: "myanimelist", MediaType: "anime", MediaItemID: "tvdb:999", TargetMediaID: "mal:123", SeriesTitle: "Test Anime", SeasonNumber: 1, EpisodeNumber: 1}
	if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: "mal:123", Before: database.TrackerState{}, After: database.TrackerState{Exists: true, Status: "watching", Progress: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	deleted := false
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := ""
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/anime/123"):
			body = `{"id":123,"my_list_status":{"status":"watching","num_episodes_watched":1}}`
		case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/anime/123/my_list_status"):
			deleted = true
		default:
			t.Errorf("unexpected MAL request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
	if rec.Code != http.StatusOK || !deleted {
		t.Fatalf("undo: %d %s deleted=%t", rec.Code, rec.Body.String(), deleted)
	}
	stored, err := db.GetOutboxItemByID(ctx, item.ID)
	if err != nil || stored == nil || stored.Status != "undone" {
		t.Fatalf("event was not marked undone: %#v %v", stored, err)
	}
	replay := &model.OutboxItem{IdempotencyKey: item.IdempotencyKey, UserID: user.ID, Tracker: item.Tracker, MediaType: item.MediaType, MediaItemID: item.MediaItemID, TargetMediaID: item.TargetMediaID, SeriesTitle: item.SeriesTitle, SeasonNumber: 1, EpisodeNumber: 1}
	if err := srv.outboxRepo.Enqueue(ctx, replay); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND idempotency_key = ?`, user.ID, item.IdempotencyKey).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("undone playback was replayed: %d active tasks", count)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/resync", token, nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("resync: %d %s", rec.Code, rec.Body.String())
	}
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND idempotency_key = ? AND status = 'pending'`, user.ID, item.IdempotencyKey).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected one explicit resync task, got %d", count)
	}
}

func TestUndoSimklPlanRemovesOnlyPlannedItem(t *testing.T) {
	srv, db, user, token := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	encrypted, err := crypto.Encrypt("test-simkl-token", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: uuid.NewString(), UserID: user.ID, Tracker: "simkl", IsEnabled: true, ClientID: "test-client", AccessToken: encrypted}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{IdempotencyKey: "watchlist:test:123", UserID: user.ID, Tracker: "simkl", MediaType: "plan_anime", MediaItemID: "anilist:456", TargetMediaID: "simkl:123", SeriesTitle: "Test Anime", SeasonNumber: 1}
	if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: "simkl:123", Before: database.TrackerState{}, After: database.TrackerState{Exists: true, Status: "plantowatch"}}); err != nil {
		t.Fatal(err)
	}
	if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	removed := false
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := "{}"
		switch {
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/sync/all-items/anime/"):
			body = `{"anime":[{"status":"plantowatch","watched_episodes_count":0,"show":{"ids":{"simkl":123}}}]}`
		case req.Method == http.MethodPost && req.URL.Path == "/sync/history/remove":
			var request struct {
				Anime []struct {
					Episodes []any `json:"episodes"`
				} `json:"anime"`
			}
			if err := json.NewDecoder(req.Body).Decode(&request); err != nil || len(request.Anime) != 1 || len(request.Anime[0].Episodes) != 0 {
				t.Errorf("expected a whole-item removal: %+v %v", request, err)
			}
			removed = true
		default:
			t.Errorf("unexpected Simkl request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", token, nil))
	if rec.Code != http.StatusOK || !removed {
		t.Fatalf("undo Simkl plan: %d %s removed=%t", rec.Code, rec.Body.String(), removed)
	}
}
