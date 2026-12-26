package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func configureReaderTestTracker(t *testing.T, db *database.DB, userID, tracker string, anime, manga bool) {
	t.Helper()
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{
		ID: "reader-test-" + tracker + "-" + userID, UserID: userID, Tracker: tracker,
		AccessToken: "fixture-access-token", ClientID: "fixture-client-id",
		IsEnabled: true, SyncAnime: anime, SyncManga: manga,
	}); err != nil {
		t.Fatalf("configure %s tracker fixture: %v", tracker, err)
	}
}

func TestUserAPITokensAndScrobble(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()
	configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
	configureReaderTestTracker(t, db, user.ID, "myanimelist", true, true)

	// 1. Initial GET /api/v1/user/tokens -> empty list
	t.Run("GET /api/v1/user/tokens initially empty", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/user/tokens", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		tokens, ok := resp["tokens"].([]any)
		if !ok || len(tokens) != 0 {
			t.Fatalf("expected empty tokens slice, got %v", resp["tokens"])
		}
	})

	// 2. Create Token: POST /api/v1/user/tokens
	var rawAPIToken string
	var tokenHash string
	t.Run("POST /api/v1/user/tokens creates token", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"name": "Mihon Reader Token",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)

		rawAPIToken = resp["token"].(string)
		tokenHash = resp["token_hash"].(string)

		if rawAPIToken == "" || tokenHash == "" {
			t.Fatalf("token or token_hash is empty: %v", resp)
		}
		if resp["name"] != "Mihon Reader Token" {
			t.Fatalf("expected token name 'Mihon Reader Token', got %v", resp["name"])
		}
	})

	// 3. GET /api/v1/user/tokens has 1 token
	t.Run("GET /api/v1/user/tokens lists created token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/user/tokens", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		tokens, ok := resp["tokens"].([]any)
		if !ok || len(tokens) != 1 {
			t.Fatalf("expected 1 token, got %v", resp["tokens"])
		}
	})

	// 4. Scrobble with Bearer <rawAPIToken>
	t.Run("POST /api/v1/scrobble with Bearer token", func(t *testing.T) {
		scrobbleBody, _ := json.Marshal(map[string]any{
			"title":       "Sousou no Frieren",
			"media_type":  "anime",
			"episode":     12,
			"season":      1,
			"identifiers": map[string]any{"anilist_id": 154587},
			"trackers":    []string{"anilist"},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(scrobbleBody))
		req.Header.Set("Authorization", "Bearer "+rawAPIToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202 Accepted, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if resp["status"] != "queued" {
			t.Fatalf("expected status 'queued', got %v", resp["status"])
		}
		if int(resp["queued_tasks"].(float64)) != 1 {
			t.Fatalf("expected 1 queued task, got %v", resp["queued_tasks"])
		}

		// Verify outbox tasks
		items, err := server.outboxRepo.FetchPending(ctx, 10)
		if err != nil {
			t.Fatalf("failed to fetch outbox tasks: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("expected 1 pending outbox task in db, got %d", len(items))
		}
		if items[0].UserID != user.ID {
			t.Fatalf("expected outbox item user_id %s, got %s", user.ID, items[0].UserID)
		}
	})

	t.Run("does not queue to a requested tracker that is disabled for this media type", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"title": "Sousou no Frieren", "media_type": "anime", "episode": 3,
			"identifiers": map[string]any{"anilist_id": 154587},
			"trackers":    []string{"kitsu"},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rawAPIToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 for disabled anime tracker, got %d: %s", rr.Code, rr.Body.String())
		}
		items, err := server.outboxRepo.FetchPending(ctx, 10)
		if err != nil {
			t.Fatalf("fetch outbox: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("disabled tracker request added an outbox row: %d rows", len(items))
		}
	})

	t.Run("rejects fractional reading and video coordinates", func(t *testing.T) {
		for _, tc := range []struct {
			path    string
			payload map[string]any
		}{
			{path: "/api/v1/scrobble/reading", payload: map[string]any{"title": "Test Manga", "media_type": "manga", "chapter": 27.05}},
			{path: "/api/v1/webhook/reading", payload: map[string]any{"title": "Test Manga", "media_type": "manga", "chapter": 27.05, "episode": 28}},
			{path: "/api/v1/scrobble", payload: map[string]any{"title": "Test Anime", "media_type": "anime", "episode": 27.05}},
			{path: "/api/v1/scrobble", payload: map[string]any{"title": "Test Anime", "media_type": "anime", "episode_number": 27.05}},
			{path: "/api/v1/scrobble", payload: map[string]any{"title": "Test Anime", "media_type": "anime", "chapter": 27, "episode": 27.05}},
		} {
			body, _ := json.Marshal(tc.payload)
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+rawAPIToken)
			rr := httptest.NewRecorder()
			server.ServeHTTP(rr, req)
			if tc.payload["media_type"] == "manga" {
				if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "unsupported_chapter_coordinate") {
					t.Fatalf("fractional chapter silently accepted: %s", rr.Body.String())
				}
				continue
			}
			if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "unsupported_episode_coordinate") {
				t.Errorf("%s with %v: expected rejected video coordinate, got %d: %s", tc.path, tc.payload, rr.Code, rr.Body.String())
			}
		}
	})

	// 5. Scrobble reading with X-API-Key
	t.Run("POST /api/v1/scrobble/reading with X-API-Key", func(t *testing.T) {
		mangaBody, _ := json.Marshal(map[string]any{
			"title":       "Chainsaw Man",
			"type":        "manga",
			"chapter":     150.0,
			"identifiers": map[string]any{"anilist_id": 105778},
			"trackers":    []string{"anilist"},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(mangaBody))
		req.Header.Set("X-API-Key", rawAPIToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202 Accepted, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if resp["media_type"] != "manga" {
			t.Fatalf("expected media_type manga, got %v", resp["media_type"])
		}
	})

	// 5b. Reading Webhook with URL query param token (?token=...)
	t.Run("POST /api/v1/webhook/reading with query param ?token=", func(t *testing.T) {
		webhookBody, _ := json.Marshal(map[string]any{
			"title":       "Solo Leveling",
			"chapter":     47.0,
			"type":        "manhwa",
			"identifiers": map[string]any{"anilist_id": 105398},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading?token="+rawAPIToken, bytes.NewReader(webhookBody))
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202 Accepted, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if resp["series"] != "Solo Leveling" {
			t.Fatalf("expected series 'Solo Leveling', got %v", resp["series"])
		}
		if resp["media_type"] != "manhwa" {
			t.Fatalf("expected media_type manhwa, got %v", resp["media_type"])
		}
	})

	// 6. Scrobble without auth -> 401
	t.Run("POST /api/v1/scrobble without auth fails 401", func(t *testing.T) {
		scrobbleBody, _ := json.Marshal(map[string]any{
			"title": "Sousou no Frieren",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(scrobbleBody))
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d", rr.Code)
		}
	})

	// 7. Scrobble missing title -> 400
	t.Run("POST /api/v1/scrobble missing title fails 400", func(t *testing.T) {
		scrobbleBody, _ := json.Marshal(map[string]any{
			"episode": 1,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(scrobbleBody))
		req.Header.Set("Authorization", "Bearer "+rawAPIToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request, got %d", rr.Code)
		}
	})

	// 8. Revoke Token: DELETE /api/v1/user/tokens/{hash}
	t.Run("DELETE /api/v1/user/tokens/{hash} revokes token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/user/tokens/"+tokenHash, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", rr.Code)
		}

		// Subsequent call with revoked token must fail with 401
		scrobbleBody, _ := json.Marshal(map[string]any{
			"title": "Sousou no Frieren",
		})
		req = httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(scrobbleBody))
		req.Header.Set("Authorization", "Bearer "+rawAPIToken)
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized after revocation, got %d", rr.Code)
		}
	})
}

