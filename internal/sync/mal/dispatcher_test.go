package mal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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
	gomal "github.com/dango-service/go-myanimelist"
)

func TestMALDispatcher_Dispatch(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901") // 32 bytes

	// Mock MyAnimeList REST API v2 Server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-mal-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}

		w.Header().Set("Content-Type", "application/json")

		// 1. Anime search: GET /anime?q=...
		if r.Method == http.MethodGet && r.URL.Path == "/anime" {
			query := r.URL.Query().Get("q")
			if strings.Contains(strings.ToLower(query), "zeroresults") {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": []interface{}{}})
				return
			}
			title := query
			if strings.Contains(strings.ToLower(query), "mismatch") {
				title = "Completely Different Hentai Title"
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": []map[string]interface{}{
					{
						"node": map[string]interface{}{
							"id":    5114,
							"title": title,
						},
					},
				},
			})
			return
		}

		// 2. Anime details: GET /anime/{id}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/anime/") && !strings.HasSuffix(r.URL.Path, "/my_list_status") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":           5114,
				"title":        "Fullmetal Alchemist: Brotherhood",
				"num_episodes": 64,
				"status":       "finished_airing",
			})
			return
		}

		// 3. Update status: PUT or PATCH /anime/{id}/my_list_status
		if (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.HasSuffix(r.URL.Path, "/my_list_status") {
			_ = r.ParseForm()
			status := r.Form.Get("status")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status":               status,
				"score":                0,
				"num_episodes_watched": func() int {
					if val := r.Form.Get("num_watched_episodes"); val != "" {
						if parsed, err := strconv.Atoi(val); err == nil {
							return parsed
						}
					}
					return 64
				}(),
				"is_rewatching":        false,
				"updated_at":           time.Now().Format(time.RFC3339),
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer server.Close()

	// Initialize test SQLite DB
	dbPath := filepath.Join(t.TempDir(), "dango_mal_test.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()

	// Seed user
	user := &model.User{
		ID:           "user-mal-1",
		Username:     "mal_user",
		PasswordHash: "secret",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Seed encrypted tracker auth
	encToken, err := crypto.Encrypt("valid-mal-token", encKey)
	if err != nil {
		t.Fatalf("crypto.Encrypt: %v", err)
	}
	auth := &model.TrackerAuth{
		UserID:      user.ID,
		Tracker:     "myanimelist",
		AccessToken: encToken,
		IsEnabled:   true,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatalf("UpsertTrackerAuth: %v", err)
	}

	dispatcher := NewDispatcher(db, encKey, server.Client(), gomal.WithBaseURL(server.URL))

	t.Run("Dispatch with direct MAL ID", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-mal-1",
			UserID:        user.ID,
			Tracker:       "myanimelist",
			MediaItemID:   "mal:5114",
			SeriesTitle:   "Fullmetal Alchemist: Brotherhood",
			EpisodeNumber: 64, // Completion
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
		if err := os.WriteFile(filepath.Join(dataDir, "mappings", "mappings_anime.json"), []byte(`{"tvdb_show:999999:s1":{"mal:5114":{"1-64":"1-64"}}}`), 0600); err != nil {
			t.Fatal(err)
		}
		dispatcher.SetMappingsService(mappings.NewService(dataDir, nil))
		item := &model.OutboxItem{ID: "item-mal-catalog-final", UserID: user.ID, Tracker: "myanimelist", MediaType: "anime",
			MediaItemID: "tvdb:999999", TargetMediaID: "mal:5114", SeriesTitle: "Fullmetal Alchemist: Brotherhood", SeasonNumber: 1, EpisodeNumber: 64,
			CompletionCheckRequired: true, SeasonFullyWatched: false}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatal(err)
		}
		snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
		if err != nil || snapshot == nil || snapshot.After.Status != "completed" {
			t.Fatalf("expected completed snapshot, got %+v, %v", snapshot, err)
		}
	})

	t.Run("manual library correction changes status and progress", func(t *testing.T) {
		item := &model.OutboxItem{ID: "item-mal-manual-edit", UserID: user.ID, Tracker: "myanimelist", MediaType: "edit_anime",
			TargetMediaID: "mal:5114", EpisodeNumber: 12}
		if err := db.SaveManualCorrection(ctx, item.ID, "manual-edit-group", "library-entry", "PAUSED", "CURRENT", 13); err != nil {
			t.Fatal(err)
		}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatal(err)
		}
		snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
		if err != nil || snapshot == nil || snapshot.After.Status != "on_hold" || snapshot.After.Progress != 12 {
			t.Fatalf("unexpected MAL correction: %+v %v", snapshot, err)
		}
	})

	t.Run("Dispatch with title search fallback", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-mal-2",
			UserID:        user.ID,
			Tracker:       "myanimelist",
			MediaItemID:   "anidb:9999",
			SeriesTitle:   "Fullmetal Alchemist: Brotherhood",
			EpisodeNumber: 10,
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("Dispatch rejects mismatched titles", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-mal-mismatch",
			UserID:        user.ID,
			Tracker:       "myanimelist",
			SeriesTitle:   "Mismatch Random Title",
			EpisodeNumber: 5,
		}

		err := dispatcher.Dispatch(ctx, item)
		if err == nil {
			t.Fatal("expected dispatch error for mismatched title search, got nil")
		}
	})

	t.Run("title absent from catalog creates review instead of retrying", func(t *testing.T) {
		item := &model.OutboxItem{
			ID: "item-mal-zero", UserID: user.ID, Tracker: "myanimelist",
			SeriesTitle: "ZeroResults Audit Title", EpisodeNumber: 2, IdempotencyKey: "zero-results",
		}
		err := dispatcher.Dispatch(ctx, item)
		if !errors.Is(err, outbox.ErrNeedsReview) {
			t.Fatalf("expected review for zero catalog results, got %v", err)
		}
		reviews, err := db.GetReviews(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range reviews {
			found = found || (r.SeriesTitle == "ZeroResults Audit Title" && r.TargetProvider == "mal")
		}
		if !found {
			t.Fatalf("no unmatched-title review created: %+v", reviews)
		}
	})

	t.Run("Dispatch with nil item or non-mal tracker", func(t *testing.T) {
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
			ID: "item-mal-uncovered", UserID: user.ID, Tracker: "myanimelist", MediaType: "anime",
			MediaItemID: "tvdb:470347", TargetMediaID: "mal:62922",
			SeriesTitle: "Kashita Maryoku wa Revo Barai de Kyousei Choushuu", SeasonNumber: 1, EpisodeNumber: 7,
		}
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("expected episode 7 to sync, got %v", err)
		}
		reviews, err := db.GetReviews(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, review := range reviews {
			if review.SourceID == "470347" && review.Episode == 7 {
				t.Fatalf("unexpected review for episode 7: %+v", review)
			}
		}
		count, err := db.GetCatalogEpisodeCount(ctx, "mal", "62922")
		if err != nil || count == nil || count.TotalEpisodes != 64 {
			t.Fatalf("MAL episode count was not cached: %+v, %v", count, err)
		}
	})
}

func TestMALDispatcher_OpenClientSerializesConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "mal-refresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	encKey := []byte("01234567890123456789012345678901")
	user := &model.User{ID: "mal-refresh-u", Username: "malrefresh", PasswordHash: "x"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	expiredAt := time.Now().Add(-time.Hour)
	encAccess, _ := crypto.Encrypt("expired-access", encKey)
	encRefresh, _ := crypto.Encrypt("old-refresh", encKey)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID:           "mal-auth",
		UserID:       user.ID,
		Tracker:      "myanimelist",
		AccessToken:  encAccess,
		RefreshToken: encRefresh,
		ClientID:     "mal-client",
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
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token_type":"Bearer","expires_in":3600,"access_token":"fresh-mal-access","refresh_token":"fresh-mal-refresh"}`))
	}))
	defer oauthSrv.Close()

	dispatcher := NewDispatcher(db, encKey, oauthSrv.Client(), gomal.WithTokenURL(oauthSrv.URL+"/oauth2/token"))
	binding := contracts.AccountBinding{
		AccountID:    "mal-auth",
		UserID:       user.ID,
		Provider:     "mal",
		Enabled:      true,
		AccessToken:  "expired-access",
		RefreshToken: "old-refresh",
		ClientID:     "mal-client",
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
