package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

func TestLibraryEndpoints(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()

	// 1. Initial GET /api/v1/library should be empty
	t.Run("GET /api/v1/library empty", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/library", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		total := resp["total"].(float64)
		if int(total) != 0 {
			t.Fatalf("expected 0 items initially, got %v", total)
		}
	})

	// Pre-populate some entries
	year := 2023
	animeItem := &model.LibraryEntry{
		UserID:        user.ID,
		MediaType:     "anime",
		Title:         "Sousou no Frieren",
		Year:          &year,
		TotalEpisodes: 28,
		Progress:      12,
		Status:        "CURRENT",
	}
	_ = db.UpsertLibraryEntry(ctx, animeItem)

	showYear := 2011
	showItem := &model.LibraryEntry{
		UserID:        user.ID,
		MediaType:     "show",
		Title:         "Game of Thrones",
		Year:          &showYear,
		TotalEpisodes: 73,
		Progress:      73,
		Status:        "COMPLETED",
	}
	_ = db.UpsertLibraryEntry(ctx, showItem)

	mangaItem := &model.LibraryEntry{
		UserID:        user.ID,
		MediaType:     "manga",
		Title:         "Solo Leveling",
		TotalEpisodes: 200,
		Progress:      47,
		Status:        "CURRENT",
	}
	_ = db.UpsertLibraryEntry(ctx, mangaItem)

	// 2. Test GET /api/v1/library with type filter (anime) without mirror
	t.Run("GET /api/v1/library?type=anime without mirror", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/library?type=anime", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		total := int(resp["total"].(float64))
		if total != 1 {
			t.Errorf("expected 1 anime, got %d", total)
		}
	})

	// 3. Test GET /api/v1/library?type=anime with mirror=true
	t.Run("GET /api/v1/library?type=anime with mirror=true", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/library?type=anime&mirror=true", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		total := int(resp["total"].(float64))
		if total != 1 {
			t.Errorf("legacy mirror query must keep anime separate, got %d", total)
		}
	})

	// 4. Test GET /api/v1/library?type=reading
	t.Run("GET /api/v1/library?type=reading", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/library?type=reading", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		total := int(resp["total"].(float64))
		if total != 1 {
			t.Errorf("expected 1 reading item, got %d", total)
		}
	})

	// 5. Test GET /api/v1/library/stats
	t.Run("GET /api/v1/library/stats", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/library/stats", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var stats map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &stats)
		if int(stats["total_items"].(float64)) != 3 {
			t.Errorf("expected total_items 3, got %v", stats["total_items"])
		}
		if int(stats["total_anime"].(float64)) != 1 {
			t.Errorf("expected total_anime 1, got %v", stats["total_anime"])
		}
		if int(stats["total_shows"].(float64)) != 1 {
			t.Errorf("expected total_shows 1, got %v", stats["total_shows"])
		}
		if int(stats["total_reading"].(float64)) != 1 {
			t.Errorf("expected total_reading 1, got %v", stats["total_reading"])
		}
	})

	// 6. Test GET /api/v1/library/{id}
	t.Run("GET /api/v1/library/{id}", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/library/"+animeItem.ID, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var item map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &item)
		if item["title"] != "Sousou no Frieren" {
			t.Errorf("expected Frieren, got %v", item["title"])
		}
	})

	// 7. Test PUT /api/v1/library/{id} update progress
	t.Run("PUT /api/v1/library/{id}", func(t *testing.T) {
		newProg := 15
		body, _ := json.Marshal(map[string]any{
			"progress": newProg,
			"status":   "CURRENT",
		})
		req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+animeItem.ID, bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		item := resp["item"].(map[string]any)
		if int(item["progress"].(float64)) != 15 {
			t.Errorf("expected progress 15, got %v", item["progress"])
		}
	})

	// 8. Test DELETE /api/v1/library/{id}
	t.Run("DELETE /api/v1/library/{id}", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/library/"+mangaItem.ID, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	// 9. Test GET and POST /api/v1/integrations/sync-options with mirror_series_in_anime
	t.Run("Sync options mirror toggle", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"mirror_series_in_anime":      true,
			"auto_complete":               true,
			"cache_posters_on_disk":       true,
			"poster_cache_retention_days": 30,
			"scan_modes":                  []string{"poll", "periodic"},
			"poll_interval":               120,
			"scan_interval":               43200,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		getOptions := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/sync-options", nil)
		getOptions.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		optionsResponse := httptest.NewRecorder()
		server.ServeHTTP(optionsResponse, getOptions)
		var options map[string]any
		if err := json.Unmarshal(optionsResponse.Body.Bytes(), &options); err != nil {
			t.Fatalf("decode sync options: %v", err)
		}
		if optionsResponse.Code != http.StatusOK || options["cache_posters_on_disk"] != true || options["poster_cache_retention_days"] != float64(30) {
			t.Fatalf("poster cache settings were not returned: status=%d options=%v", optionsResponse.Code, options)
		}
		if modes, ok := options["scan_modes"].([]any); !ok || len(modes) != 2 || modes[0] != "poll" || modes[1] != "periodic" || options["poll_interval"] != float64(120) || options["scan_interval"] != float64(43200) {
			t.Fatalf("scan trigger settings were not persisted: status=%d options=%v", optionsResponse.Code, options)
		}

		integrationsReq := httptest.NewRequest(http.MethodGet, "/api/v1/integrations", nil)
		integrationsReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		integrationsResponse := httptest.NewRecorder()
		server.ServeHTTP(integrationsResponse, integrationsReq)
		var integrations map[string]any
		if err := json.Unmarshal(integrationsResponse.Body.Bytes(), &integrations); err != nil {
			t.Fatalf("decode integrations settings: %v", err)
		}
		syncSettings, _ := integrations["sync"].(map[string]any)
		if modes, ok := syncSettings["scan_modes"].([]any); !ok || len(modes) != 2 || modes[0] != "poll" || modes[1] != "periodic" || syncSettings["poll_interval"] != float64(120) || syncSettings["scan_interval"] != float64(43200) {
			t.Fatalf("settings reload did not return persisted scan triggers: %v", syncSettings)
		}

		// Legacy mirror flags must no longer mix series into anime.
		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/library?type=anime", nil)
		req2.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr2 := httptest.NewRecorder()
		server.ServeHTTP(rr2, req2)

		var resp map[string]any
		_ = json.Unmarshal(rr2.Body.Bytes(), &resp)
		if int(resp["total"].(float64)) != 1 {
			t.Errorf("expected anime only despite legacy mirror preference, got %v", resp["total"])
		}
	})
}