func TestReadingWebhook_WithCommunityMapping(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	configureReaderTestTracker(t, db, user.ID, "anilist", false, true)
	configureReaderTestTracker(t, db, user.ID, "myanimelist", false, true)

	ctx := context.Background()

	// Provision API token for user
	rawToken := "dango_tok_reading_test_token_12345"
	tokenHash := auth.HashToken(rawToken)
	_ = db.CreateUserToken(ctx, &model.UserToken{
		TokenHash:   tokenHash,
		UserID:      user.ID,
		Name:        "Tachiyomi Extension",
		TokenPrefix: rawToken[:16],
	})

	// Setup community mapping dataset in server's dataDir
	mappingsDir := filepath.Join(server.cfg.DataDir, "mappings")
	_ = os.MkdirAll(mappingsDir, 0755)
	dataset := `[
		{
			"title": "Solo Leveling",
			"type": "manhwa",
			"anilist_id": 105398,
			"mal_id": 121496,
			"volumes": {
				"1": 47,
				"2": 68
			}
		}
	]`
	_ = os.WriteFile(filepath.Join(mappingsDir, "community_mapping.json"), []byte(dataset), 0644)

	// Reload mappings
	if err := server.mappingsSvc.LoadFromDisk(); err != nil {
		t.Fatalf("failed to load mappings: %v", err)
	}

	// 1. Scrobble Chapter 47 (Should resolve Vol 1, manhwa type, and tracker IDs)
	webhookBody, _ := json.Marshal(map[string]any{
		"title":       "Solo Leveling",
		"media_type":  "manhwa",
		"chapter":     47,
		"identifiers": map[string]any{"anilist_id": 105398, "mal_id": 121496},
		"trackers":    []string{"anilist", "myanimelist"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading?token="+rawToken, bytes.NewReader(webhookBody))
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)

	if resp["mapped"] != true {
		t.Fatalf("expected mapped=true, got %v", resp["mapped"])
	}
	if savedMAL, err := db.ReadingMALID(ctx, user.ID, "manhwa", 105398); err != nil || savedMAL != 121496 {
		t.Fatalf("reader ID pair was not retained: MAL=%d, err=%v", savedMAL, err)
	}
	if resp["media_type"] != "manhwa" {
		t.Errorf("expected media_type 'manhwa', got %v", resp["media_type"])
	}
	if vol, ok := resp["volume"].(float64); !ok || int(vol) != 1 {
		t.Errorf("expected auto-calculated volume 1 for chapter 47, got %v", resp["volume"])
	}

	// Verify enqueued items in outbox have resolved IDs
	items, err := server.outboxRepo.FetchPending(ctx, 10)
	if err != nil {
		t.Fatalf("fetch pending outbox error: %v", err)
	}
	for _, it := range items {
		if it.Tracker == "anilist" && it.MediaItemID != "anilist:105398" {
			t.Errorf("expected AniList target id 'anilist:105398', got %s", it.MediaItemID)
		}
		if (it.Tracker == "mal" || it.Tracker == "myanimelist") && it.MediaItemID != "mal:121496" {
			t.Errorf("expected MAL target id 'mal:121496', got %s", it.MediaItemID)
		}
		if it.VolumeNumber == nil || *it.VolumeNumber != 1 {
			t.Errorf("expected item volume_number 1, got %v", it.VolumeNumber)
		}
	}

	// 2. Scrobble Chapter 48 (Should resolve to Vol 2)
	webhookBody2, _ := json.Marshal(map[string]any{
		"title":       "Solo Leveling",
		"media_type":  "manhwa",
		"chapter":     48,
		"identifiers": map[string]any{"anilist_id": 105398},
		"trackers":    []string{"anilist"},
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading?token="+rawToken, bytes.NewReader(webhookBody2))
	rr2 := httptest.NewRecorder()
	server.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rr2.Code, rr2.Body.String())
	}
	var resp2 map[string]any
	_ = json.Unmarshal(rr2.Body.Bytes(), &resp2)
	if vol, ok := resp2["volume"].(float64); !ok || int(vol) != 2 {
		t.Errorf("expected auto-calculated volume 2 for chapter 48, got %v", resp2["volume"])
	}
	local := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading?token="+rawToken, strings.NewReader(`{"title":"Solo Leveling","media_type":"manhwa","identifiers":{"anilist_id":105398},"volume":2,"chapter":1,"chapter_scheme":"volume_local","trackers":["anilist"]}`))
	projected := httptest.NewRecorder()
	server.ServeHTTP(projected, local)
	var coordinate struct {
		Episode       int
		SourceChapter int `json:"source_chapter"`
	}
	if projected.Code != 202 || json.Unmarshal(projected.Body.Bytes(), &coordinate) != nil || coordinate.Episode != 48 || coordinate.SourceChapter != 1 {
		t.Fatalf("volume-local coordinate lost: %s", projected.Body.String())
	}

}

func TestAnimeReaderSeparatesTVDBSourceFromMALTarget(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	configureReaderTestTracker(t, db, user.ID, "myanimelist", true, false)
	configureReaderTestTracker(t, db, user.ID, "simkl", true, false)
	configureReaderTestTracker(t, db, user.ID, "trakt", true, false)

	ctx := context.Background()
	rawToken := "dango_tok_anime_reader_test_12345"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash: auth.HashToken(rawToken), UserID: user.ID, Name: "Anime Reader",
		TokenPrefix: rawToken[:16],
	}); err != nil {
		t.Fatalf("create reader API token: %v", err)
	}

	mappingsDir := filepath.Join(server.cfg.DataDir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0755); err != nil {
		t.Fatalf("create mappings directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(`{"tvdb_show:12345:s1":{"mal:456":{"1-12":"1-12"}}}`), 0600); err != nil {
		t.Fatalf("write anime mapping: %v", err)
	}
	if err := server.mappingsSvc.LoadFromDisk(); err != nil {
		t.Fatalf("load anime mapping: %v", err)
	}

	body := []byte(`{"title":"Mapped Anime","media_type":"anime","episode":3,"identifiers":{"mal_id":456},"trackers":["myanimelist","simkl","trakt"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+rawToken)
	resp := httptest.NewRecorder()
	server.ServeHTTP(resp, req)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", resp.Code, resp.Body.String())
	}

	items, err := server.outboxRepo.FetchPending(ctx, 10)
	if err != nil {
		t.Fatalf("fetch pending outbox: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected MAL, Simkl, and Trakt anime tasks, got %d", len(items))
	}
	seen := map[string]bool{}
	for _, item := range items {
		tracker := item.Tracker
		if tracker == "myanimelist" {
			tracker = "mal"
		}
		seen[tracker] = true
		if item.MediaItemID != "tvdb:12345" {
			t.Errorf("expected source TVDB ID for %s season-safe mapping, got %q", tracker, item.MediaItemID)
		}
		if tracker == "mal" && item.TargetMediaID != "mal:456" {
			t.Errorf("expected MAL target ID stored separately, got %q", item.TargetMediaID)
		}
	}
	for _, tracker := range []string{"mal", "simkl", "trakt"} {
		if !seen[tracker] {
			t.Errorf("expected an outbox task for %s, got trackers %v", tracker, seen)
		}
	}
}

func TestVideoIdentifierStringTreatsZeroAsMissing(t *testing.T) {
	for _, value := range []any{float64(0), "0", " 0 "} {
		if got := videoIdentifierString(value); got != "" {
			t.Errorf("videoIdentifierString(%v) = %q, want empty", value, got)
		}
	}
}

func TestReaderScrobbleKeepsIdentifierNamespaceWithoutCommunityDataset(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	configureReaderTestTracker(t, db, user.ID, "myanimelist", false, true)

	rawToken := "dango_tok_reader_identifier_test_12345"
	if err := db.CreateUserToken(context.Background(), &model.UserToken{
		TokenHash: auth.HashToken(rawToken), UserID: user.ID,
		Name: "Reader test", TokenPrefix: rawToken[:16],
	}); err != nil {
		t.Fatalf("create reader token: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"title": "Example Manga", "media_type": "manga", "chapter": 7, "year": 2018,
		"identifiers": map[string]any{"mal_id": 1234},
		"trackers":    []string{"myanimelist"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+rawToken)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", response.Code, response.Body.String())
	}
	items, err := server.outboxRepo.FetchPending(context.Background(), 10)
	if err != nil {
		t.Fatalf("fetch pending tasks: %v", err)
	}
	if len(items) != 1 || items[0].MediaItemID != "mal:1234" || items[0].Year != 2018 {
		t.Fatalf("expected one task preserving namespaced MAL ID and publication year, got %+v", items)
	}
}

func TestNovelScrobbleKeepsMALIdentityBesideStaleComicTasks(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for _, tracker := range []string{"anilist", "myanimelist"} {
		configureReaderTestTracker(t, db, user.ID, tracker, false, true)
		if err := s.outboxRepo.Enqueue(ctx, &model.OutboxItem{ID: "stale-" + tracker, IdempotencyKey: "stale-" + tracker, UserID: user.ID, Tracker: tracker, MediaType: "manga", MediaItemID: "mal:162032", TargetMediaID: "anilist:188249", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: 163}); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewBufferString(`{"title":"Lord of Mysteries","media_type":"novel","chapter":164,"volume":8,"identifiers":{"mal_id":162032}}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("novel rejected: %d %s", response.Code, response.Body.String())
	}
	pending, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 4 {
		t.Fatalf("novel merged with comic: %+v %v", pending, err)
	}
	novels := 0
	for _, item := range pending {
		if item.MediaType == "novel" {
			novels++
			if item.MediaItemID != "mal:162032" || item.TargetMediaID != "" || item.EpisodeNumber != 164 {
				t.Fatalf("novel lost metadata: %+v", item)
			}
		}
	}
	if novels != 2 {
		t.Fatalf("expected two novel tasks, got %d", novels)
	}
}

func TestReaderScrobblePreservesKnownTitle(t *testing.T) {
	for _, tc := range []struct{ name, stored, original, want string }{
		{"catalog title survives damaged display title", "I", "Complete novel title", "Complete novel title"},
		{"existing library title survives notification", "Complete novel title", "", "Complete novel title"},
		{"new short title is valid", "", "", "I"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			configureReaderTestTracker(t, db, user.ID, "myanimelist", false, true)
			malID := 129988
			if tc.stored != "" {
				if err := db.UpsertLibraryEntry(ctx, &model.LibraryEntry{
					UserID: user.ID, MediaType: "novel", Title: tc.stored,
					OriginalTitle: tc.original, MALID: &malID,
				}); err != nil {
					t.Fatal(err)
				}
			}
			rawToken := "dango_tok_reading_title_fixture"
			if err := db.CreateUserToken(ctx, &model.UserToken{
				TokenHash: auth.HashToken(rawToken), UserID: user.ID, Name: "Title fixture", TokenPrefix: rawToken[:16],
			}); err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]any{
				"title": "I", "media_type": "novel", "chapter": 1,
				"identifiers": map[string]any{"mal_id": malID}, "trackers": []string{"myanimelist"},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+rawToken)
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("scrobble: %d %s", rr.Code, rr.Body.String())
			}
			items, err := s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(items) != 1 || items[0].SeriesTitle != tc.want {
				t.Fatalf("queued title: %+v (%v), want %q", items, err, tc.want)
			}
			entry, err := db.GetReadingLibraryEntryByTrackerID(ctx, user.ID, "mal:129988")
			if err != nil {
				t.Fatal(err)
			}
			if tc.stored == "" {
				if entry != nil {
					t.Fatalf("queued 202 response must not create an unconfirmed library entry: %+v", entry)
				}
			} else if entry == nil || entry.Progress != 0 || (tc.original != "" && entry.OriginalTitle != tc.original) {
				t.Fatalf("queued 202 response mutated library optimistically: %+v", entry)
			}
		})
	}
}

