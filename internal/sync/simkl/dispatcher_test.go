package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestSimklDispatcher_Dispatch(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901") // 32 bytes
	var lastHistoryInput gosimkl.HistoryInput
	watched := make(map[int]map[int]bool)
	addEpisodes := func(entry *gosimkl.SyncItem) {
		id := entry.IDs.PrimaryID()
		if watched[id] == nil {
			watched[id] = make(map[int]bool)
		}
		for _, episode := range entry.Episodes {
			watched[id][episode.Number] = true
		}
	}

	// Mock Simkl API Server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-simkl-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sync/all-items/") {
			entries := []any{}
			for id, episodes := range watched {
				rows := []any{}
				for number := range episodes {
					rows = append(rows, map[string]int{"number": number})
				}
				entries = append(entries, map[string]any{"show": map[string]any{"ids": map[string]int{"simkl": id}}, "status": "watching", "watched_episodes_count": len(rows), "seasons": []any{map[string]any{"number": 1, "episodes": rows}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"anime": entries, "shows": []any{}, "movies": []any{}})
			return
		}

		// 1. Add history: POST /sync/history
		if r.Method == http.MethodPost && r.URL.Path == "/sync/history" {
			var input gosimkl.HistoryInput
			_ = json.NewDecoder(r.Body).Decode(&input)
			lastHistoryInput = input
			if len(input.Shows) > 0 && input.Shows[0].IDs.MAL == "fail-me" {
				// Simulate failure to test fallback
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "internal error"})
				return
			}
			if len(input.Anime) > 0 && len(input.Anime[0].Episodes) > 0 && input.Anime[0].Episodes[0].Number == 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "simulate history conflict"})
				return
			}
			w.WriteHeader(http.StatusOK)
			for _, entry := range input.Anime {
				addEpisodes(entry)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"added": map[string]int{
					"episodes": 1,
				},
			})
			return
		}

		// 2. Search anime: GET /search/anime
		if r.Method == http.MethodGet && (r.URL.Path == "/search/anime" || r.URL.Path == "/search/tv") {
			query := r.URL.Query().Get("q")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{
					"title": query,
					"type":  "anime",
					"year":  2006,
					"ids": map[string]interface{}{
						"simkl": 44444,
						"mal":   "1535",
					},
				},
			})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/search/id" && r.URL.Query().Get("anilist") == "8888" {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"title": "Death Note", "type": "anime", "ids": map[string]interface{}{"simkl": 55555, "anilist": "8888"}},
			})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/search/id" && r.URL.Query().Get("mal") == "53913" {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"title": "Tensei Shitara Ken Deshita II", "type": "anime", "year": 2026, "ids": map[string]interface{}{"simkl": 2086926, "mal": "53913"}},
			})
			return
		}

		// 3. Scrobble stop fallback: POST /scrobble/stop
		if r.Method == http.MethodPost && r.URL.Path == "/scrobble/stop" {
			var input gosimkl.ScrobbleInput
			_ = json.NewDecoder(r.Body).Decode(&input)
			if input.Anime != nil {
				input.Anime.Episodes = []gosimkl.SyncEpisode{*input.Episode}
				addEpisodes(input.Anime)
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"action":   "stop",
				"progress": 100.0,
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer server.Close()

	// Initialize test SQLite DB
	dbPath := filepath.Join(t.TempDir(), "dango_simkl_test.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()
	dataDir := filepath.Dir(dbPath)
	mappingsDir := filepath.Join(dataDir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0755); err != nil {
		t.Fatalf("create mapping fixture directory: %v", err)
	}
	mappingData := `{"tvdb_show:1535:s1":{"simkl:44444":{"1-12":"1-12"}},"tvdb_show:9999:s1":{"anilist:8888":{"1-24":"1-24"}},"tvdb_show:410378:s2":{"anilist:159042":{"1-12":"1-12"},"mal:53913":{"1-12":"1-12"}}}`
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(mappingData), 0600); err != nil {
		t.Fatalf("write mapping fixture: %v", err)
	}

	ctx := context.Background()

	// Seed user
	user := &model.User{
		ID:           "user-simkl-1",
		Username:     "simkl_fan",
		PasswordHash: "secret",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Seed encrypted tracker auth
	encToken, err := crypto.Encrypt("valid-simkl-token", encKey)
	if err != nil {
		t.Fatalf("crypto.Encrypt: %v", err)
	}
	auth := &model.TrackerAuth{
		UserID:      user.ID,
		Tracker:     "simkl",
		AccessToken: encToken,
		ClientID:    "test-simkl-client-id",
		IsEnabled:   true,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatalf("UpsertTrackerAuth: %v", err)
	}

	dispatcher := NewDispatcher(db, encKey, server.Client(), gosimkl.WithBaseURL(server.URL))
	dispatcher.SetMappingsService(mappings.NewService(dataDir, nil))

	t.Run("resolve by AniList ID when Simkl has no community ID mapping", func(t *testing.T) {
		client := gosimkl.NewClient("test-simkl-client-id", gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL), gosimkl.WithToken("valid-simkl-token"))
		item := &model.OutboxItem{
			ID: "item-simkl-anilist-id", UserID: user.ID, Tracker: "simkl", MediaType: "anime",
			MediaItemID: "tvdb:9999", TargetMediaID: "anilist:8888", SeriesTitle: "Death Note",
			SeasonNumber: 1, EpisodeNumber: 3,
		}
		ids, err := dispatcher.resolveMediaIDs(ctx, client, item)
		if err != nil {
			t.Fatalf("resolveMediaIDs returned error: %v", err)
		}
		if ids.PrimaryID() != 55555 {
			t.Fatalf("Simkl ID = %d, want 55555", ids.PrimaryID())
		}
	})

	t.Run("Dispatch with direct MAL external ID", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-simkl-1",
			UserID:        user.ID,
			Tracker:       "simkl",
			MediaType:     "anime",
			MediaItemID:   "tvdb:1535",
			SeriesTitle:   "Death Note",
			SeasonNumber:  1,
			EpisodeNumber: 1,
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("Dispatch with title search and scrobble fallback", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-simkl-2",
			UserID:        user.ID,
			Tracker:       "simkl",
			MediaType:     "anime",
			MediaItemID:   "tvdb:9999",
			SeriesTitle:   "Death Note",
			SeasonNumber:  1,
			EpisodeNumber: 2,
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("resolve MAL sequel mapping and keep Simkl anime numbering flat", func(t *testing.T) {
		item := &model.OutboxItem{
			ID: "item-simkl-tensei", UserID: user.ID, Tracker: "simkl", MediaType: "anime",
			MediaItemID: "tvdb:410378", SeriesTitle: "Tensei Shitara Ken Deshita",
			SeasonNumber: 2, EpisodeNumber: 6,
		}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("Dispatch returned error: %v", err)
		}
		if item.TargetMediaID != "simkl:2086926" {
			t.Fatalf("target ID = %q, want simkl:2086926", item.TargetMediaID)
		}
		if len(lastHistoryInput.Anime) != 1 || len(lastHistoryInput.Anime[0].Episodes) != 1 {
			t.Fatalf("unexpected Simkl anime history payload: %+v", lastHistoryInput.Anime)
		}
		if episode := lastHistoryInput.Anime[0].Episodes[0]; episode.Number != 6 || episode.Season != 0 {
			t.Fatalf("default-disabled payload episode = %+v, want flat episode 6 with no season", episode)
		}

		settings, err := db.GetSyncSettings(ctx, user.ID)
		if err != nil {
			t.Fatalf("load default settings: %v", err)
		}
		if settings.BackfillPreviousEpisodes {
			t.Fatal("backfill must default to disabled")
		}
		settings.BackfillPreviousEpisodes = true
		if err := db.UpsertSyncSettings(ctx, settings); err != nil {
			t.Fatalf("enable backfill: %v", err)
		}

		item.ID = "item-simkl-tensei-backfill"
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("backfilled Dispatch returned error: %v", err)
		}
		episodes := lastHistoryInput.Anime[0].Episodes
		if len(episodes) != 5 {
			t.Fatalf("backfilled episode count = %d, want 5 missing episodes (6 was already watched)", len(episodes))
		}
		for i, episode := range episodes {
			if episode.Number != i+1 || episode.Season != 0 {
				t.Fatalf("backfilled episode[%d] = %+v, want flat episode %d", i, episode, i+1)
			}
		}
	})

	t.Run("unmapped anime resolves candidate ID before episode review", func(t *testing.T) {
		client := gosimkl.NewClient("test-simkl-client-id", gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL), gosimkl.WithToken("valid-simkl-token"))
		item := &model.OutboxItem{
			ID: "item-simkl-review-candidate", UserID: user.ID, Tracker: "simkl", MediaType: "anime",
			MediaItemID: "tvdb:7000", SeriesTitle: "Unmapped Anime", Year: 0,
			SeasonNumber: 2, EpisodeNumber: 6,
		}
		_, err := dispatcher.resolveMediaIDs(ctx, client, item)
		if !errors.Is(err, outbox.ErrNeedsReview) {
			t.Fatalf("resolveMediaIDs error = %v, want episode mapping review", err)
		}
		reviews, err := db.GetReviews(ctx, user.ID)
		if err != nil {
			t.Fatalf("load reviews: %v", err)
		}
		for _, review := range reviews {
			if review.SeriesTitle == item.SeriesTitle && review.TargetProvider == "simkl" {
				if review.TargetID != "44444" || review.CandidateTargetID != "44444" {
					t.Fatalf("candidate Simkl ID was not carried into review: %+v", review)
				}
				return
			}
		}
		t.Fatal("expected an episode mapping review with a resolved Simkl ID")
	})

	t.Run("Dispatch with nil item or non-simkl tracker", func(t *testing.T) {
		if err := dispatcher.Dispatch(ctx, nil); err == nil {
			t.Error("expected error for nil item, got nil")
		}

		itemOther := &model.OutboxItem{
			ID:      "item-other",
			Tracker: "trakt",
		}
		if err := dispatcher.Dispatch(ctx, itemOther); err != nil {
			t.Errorf("expected nil for other tracker, got %v", err)
		}
	})
}