func TestLibraryEditQueuesExplicitTrackerCorrection(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	aniID, malID := 137667, 49818
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Lord of Mysteries",
		Progress: 13, TotalEpisodes: 13, Status: "CURRENT", AniListID: &aniID, MALID: &malID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"anilist", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: name + "-manual-test", UserID: user.ID, Tracker: name,
			AccessToken: "test-token", IsEnabled: true, SyncAnime: true}); err != nil {
			t.Fatal(err)
		}
	}
	body := bytes.NewBufferString(`{"progress":13,"status":"COMPLETED"}`)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, body)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("library edit: %d %s", rr.Code, rr.Body.String())
	}
	got, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil || got.Status != "COMPLETED" {
		t.Fatalf("local status: %+v %v", got, err)
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("tracker corrections: %+v %v", events, err)
	}
	for _, event := range events {
		if event.MediaType != "edit_anime" || event.EpisodeNumber != 13 || event.Status != "pending" {
			t.Fatalf("invalid correction: %+v", event)
		}
		status, err := db.GetManualCorrection(ctx, event.ID)
		if err != nil || status != "COMPLETED" {
			t.Fatalf("requested status: %q %v", status, err)
		}
	}
}

func TestLibraryShowFilterIncludesMoviesAndExcludesAnime(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	for _, entry := range []*model.LibraryEntry{
		{UserID: user.ID, MediaType: "movie", Title: "Dune: Part Three", Status: "PLANNING"},
		{UserID: user.ID, MediaType: "show", Title: "The Simpsons", Status: "PLANNING"},
		{UserID: user.ID, MediaType: "anime", Title: "Dandadan", Status: "PLANNING"},
	} {
		if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/library?type=show&status=PLANNING", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Total int                  `json:"total"`
		Items []model.LibraryEntry `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 2 {
		t.Fatalf("expected show+movie count=2, got %d (%+v)", resp.Total, resp.Items)
	}
	for _, it := range resp.Items {
		if it.MediaType == "anime" {
			t.Fatalf("anime entry leaked into show+movie filter: %+v", it)
		}
	}
}