func TestReaderScrobbleTrackerTransparency(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
	configureReaderTestTracker(t, db, user.ID, "myanimelist", true, true)

	rawToken := "dango_tok_reader_transparency_test_123"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash: auth.HashToken(rawToken), UserID: user.ID,
		Name: "Transparency test", TokenPrefix: rawToken[:16],
	}); err != nil {
		t.Fatalf("create reader token: %v", err)
	}

	t.Run("both trackers eligible and selected by default", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"title": "Manga Title 1", "media_type": "manga", "chapter": 10,
			"identifiers": map[string]any{"anilist_id": 100001},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rawToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if int(resp["queued_tasks"].(float64)) != 2 {
			t.Fatalf("expected 2 tasks queued, got %v", resp["queued_tasks"])
		}
		selected, _ := resp["selected_trackers"].([]any)
		if len(selected) != 2 {
			t.Fatalf("expected 2 selected trackers, got %v", selected)
		}
		results, _ := resp["tracker_results"].(map[string]any)
		if results["anilist"] != "queued" || results["myanimelist"] != "queued" {
			t.Fatalf("expected queued status for each tracker, got %v", results)
		}
	})

	t.Run("request filters trackers and reports excluded", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"title": "Manga Title 2", "media_type": "manga", "chapter": 11,
			"identifiers": map[string]any{"anilist_id": 100002},
			"trackers":    []string{"anilist"},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rawToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if int(resp["queued_tasks"].(float64)) != 1 {
			t.Fatalf("expected 1 task queued, got %v", resp["queued_tasks"])
		}
		excluded, _ := resp["excluded_trackers"].([]any)
		if len(excluded) != 1 || excluded[0] != "myanimelist" {
			t.Fatalf("expected myanimelist in excluded_trackers, got %v", excluded)
		}
	})

	t.Run("sync routing excludes MAL and reports in response", func(t *testing.T) {
		// Set sync routing for __manga_reading__ to only anilist
		routingJSON := `{"__manga_reading__":["anilist"]}`
		if err := db.SetSetting(ctx, "sync_routing_"+user.ID, routingJSON); err != nil {
			t.Fatalf("set sync routing: %v", err)
		}

		body, _ := json.Marshal(map[string]any{
			"title": "Manga Title 3", "media_type": "manga", "chapter": 12,
			"identifiers": map[string]any{"anilist_id": 100003},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rawToken)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if int(resp["queued_tasks"].(float64)) != 1 {
			t.Fatalf("expected 1 task queued, got %v", resp["queued_tasks"])
		}
		excluded, _ := resp["excluded_trackers"].([]any)
		if len(excluded) != 1 || excluded[0] != "myanimelist" {
			t.Fatalf("expected myanimelist in excluded_trackers, got %v", excluded)
		}
	})
}

