package anilist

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
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	goanilist "github.com/dango-service/go-anilist"
)

func TestAniListDispatcher_Dispatch(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901") // 32 bytes

	// Mock AniList GraphQL Server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-anilist-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"errors": []map[string]string{{"message": "Invalid token"}},
			})
			return
		}

		var req struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Query, "Viewer") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Viewer": map[string]any{"id": 777, "name": "anilist_fan"}}})
			return
		}
		if req.Variables["userId"] != nil && req.Variables["mediaId"] != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": nil}})
			return
		}

		// 1. GetByID
		if id, ok := req.Variables["id"]; ok && id != nil {
			eps := 24
			if id == float64(137667) {
				eps = 13
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{
					"Media": map[string]interface{}{
						"id":       id,
						"episodes": eps,
						"status":   "FINISHED",
						"title": map[string]string{
							"romaji": "Overridden Anime",
						},
					},
				},
			})
			return
		}

		// 2. GetByIDMal
		if idMal, ok := req.Variables["idMal"]; ok && idMal != nil {
			eps := 12
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{
					"Media": map[string]interface{}{
						"id":       999,
						"idMal":    idMal,
						"episodes": eps,
						"title": map[string]string{
							"romaji": "Clannad",
						},
					},
				},
			})
			return
		}

		// 2. Search
		if search, ok := req.Variables["search"]; ok && search != nil {
			if strings.Contains(strings.ToLower(search.(string)), "zeroresults") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"data": map[string]interface{}{
						"Page": map[string]interface{}{
							"media": []map[string]interface{}{},
						},
					},
				})
				return
			}
			eps := 24
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{
					"Page": map[string]interface{}{
						"media": []map[string]interface{}{
							{
								"id":       888,
								"episodes": eps,
								"title": map[string]string{
									"romaji": search.(string),
								},
							},
						},
					},
				},
			})
			return
		}

		// 3. SaveMediaListEntry
		if mediaID, ok := req.Variables["mediaId"]; ok && mediaID != nil {
			progress := 1
			if p, ok := req.Variables["progress"].(float64); ok {
				progress = int(p)
			}
			status := "CURRENT"
			if s, ok := req.Variables["status"].(string); ok {
				status = s
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{
					"SaveMediaListEntry": map[string]interface{}{
						"id":        777,
						"mediaId":   mediaID,
						"progress":  progress,
						"status":    status,
						"updatedAt": time.Now().Unix(),
					},
				},
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer server.Close()

	// Initialize test SQLite DB
	dbPath := filepath.Join(t.TempDir(), "dango_anilist_test.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()

	// Seed user
	user := &model.User{
		ID:           "user-ani-1",
		Username:     "anilist_fan",
		PasswordHash: "secret",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Seed encrypted tracker auth
	encToken, err := crypto.Encrypt("valid-anilist-token", encKey)
	if err != nil {
		t.Fatalf("crypto.Encrypt: %v", err)
	}
	auth := &model.TrackerAuth{
		UserID:      user.ID,
		Tracker:     "anilist",
		AccessToken: encToken,
		IsEnabled:   true,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatalf("UpsertTrackerAuth: %v", err)
	}

	dispatcher := NewDispatcher(db, encKey, server.Client(), goanilist.WithBaseURL(server.URL))

	t.Run("Dispatch with MAL ID mapping", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-ani-1",
			UserID:        user.ID,
			Tracker:       "anilist",
			MediaItemID:   "mal:2167",
			SeriesTitle:   "Clannad",
			EpisodeNumber: 5,
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("Dispatch with title search and series completion", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-ani-2",
			UserID:        user.ID,
			Tracker:       "anilist",
			MediaItemID:   "tvdb:9999",
			SeriesTitle:   "Steins;Gate",
			EpisodeNumber: 24, // Matches 24 total episodes -> Status completed
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("finished catalog completes despite incomplete Plex season flag", func(t *testing.T) {
		dataDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dataDir, "mappings"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:999999:s1":{"anilist:137667":{"1-13":"1-13"}}}`), 0600); err != nil {
			t.Fatal(err)
		}
		dispatcher.SetMappingsService(mappings.NewService(dataDir, nil))
		item := &model.OutboxItem{ID: "item-ani-catalog-final", UserID: user.ID, Tracker: "anilist", MediaType: "anime",
			MediaItemID: "tvdb:999999", TargetMediaID: "anilist:137667", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: 13,
			CompletionCheckRequired: true, SeasonFullyWatched: false}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatal(err)
		}
		snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
		if err != nil || snapshot == nil || snapshot.After.Status != "COMPLETED" {
			t.Fatalf("expected completed snapshot, got %+v, %v", snapshot, err)
		}
		entries, _, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "anime", Search: "Lord of Mysteries"})
		if err != nil || len(entries) != 1 || entries[0].Status != "COMPLETED" {
			t.Fatalf("expected completed local entry, got %+v, %v", entries, err)
		}
	})

	t.Run("manual library correction changes status and progress", func(t *testing.T) {
		item := &model.OutboxItem{ID: "item-ani-manual-edit", UserID: user.ID, Tracker: "anilist", MediaType: "edit_anime",
			TargetMediaID: "anilist:137667", EpisodeNumber: 12}
		if err := db.SaveManualCorrection(ctx, item.ID, "manual-edit-group", "library-entry", "PAUSED", "CURRENT", 13); err != nil {
			t.Fatal(err)
		}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatal(err)
		}
		snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
		if err != nil || snapshot == nil || snapshot.After.Status != "PAUSED" || snapshot.After.Progress != 12 {
			t.Fatalf("unexpected AniList correction: %+v %v", snapshot, err)
		}
	})

	t.Run("Dispatch with user override and episode remapping", func(t *testing.T) {
		override := &model.OverrideRule{
			UserID:         user.ID,
			SourceProvider: "plex",
			SourceID:       "plex-key-101",
			TargetProvider: "anilist",
			TargetID:       "999",
			SrcStart:       1,
			SrcEnd:         12,
			TargetRange:    "13-24",
		}
		if err := db.CreateOverride(ctx, override); err != nil {
			t.Fatalf("failed to create override: %v", err)
		}

		item := &model.OutboxItem{
			ID:            "item-ani-override",
			UserID:        user.ID,
			Tracker:       "anilist",
			MediaItemID:   "plex:plex-key-101",
			SeriesTitle:   "Custom Title Plex",
			EpisodeNumber: 1, // Will be remapped to 13
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error with override: %v", err)
		}
		if item.EpisodeNumber != 13 {
			t.Fatalf("expected remapped episode 13, got %d", item.EpisodeNumber)
		}
	})

	t.Run("Dispatch with nil item or non-anilist tracker", func(t *testing.T) {
		if err := dispatcher.Dispatch(ctx, nil); err == nil {
			t.Error("expected error for nil item, got nil")
		}

		itemKitsu := &model.OutboxItem{
			ID:      "item-other",
			Tracker: "kitsu",
		}
		if err := dispatcher.Dispatch(ctx, itemKitsu); err != nil {
			t.Errorf("expected nil for other tracker, got %v", err)
		}
	})

	t.Run("uncovered regular episode continues from catalog count", func(t *testing.T) {
		dataDir := t.TempDir()
		mappingDir := filepath.Join(dataDir, "mappings")
		if err := os.MkdirAll(mappingDir, 0755); err != nil {
			t.Fatal(err)
		}
		data := `{"tvdb_show:470347:s1":{"anilist:202250":{"1-6":"1-6"},"mal:62922":{"1-6":"1-6"}}}`
		if err := os.WriteFile(filepath.Join(mappingDir, "mappings_anime.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		dispatcher.SetMappingsService(mappings.NewService(dataDir, nil))
		item := &model.OutboxItem{
			ID: "item-anilist-uncovered", UserID: user.ID, Tracker: "anilist", MediaType: "anime",
			MediaItemID: "tvdb:470347", TargetMediaID: "anilist:202250",
			SeriesTitle: "Kashita Maryoku wa Revo Barai de Kyousei Choushuu", SeasonNumber: 1, EpisodeNumber: 7,
		}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("expected episode 7 to sync, got %v", err)
		}
		reviews, err := db.GetReviews(ctx, user.ID)
		if err != nil || len(reviews) != 0 {
			t.Fatalf("unexpected AniList review for episode 7: reviews=%+v err=%v", reviews, err)
		}
		count, err := db.GetCatalogEpisodeCount(ctx, "anilist", "202250")
		if err != nil || count == nil || count.TotalEpisodes != 24 {
			t.Fatalf("AniList episode count was not cached: %+v, %v", count, err)
		}
	})

	t.Run("title absent from catalog creates review instead of retrying", func(t *testing.T) {
		item := &model.OutboxItem{
			ID: "item-ani-zero", UserID: user.ID, Tracker: "anilist", MediaType: "anime",
			MediaItemID: "tvdb:99887733", SeriesTitle: "ZeroResults AniList Audit",
			SeasonNumber: 1, EpisodeNumber: 1, IdempotencyKey: "zero-results-ani",
		}
		err := dispatcher.Dispatch(ctx, item)
		if !errors.Is(err, outbox.ErrNeedsReview) {
			t.Fatalf("expected ErrNeedsReview for empty search result, got %v", err)
		}
		reviews, err := db.GetReviews(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range reviews {
			found = found || (r.SourceID == "99887733" && r.TargetProvider == "anilist")
		}
		if !found {
			t.Fatalf("no unmatched-title review created on AniList: %+v", reviews)
		}
	})
}

func TestAniListDispatcher_RuleRepeatsFalseAndAdultHiddenReview(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901")
	var savedRepeat any
	hasSavedRepeat := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "Viewer") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Viewer": map[string]any{"id": 777, "name": "anilist_fan"}}})
			return
		}
		if strings.Contains(req.Query, "SaveMediaListEntry") {
			savedRepeat, hasSavedRepeat = req.Variables["repeat"]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"SaveMediaListEntry": map[string]any{
						"id":       501,
						"status":   "COMPLETED",
						"progress": 3,
						"repeat":   2,
					},
				},
			})
			return
		}
		if req.Variables["userId"] != nil && req.Variables["mediaId"] != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"MediaList": map[string]any{
						"id":       501,
						"status":   "REPEATING",
						"progress": 2,
						"repeat":   2,
					},
				},
			})
			return
		}
		if id, ok := req.Variables["id"].(float64); ok {
			if int(id) == 113417 {
				if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
					w.WriteHeader(http.StatusNotFound)
					_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": "Not Found.", "status": 404}}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"Media": map[string]any{
							"id": 113417, "episodes": 8, "status": "FINISHED", "type": "ANIME", "isAdult": true,
							"title": map[string]any{"romaji": "Adult Show"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"Media": map[string]any{
						"id": int(id), "episodes": 3, "status": "FINISHED", "type": "ANIME",
						"title": map[string]any{"romaji": "Repeat Show"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
	}))
	defer server.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	user := &model.User{
		ID:           "user-ani-repeat",
		Username:     "tester",
		PasswordHash: "hash",
		Role:         "admin",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	tok, err := crypto.Encrypt("valid-anilist-token", encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "anilist", AccessToken: tok, IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: user.ID, AutoComplete: true, AutoRewatch: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: false}); err != nil {
		t.Fatal(err)
	}
	mapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mapDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	mapPayload := `{"tvdb_show:81886:s1":{"anilist:51":{"1-3":"1-3"}},"tvdb_show:373728:s1":{"anilist:113417":{"1-8":"1-8"}}}`
	if err := os.WriteFile(filepath.Join(mapDir, "mappings", "anime_mapping.json"), []byte(mapPayload), 0600); err != nil {
		t.Fatal(err)
	}
	dispatcher := NewDispatcher(db, encKey, server.Client(), goanilist.WithBaseURL(server.URL))
	dispatcher.SetMappingsService(mappings.NewService(mapDir, nil))

	t.Run("rule_repeats false sends existing repeat on REPEATING to COMPLETED", func(t *testing.T) {
		item := &model.OutboxItem{
			ID: "item-keep-repeats", UserID: user.ID, Tracker: "anilist", MediaType: "anime",
			MediaItemID: "tvdb:81886", TargetMediaID: "anilist:51", SeriesTitle: "Repeat Show",
			SeasonNumber: 1, EpisodeNumber: 3,
		}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("dispatch failed: %v", err)
		}
		if !hasSavedRepeat || savedRepeat != float64(2) {
			t.Fatalf("expected explicit repeat=2 sent on REPEATING->COMPLETED when rule_repeats=false, got present=%t val=%#v", hasSavedRepeat, savedRepeat)
		}
	})

	t.Run("adult anime hidden by account returns ErrNeedsReview instead of retry loop", func(t *testing.T) {
		item := &model.OutboxItem{
			ID: "item-adult-hidden", UserID: user.ID, Tracker: "anilist", MediaType: "anime",
			MediaItemID: "tvdb:373728", TargetMediaID: "anilist:113417", SeriesTitle: "Adult Show",
			SeasonNumber: 1, EpisodeNumber: 1,
		}
		err := dispatcher.Dispatch(ctx, item)
		if !errors.Is(err, outbox.ErrNeedsReview) {
			t.Fatalf("expected outbox.ErrNeedsReview for hidden 18+ anime, got %v", err)
		}
	})
}
