package anilist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	goanilist "github.com/dango-service/go-anilist"
)

func TestReadingProgressUsesAniListPreviousAndPreventsRollback(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "anilist-reading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "reader", Username: "reader", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("anilist-reading-test-key")
	token, err := crypto.Encrypt("anilist-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "anilist", AccessToken: token, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	remoteProgress, writes := 25, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(request.Query, "Viewer"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Viewer": map[string]any{"id": 777, "name": "reader"}}})
		case request.Variables["id"] != nil:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{"id": 213942, "chapters": 40, "status": "RELEASING", "title": map[string]any{"romaji": "Manga"}}}})
		case request.Variables["userId"] != nil && request.Variables["mediaId"] != nil:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": map[string]any{"id": 1, "mediaId": 213942, "progress": remoteProgress, "status": "CURRENT"}}})
		case request.Variables["mediaId"] != nil:
			remoteProgress = int(request.Variables["progress"].(float64))
			writes++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{"id": 1, "mediaId": 213942, "progress": remoteProgress, "status": "CURRENT"}}})
		default:
			t.Errorf("unexpected GraphQL query: %s", request.Query)
		}
	}))
	defer server.Close()
	dispatcher := NewDispatcher(db, key, server.Client(), goanilist.WithBaseURL(server.URL))
	first := &model.OutboxItem{ID: "first", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:213942", SeriesTitle: "Manga", SeasonNumber: 1, EpisodeNumber: 34}
	if err := dispatcher.Dispatch(ctx, first); err != nil {
		t.Fatal(err)
	}
	previous, err := db.GetPreviousProgress(ctx, first.ID)
	if err != nil || previous == nil || *previous != 25 {
		t.Fatalf("previous AniList chapter: %v, %v", previous, err)
	}
	if remoteProgress != 34 || writes != 1 {
		t.Fatalf("AniList progress = %d, writes = %d", remoteProgress, writes)
	}
	lower := &model.OutboxItem{ID: "lower", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:213942", SeriesTitle: "Manga", SeasonNumber: 1, EpisodeNumber: 33}
	if err := dispatcher.Dispatch(ctx, lower); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected older chapter to be skipped, got %v", err)
	}
	if remoteProgress != 34 || writes != 1 {
		t.Fatalf("older chapter changed AniList: %d, %d writes", remoteProgress, writes)
	}
}

func TestSettingsAuditAniListStatusSwitchOmitsMutationField(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "status.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "reader", Username: "reader", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("fixture-key")
	token, _ := crypto.Encrypt("fixture-token", key)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "anilist", AccessToken: token, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	off := false
	rules, _ := db.GetSyncRules(ctx, user.ID)
	rules.Status = &off
	if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
		t.Fatal(err)
	}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(request.Query, "Viewer"):
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Viewer": map[string]any{"id": 777, "name": "reader"}}})
		case request.Variables["id"] != nil:
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{"id": 213942, "chapters": 40, "status": "RELEASING", "title": map[string]any{"romaji": "Manga"}}}})
		case request.Variables["userId"] != nil:
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": map[string]any{"id": 1, "mediaId": 213942, "progress": 3, "status": "DROPPED"}}})
		default:
			if _, exists := request.Variables["status"]; exists {
				t.Error("disabled status still sent", request.Variables)
			}
			if request.Variables["progress"] != float64(4) {
				t.Error("progress was lost", request.Variables)
			}
			writes++
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{"id": 1, "mediaId": 213942, "progress": 4, "status": "DROPPED"}}})
		}
	}))
	defer server.Close()
	dispatcher := NewDispatcher(db, key, server.Client(), goanilist.WithBaseURL(server.URL))
	if err := dispatcher.Dispatch(ctx, &model.OutboxItem{ID: "status-disabled", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:213942", SeriesTitle: "Manga", EpisodeNumber: 4}); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatal(writes)
	}
}