func TestPerTokenRoutingScopesAndVideoAutoDetection(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
	configureReaderTestTracker(t, db, user.ID, "myanimelist", true, true)
	configureReaderTestTracker(t, db, user.ID, "trakt", true, true)

	readerTok := "dango_tok_koreader_custom_routing_1"
	readerHash := auth.HashToken(readerTok)
	animeTok := "dango_tok_webhook_anime_routing_2"
	animeHash := auth.HashToken(animeTok)

	for _, tok := range []struct{ raw, hash, name string }{
		{readerTok, readerHash, "KOReader"},
		{animeTok, animeHash, "Webhook"},
	} {
		if err := db.CreateUserToken(ctx, &model.UserToken{
			TokenHash: tok.hash, UserID: user.ID, Name: tok.name, TokenPrefix: tok.raw[:16],
		}); err != nil {
			t.Fatalf("create token %s: %v", tok.name, err)
		}
	}

	scopesJSON, _ := json.Marshal(map[string]map[string]bool{
		readerHash: {"video": false, "reading": true},
		animeHash:  {"video": true, "reading": false},
	})
	if err := db.SetSetting(ctx, "api_token_scopes_"+user.ID, string(scopesJSON)); err != nil {
		t.Fatalf("set scopes: %v", err)
	}
	routingJSON, _ := json.Marshal(map[string][]string{
		"api:" + readerHash + ":reading": {"anilist"},
		"api:" + animeHash + ":anime":    {"anilist"},
	})
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, string(routingJSON)); err != nil {
		t.Fatalf("set routing: %v", err)
	}

	t.Run("token A reading routes only to anilist while token B reading is blocked by scope", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"title": "Reading Per Token", "media_type": "manga", "chapter": 5,
			"identifiers": map[string]any{"anilist_id": 200001},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+readerTok)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202 for reader token, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		selected, _ := resp["selected_trackers"].([]any)
		if len(selected) != 1 || selected[0] != "anilist" {
			t.Fatalf("expected [anilist] for reader token, got %v", selected)
		}

		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
		req2.Header.Set("Authorization", "Bearer "+animeTok)
		rr2 := httptest.NewRecorder()
		server.ServeHTTP(rr2, req2)
		if rr2.Code != http.StatusConflict {
			t.Fatalf("expected 409 when token reading scope is disabled, got %d: %s", rr2.Code, rr2.Body.String())
		}
	})

	t.Run("untyped video with anime identifier auto-detects anime and uses token route", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"title": "Untyped Anime Show", "episode": 4,
			"identifiers": map[string]any{"anilist_id": 21, "mal_id": 21},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+animeTok)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202 for untyped anime with anilist_id, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if resp["media_type"] != "anime" {
			t.Fatalf("expected auto-detected media_type=anime, got %v", resp["media_type"])
		}
		selected, _ := resp["selected_trackers"].([]any)
		if len(selected) != 1 || selected[0] != "anilist" {
			t.Fatalf("expected [anilist] from per-token anime route, got %v", selected)
		}
	})

	t.Run("untyped video reuses previously synced library category without mappings.db", func(t *testing.T) {
		tmdbID := "314159"
		if err := db.UpsertLibraryEntry(ctx, &model.LibraryEntry{
			UserID: user.ID, MediaType: "anime", Title: "Previously Synced Anime", TMDBID: &tmdbID, Progress: 1, Status: "CURRENT",
		}); err != nil {
			t.Fatalf("upsert prior library entry: %v", err)
		}
		body, _ := json.Marshal(map[string]any{
			"title": "Previously Synced Anime", "episode": 2,
			"identifiers": map[string]any{"tmdb_id": tmdbID},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+animeTok)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202 from prior library type inference, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if resp["media_type"] != "anime" {
			t.Fatalf("expected inferred media_type=anime, got %v", resp["media_type"])
		}
	})
}

