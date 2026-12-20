package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

type mockSyncDispatcher struct{}

func (m *mockSyncDispatcher) Dispatch(_ context.Context, _ *model.OutboxItem) error {
	return nil
}

func TestSyncControlHandlers(t *testing.T) {
	server, db, _, sessionToken := setupTestServer(t)
	defer db.Close()

	// Initialize and connect mock engine to server
	repo := outbox.NewRepository(db.SQLDB())
	engine := outbox.NewEngine(repo, &mockSyncDispatcher{})
	server.SetOutboxEngine(engine)

	t.Run("Pause and Resume Flow", func(t *testing.T) {
		// 1. Initial status: sync_paused = false
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var statusResp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &statusResp)
		if statusResp["sync_paused"] != false {
			t.Errorf("expected sync_paused = false, got %v", statusResp["sync_paused"])
		}

		// 2. Pause: POST /api/v1/sync/pause
		req = httptest.NewRequest(http.MethodPost, "/api/v1/sync/pause", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on pause, got %d: %s", rr.Code, rr.Body.String())
		}
		var pauseResp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &pauseResp)
		if pauseResp["sync_paused"] != true {
			t.Errorf("expected response sync_paused = true, got %v", pauseResp["sync_paused"])
		}
		if !engine.IsPaused() {
			t.Errorf("expected engine.IsPaused() = true")
		}

		// Verify status now returns sync_paused = true
		req = httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		_ = json.Unmarshal(rr.Body.Bytes(), &statusResp)
		if statusResp["sync_paused"] != true {
			t.Errorf("expected status sync_paused = true, got %v", statusResp["sync_paused"])
		}

		// 3. Resume: POST /api/v1/sync/resume
		req = httptest.NewRequest(http.MethodPost, "/api/v1/sync/resume", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on resume, got %d: %s", rr.Code, rr.Body.String())
		}
		var resumeResp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resumeResp)
		if resumeResp["sync_paused"] != false {
			t.Errorf("expected response sync_paused = false, got %v", resumeResp["sync_paused"])
		}
		if engine.IsPaused() {
			t.Errorf("expected engine.IsPaused() = false")
		}
	})

	t.Run("Dry Run Toggle", func(t *testing.T) {
		body, _ := json.Marshal(map[string]bool{"enabled": true})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/dry-run", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var dryRunResp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &dryRunResp)
		if dryRunResp["dry_run"] != true {
			t.Errorf("expected dry_run = true, got %v", dryRunResp["dry_run"])
		}
		if !engine.IsDryRun() {
			t.Errorf("expected engine.IsDryRun() = true")
		}

		// Disable dry-run
		body, _ = json.Marshal(map[string]bool{"enabled": false})
		req = httptest.NewRequest(http.MethodPost, "/api/v1/sync/dry-run", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		if engine.IsDryRun() {
			t.Errorf("expected engine.IsDryRun() = false")
		}
	})

	t.Run("Reinitialize, Scans, and Rebuild", func(t *testing.T) {
		// Reinitialize
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/reinitialize", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on reinitialize, got %d: %s", rr.Code, rr.Body.String())
		}

		// Full-scan
		req = httptest.NewRequest(http.MethodPost, "/api/v1/sync/full-scan", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected unconfigured full-scan to return 409, got %d: %s", rr.Code, rr.Body.String())
		}

		// Poll-scan
		req = httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected unconfigured poll-scan to return 409, got %d: %s", rr.Code, rr.Body.String())
		}

		// Mappings rebuild
		req = httptest.NewRequest(http.MethodPost, "/api/v1/mappings/rebuild", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on mappings rebuild, got %d: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestFullScan_PreservesEpisodeProgressObservations(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	activeSession := false

	// Mock Plex Media Server with 3 watch history records of the same show (ep 1, 2, 3)
	mockPlex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer": {"size": 1, "Directory": [{"key": "1", "type": "show", "title": "Anime"}]}}`))
		case "/status/sessions/history/all":
			if r.URL.Query().Get("viewedAt>=") != "" {
				_, _ = w.Write([]byte(fmt.Sprintf(`{"MediaContainer":{"size":1,"Metadata":[{"ratingKey":"103","type":"episode","title":"Episode 3","viewedAt":%d,"userName":"testuser"}]}}`, time.Now().Unix())))
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer": {"size": 3, "Metadata": [
				{"ratingKey": "101", "type": "episode", "title": "Episode 1", "viewedAt": 1000, "userName": "testuser"},
				{"ratingKey": "102", "type": "episode", "title": "Episode 2", "viewedAt": 2000, "userName": "testuser"},
				{"ratingKey": "103", "type": "episode", "title": "Episode 3", "viewedAt": 3000, "userName": "testuser"}
			]}}`))
		case "/status/sessions":
			if activeSession {
				_, _ = w.Write([]byte(`{"MediaContainer":{"size":1,"Metadata":[{"ratingKey":"103","type":"episode","title":"Episode 3","parentIndex":1,"index":3,"grandparentTitle":"World Is Dancing","grandparentRatingKey":"200","librarySectionTitle":"Anime","librarySectionID":"1","User":{"title":"testuser"},"Player":{"state":"playing"}}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"size":0}}`))
		case "/library/metadata/101":
			_, _ = w.Write([]byte(`{"MediaContainer": {"Metadata": [{"ratingKey": "101", "type": "episode", "title": "Ep 1", "parentIndex": 1, "index": 1, "grandparentTitle": "World Is Dancing", "grandparentRatingKey": "200", "librarySectionTitle": "Anime", "librarySectionID": "1"}]}}`))
		case "/library/metadata/102":
			_, _ = w.Write([]byte(`{"MediaContainer": {"Metadata": [{"ratingKey": "102", "type": "episode", "title": "Ep 2", "parentIndex": 1, "index": 2, "grandparentTitle": "World Is Dancing", "grandparentRatingKey": "200", "librarySectionTitle": "Anime", "librarySectionID": "1"}]}}`))
		case "/library/metadata/103":
			_, _ = w.Write([]byte(`{"MediaContainer": {"Metadata": [{"ratingKey": "103", "type": "episode", "title": "Ep 3", "parentIndex": 1, "index": 3, "grandparentTitle": "World Is Dancing", "grandparentRatingKey": "200", "librarySectionTitle": "Anime", "librarySectionID": "1"}]}}`))
		case "/library/metadata/200":
			_, _ = w.Write([]byte(`{"MediaContainer": {"Metadata": [{"ratingKey": "200", "type": "show", "title": "World Is Dancing", "Guid": [{"id": "tvdb://80646"}], "Collection": [{"tag": "Ignored"}]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockPlex.Close()

	// Configure mock outbox engine
	repo := outbox.NewRepository(db.SQLDB())
	engine := outbox.NewEngine(repo, &mockSyncDispatcher{})
	server.SetOutboxEngine(engine)

	// Save active Plex connection in DB
	encToken, _ := crypto.Encrypt("fake-plex-token", server.encKey)
	_ = db.UpsertConnection(context.Background(), &model.MediaConnection{
		ID:             "conn-scan-1",
		UserID:         user.ID,
		ServerType:     "plex",
		ServerName:     "TestPlex",
		ServerURL:      mockPlex.URL,
		ServerToken:    encToken,
		RemoteUsername: "testuser",
		AllowedLibs:    `["1"]`,
		IsActive:       true,
	})

	// Configure an enabled tracker (e.g. MyAnimeList)
	_ = db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{
		ID:        "auth-mal-1",
		UserID:    user.ID,
		Tracker:   "myanimelist",
		IsEnabled: true,
		SyncAnime: true,
	})
	mappingsDir := filepath.Join(server.cfg.DataDir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0755); err != nil {
		t.Fatalf("create mapping fixture directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(`{"tvdb_show:80646:s1":{"mal:12345":{"1-12":"11-22"}}}`), 0600); err != nil {
		t.Fatalf("write mapping fixture: %v", err)
	}
	server.SetMappingsService(mappings.NewService(server.cfg.DataDir, nil))
	if err := db.SaveSyncRules(context.Background(), user.ID, &model.SyncRules{ExcludedCollections: []string{"Ignored"}}); err != nil {
		t.Fatalf("configure excluded Plex collection: %v", err)
	}

	// The full scan must apply the same ignore collection to history records,
	// even when the marker exists on the show rather than each episode.
	ignoredReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/full-scan", nil)
	ignoredReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	ignoredResp := httptest.NewRecorder()
	server.ServeHTTP(ignoredResp, ignoredReq)
	if ignoredResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on excluded full-scan, got %d: %s", ignoredResp.Code, ignoredResp.Body.String())
	}
	ignoredItems, err := repo.FetchPending(context.Background(), 10)
	if err != nil {
		t.Fatalf("FetchPending after excluded scan: %v", err)
	}
	if len(ignoredItems) != 0 {
		t.Fatalf("expected ignored collection to enqueue no tasks, got %d", len(ignoredItems))
	}
	if err := db.SaveSyncRules(context.Background(), user.ID, &model.SyncRules{}); err != nil {
		t.Fatalf("clear excluded Plex collection: %v", err)
	}

	// Run full-scan
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/full-scan", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on full-scan, got %d: %s", rr.Code, rr.Body.String())
	}

	// Keep source episodes so native catalog episode 1 and its watched date
	// remain available when this Plex season spans multiple tracker entries.
	items, err := repo.FetchPending(context.Background(), 10)
	if err != nil {
		t.Fatalf("FetchPending: %v", err)
	}

	if len(items) != 3 {
		t.Fatalf("expected all 3 playback occurrences, got %d", len(items))
	}

	for index, item := range items {
		if item.EpisodeNumber != index+1 || item.TargetMediaID != "mal:12345" {
			t.Fatalf("expected one-time mapping of source episode %d to mal:12345, got %+v", index+1, item)
		}
	}

	if items[0].SeriesTitle != "World Is Dancing" {
		t.Fatalf("expected series title 'World Is Dancing', got %q", items[0].SeriesTitle)
	}

	// Library must remain empty before a tracker confirms the pending outbox tasks.
	entries, _, err := db.GetLibraryEntries(context.Background(), database.LibraryFilter{UserID: user.ID})
	if err != nil {
		t.Fatalf("GetLibraryEntries: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 optimistic library entries before tracker confirmation, got %d", len(entries))
	}

	// Poll Scan must fall back to Plex's last-five-minute history when the
	// just-finished episode has already disappeared from active sessions.
	pollReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
	pollReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	pollResp := httptest.NewRecorder()
	server.ServeHTTP(pollResp, pollReq)
	if pollResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on recent-history poll, got %d: %s", pollResp.Code, pollResp.Body.String())
	}
	var pollResult map[string]any
	if err := json.Unmarshal(pollResp.Body.Bytes(), &pollResult); err != nil {
		t.Fatalf("decode poll result: %v", err)
	}
	if pollResult["scan_mode"] != "recent_history" || pollResult["history_items"] != float64(1) {
		t.Fatalf("poll scan did not use recent Plex history: %v", pollResult)
	}
	activeSession = true
	activeReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
	activeReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	activeResp := httptest.NewRecorder()
	server.ServeHTTP(activeResp, activeReq)
	if activeResp.Code != http.StatusOK {
		t.Fatalf("poll scan with active playback returned %d: %s", activeResp.Code, activeResp.Body.String())
	}
	var activeResult map[string]any
	if err := json.Unmarshal(activeResp.Body.Bytes(), &activeResult); err != nil {
		t.Fatal(err)
	}
	if activeResult["active_sessions"] != float64(1) || activeResult["scan_mode"] != "recent_history" || activeResult["history_items"] != float64(1) {
		t.Fatalf("active playback prevented recent-history scan: %v", activeResult)
	}
}