func TestSimklDispatcher_OpenClientSerializesConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "simkl-refresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	encKey := []byte("01234567890123456789012345678901")
	user := &model.User{ID: "simkl-refresh-u", Username: "simklrefresh", PasswordHash: "x"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	expiredAt := time.Now().Add(-time.Hour)
	encAccess, _ := crypto.Encrypt("expired-access", encKey)
	encRefresh, _ := crypto.Encrypt("old-refresh", encKey)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID:           "simkl-auth",
		UserID:       user.ID,
		Tracker:      "simkl",
		AccessToken:  encAccess,
		RefreshToken: encRefresh,
		ClientID:     "simkl-client",
		ExpiresAt:    &expiredAt,
		IsEnabled:    true,
	}); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refreshCalls.Add(1)
		time.Sleep(25 * time.Millisecond)
		if n > 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-simkl-access","refresh_token":"fresh-simkl-refresh","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	dispatcher := NewDispatcher(db, encKey, oauthSrv.Client(), gosimkl.WithBaseURL(oauthSrv.URL))
	binding := contracts.AccountBinding{
		AccountID:    "simkl-auth",
		UserID:       user.ID,
		Provider:     "simkl",
		Enabled:      true,
		AccessToken:  "expired-access",
		RefreshToken: "old-refresh",
		ClientID:     "simkl-client",
		TokenExpiry:  &expiredAt,
	}

	const callers = 5
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dispatcher.OpenClient(ctx, binding)
			if err == nil && c == nil {
				err = errors.New("nil client returned")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent OpenClient failed: %v", err)
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth refresh request, got %d", got)
	}
}