func TestUserTokenPinPairingFlow(t *testing.T) {
	server, db, userA, sessionA := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()
	configureReaderTestTracker(t, db, userA.ID, "anilist", true, true)

	// Create a second user to verify multi-user isolation.
	userB := &model.User{
		ID:           "user-b-pin-test",
		Username:     "bob",
		DisplayName:  "Bob",
		PasswordHash: "hashed",
		Role:         "member",
		Enabled:      true,
	}
	if err := db.CreateUser(ctx, userB); err != nil {
		t.Fatalf("create user B: %v", err)
	}
	configureReaderTestTracker(t, db, userB.ID, "anilist", true, true)

	// Freeze clock for deterministic expiry checks.
	now := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
	server.clock = func() time.Time { return now }

	// 1. Unauthenticated PIN creation -> 401.
	t.Run("unauthenticated PIN create returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens/pin", strings.NewReader(`{"name":"Kindle"}`))
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	// Seed an existing API token for user A (used for DevMode gate check and re-pairing test).
	existingTok := "dango_tok_existing_pairing_test"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash:   auth.HashToken(existingTok),
		UserID:      userA.ID,
		Name:        "Old Token",
		TokenPrefix: existingTok[:16],
	}); err != nil {
		t.Fatalf("create existing token: %v", err)
	}

	// 2. Production API token cannot create a PIN (403).
	t.Run("production API token cannot create PIN", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens/pin", strings.NewReader(`{"name":"Escalated"}`))
		req.Header.Set("Authorization", "Bearer "+existingTok)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	// 3. Session creates PIN with explicit name, claims with hyphen/space formatting,
	//    verifies single-use enforcement and scrobble access under user A only.
	t.Run("session creates PIN, claim exchanges token once and scopes to owner", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens/pin", strings.NewReader(`{"name":"Kindle Hicham"}`))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionA})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 creating PIN, got %d: %s", rr.Code, rr.Body.String())
		}
		var created struct {
			Pin       string `json:"pin"`
			Name      string `json:"name"`
			ExpiresAt string `json:"expires_at"`
			ExpiresIn int    `json:"expires_in"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode PIN response: %v", err)
		}
		if len(created.Pin) != 6 || created.Name != "Kindle Hicham" || created.ExpiresIn != 300 {
			t.Fatalf("unexpected PIN response: %+v", created)
		}

		// Claim with hyphenated formatting and an old Bearer header present (re-pairing scenario).
		formattedPin := created.Pin[:3] + "-" + created.Pin[3:]
		claimBody, _ := json.Marshal(map[string]string{"pin": " " + formattedPin + " ", "name": "KOReader"})
		claimReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/claim", bytes.NewReader(claimBody))
		claimReq.RemoteAddr = "198.51.100.10:12345"
		claimReq.Header.Set("Authorization", "Bearer "+existingTok)
		claimRR := httptest.NewRecorder()
		server.ServeHTTP(claimRR, claimReq)
		if claimRR.Code != http.StatusOK {
			t.Fatalf("expected 200 claiming PIN with stale Bearer token, got %d: %s", claimRR.Code, claimRR.Body.String())
		}
		var claimed struct {
			Token       string `json:"token"`
			Name        string `json:"name"`
			TokenHash   string `json:"token_hash"`
			TokenPrefix string `json:"token_prefix"`
			Username    string `json:"username"`
		}
		if err := json.Unmarshal(claimRR.Body.Bytes(), &claimed); err != nil {
			t.Fatalf("decode claim response: %v", err)
		}
		if !strings.HasPrefix(claimed.Token, "dango_tok_") || claimed.Name != "Kindle Hicham" || claimed.Username != userA.Username {
			t.Fatalf("unexpected claim response: %+v", claimed)
		}

		// Verify token belongs to user A and not user B.
		userBTokens, err := db.GetUserTokens(ctx, userB.ID)
		if err != nil {
			t.Fatalf("get user B tokens: %v", err)
		}
		if len(userBTokens) != 0 {
			t.Fatalf("expected user B to have 0 tokens, got %d", len(userBTokens))
		}

		// Scrobble with newly paired token succeeds.
		scrobbleBody, _ := json.Marshal(map[string]any{
			"title":       "Lord of Mysteries",
			"media_type":  "novel",
			"chapter":     1,
			"identifiers": map[string]any{"anilist_id": 133484},
		})
		scrobbleReq := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewReader(scrobbleBody))
		scrobbleReq.Header.Set("Authorization", "Bearer "+claimed.Token)
		scrobbleRR := httptest.NewRecorder()
		server.ServeHTTP(scrobbleRR, scrobbleReq)
		if scrobbleRR.Code != http.StatusAccepted {
			t.Fatalf("expected 202 Accepted from paired token scrobble, got %d: %s", scrobbleRR.Code, scrobbleRR.Body.String())
		}

		// Single-use: second claim with same PIN returns 401.
		replayBody, _ := json.Marshal(map[string]string{"pin": created.Pin})
		replayReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/claim", bytes.NewReader(replayBody))
		replayReq.RemoteAddr = "198.51.100.11:12345"
		replayRR := httptest.NewRecorder()
		server.ServeHTTP(replayRR, replayReq)
		if replayRR.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on PIN replay, got %d: %s", replayRR.Code, replayRR.Body.String())
		}
	})

	// 4. Blank name on PIN creation uses client fallback name ("KOReader").
	t.Run("blank PIN label uses claiming device name", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens/pin", strings.NewReader(`{}`))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionA})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 creating blank-label PIN, got %d: %s", rr.Code, rr.Body.String())
		}
		var created struct {
			Pin string `json:"pin"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &created)

		claimBody, _ := json.Marshal(map[string]string{"pin": created.Pin[:3] + " " + created.Pin[3:], "name": "KOReader"})
		claimReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/claim", bytes.NewReader(claimBody))
		claimReq.RemoteAddr = "198.51.100.12:12345"
		claimRR := httptest.NewRecorder()
		server.ServeHTTP(claimRR, claimReq)
		if claimRR.Code != http.StatusOK {
			t.Fatalf("expected 200 claiming PIN, got %d: %s", claimRR.Code, claimRR.Body.String())
		}
		var claimed struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(claimRR.Body.Bytes(), &claimed)
		if claimed.Name != "KOReader" {
			t.Fatalf("expected fallback token name KOReader, got %q", claimed.Name)
		}
	})

	// 5. Expiration after 5 minutes returns 401.
	t.Run("expired PIN returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens/pin", strings.NewReader(`{"name":"Expiring"}`))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionA})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 creating expiring PIN, got %d: %s", rr.Code, rr.Body.String())
		}
		var created struct {
			Pin string `json:"pin"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &created)

		now = now.Add(pairingPinTTL + time.Second)
		claimBody, _ := json.Marshal(map[string]string{"pin": created.Pin})
		claimReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/claim", bytes.NewReader(claimBody))
		claimReq.RemoteAddr = "198.51.100.13:12345"
		claimRR := httptest.NewRecorder()
		server.ServeHTTP(claimRR, claimReq)
		if claimRR.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for expired PIN, got %d: %s", claimRR.Code, claimRR.Body.String())
		}
	})

	// 6. Rate limiting: 6th attempt from the same IP within 1 minute returns 429 with Retry-After: 60.
	t.Run("rate limits PIN claim attempts per IP", func(t *testing.T) {
		for i := 1; i <= 6; i++ {
			claimReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/claim", strings.NewReader(`{"pin":"000000"}`))
			claimReq.RemoteAddr = "203.0.113.55:4444"
			claimRR := httptest.NewRecorder()
			server.ServeHTTP(claimRR, claimReq)
			if i <= 5 {
				if claimRR.Code != http.StatusUnauthorized {
					t.Fatalf("attempt %d expected 401, got %d", i, claimRR.Code)
				}
			} else {
				if claimRR.Code != http.StatusTooManyRequests {
					t.Fatalf("attempt 6 expected 429, got %d: %s", claimRR.Code, claimRR.Body.String())
				}
				if got := claimRR.Header().Get("Retry-After"); got != "60" {
					t.Fatalf("expected Retry-After: 60, got %q", got)
				}
			}
		}
	})
}

func TestScrobbleVideoAliasValidation(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	configureReaderTestTracker(t, db, user.ID, "trakt", true, true)

	cases := []struct {
		name string
		body string
	}{
		{
			name: "series alias rejects episode zero",
			body: `{"title":"Breaking Bad","media_type":"series","season":1,"episode":0,"identifiers":{"tvdb_id":"81189"}}`,
		},
		{
			name: "tv alias rejects reading chapter field",
			body: `{"title":"Breaking Bad","media_type":"tv","season":1,"chapter":5,"identifiers":{"tvdb_id":"81189"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", strings.NewReader(tc.body))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
			rr := httptest.NewRecorder()
			server.ServeHTTP(rr, req)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
			}
		})
	}
}
