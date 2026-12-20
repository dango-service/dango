package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/api"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/database"
)

func newTestRoutingServer(t *testing.T) (*api.Server, *database.DB, *http.Cookie) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := &config.Config{
		DataDir: dir,
		Port:    8787,
	}

	srv := api.NewServer(cfg, db)

	// Setup initial admin
	setupBody := `{"username":"admin","password":"Administrator123!","display_name":"Test Admin"}`
	req := httptest.NewRequest("POST", "/api/v1/setup", strings.NewReader(setupBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("setup failed: %d: %s", rec.Code, rec.Body.String())
	}

	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie")
	}

	return srv, db, cookies[0]
}

func TestSyncRouting_EndToEnd(t *testing.T) {
	srv, db, cookie := newTestRoutingServer(t)

	// 1. Unauthenticated GET -> 401
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sync/routing", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", w.Code)
	}

	// 2. Authenticated GET with no media servers connected -> empty libraries
	req = httptest.NewRequest(http.MethodGet, "/api/v1/sync/routing", nil)
	req.AddCookie(cookie)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		Libraries []api.RoutedLibrary `json:"libraries"`
		Routing   map[string][]string `json:"routing"`
	}
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// 3. Save custom routing via POST
	customRouting := map[string][]string{
		"Anime":             {"anilist", "kitsu"},
		"__manga_reading__": {"anilist", "kitsu", "myanimelist"},
		"Películas":         {"trakt"},
		"Series":            {"trakt", "simkl"},
		"Dramas":            {},
	}
	postBody, _ := json.Marshal(map[string]any{
		"routing": customRouting,
	})
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/routing", bytes.NewReader(postBody))
	postReq.AddCookie(cookie)
	postReq.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, postReq)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on POST, got %d: %s", w.Code, w.Body.String())
	}

	// Verify setting saved in database for user
	user, err := db.GetUserByUsername(context.Background(), "admin")
	if err != nil || user == nil {
		t.Fatalf("failed to load admin user: %v", err)
	}

	setting, err := db.GetSetting(context.Background(), "sync_routing_"+user.ID)
	if err != nil || setting == "" {
		t.Fatalf("expected setting to be saved, got: %q, err: %v", setting, err)
	}

	// 4. Authenticated GET after routing saved -> libraries reconstructed from routingMap
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/sync/routing", nil)
	getReq.AddCookie(cookie)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, getReq)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on GET, got %d: %s", w.Code, w.Body.String())
	}

	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("failed to decode GET response: %v", err)
	}
	if len(res.Libraries) != 4 {
		t.Errorf("expected 4 recorded libraries, got %d", len(res.Libraries))
	}
	if len(res.Routing["Anime"]) != 1 || res.Routing["Anime"][0] != "anilist" {
		t.Errorf("retired tracker remained in anime routing: %v", res.Routing["Anime"])
	}
	if got := res.Routing["__manga_reading__"]; len(got) != 2 || got[0] != "anilist" || got[1] != "myanimelist" {
		t.Errorf("retired tracker remained in reading routing: %v", got)
	}
}

func TestFilterTrackersForLibrary(t *testing.T) {
	srv, db, _ := newTestRoutingServer(t)
	ctx := context.Background()

	user, err := db.GetUserByUsername(ctx, "admin")
	if err != nil || user == nil {
		t.Fatalf("failed to get admin user: %v", err)
	}

	allEnabled := []string{"anilist", "myanimelist", "kitsu", "simkl", "trakt"}

	// 1. No custom routing saved -> smart defaults
	// A. Anime library
	animeTargets := srv.FilterTrackersForLibrary(ctx, user.ID, "Anime", "1", true, allEnabled)
	expectedAnime := []string{"anilist", "myanimelist", "simkl"}
	if len(animeTargets) != len(expectedAnime) {
		t.Errorf("expected default anime trackers %v, got %v", expectedAnime, animeTargets)
	}

	// B. Non-anime library (e.g. Series, Películas)
	seriesTargets := srv.FilterTrackersForLibrary(ctx, user.ID, "Series", "2", false, allEnabled)
	expectedSeries := []string{"simkl", "trakt"}
	if len(seriesTargets) != len(expectedSeries) {
		t.Errorf("expected default series trackers %v, got %v", expectedSeries, seriesTargets)
	}

	// 2. Custom routing saved
	customMap := `{"Anime":["anilist"],"Series":["trakt"],"Ignored":[]}`
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, customMap); err != nil {
		t.Fatalf("failed to save custom setting: %v", err)
	}

	// A. Anime should now only target anilist
	animeCustom := srv.FilterTrackersForLibrary(ctx, user.ID, "Anime", "1", true, allEnabled)
	if len(animeCustom) != 1 || animeCustom[0] != "anilist" {
		t.Errorf("expected [anilist], got %v", animeCustom)
	}

	// B. Series should now only target trakt
	seriesCustom := srv.FilterTrackersForLibrary(ctx, user.ID, "Series", "2", false, allEnabled)
	if len(seriesCustom) != 1 || seriesCustom[0] != "trakt" {
		t.Errorf("expected [trakt], got %v", seriesCustom)
	}

	// C. Ignored library should target nothing (empty)
	ignoredCustom := srv.FilterTrackersForLibrary(ctx, user.ID, "Ignored", "3", false, allEnabled)
	if len(ignoredCustom) != 0 {
		t.Errorf("expected empty targets for Ignored library, got %v", ignoredCustom)
	}
}

func TestAPITokenScopesRoundTrip(t *testing.T) {
	srv, _, cookie := newTestRoutingServer(t)

	payload, _ := json.Marshal(map[string]any{
		"api_token_scopes": map[string]map[string]bool{
			"tok_hash_abc": {"video": true, "reading": false},
		},
	})
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/routing", bytes.NewReader(payload))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.AddCookie(cookie)
	pw := httptest.NewRecorder()
	srv.ServeHTTP(pw, postReq)
	if pw.Code != http.StatusOK {
		t.Fatalf("POST api_token_scopes status = %d: %s", pw.Code, pw.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/sync/routing", nil)
	getReq.AddCookie(cookie)
	gw := httptest.NewRecorder()
	srv.ServeHTTP(gw, getReq)
	if gw.Code != http.StatusOK {
		t.Fatalf("GET sync/routing status = %d: %s", gw.Code, gw.Body.String())
	}
	var got struct {
		APITokenScopes map[string]map[string]bool `json:"api_token_scopes"`
	}
	if err := json.NewDecoder(gw.Body).Decode(&got); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	if got.APITokenScopes["tok_hash_abc"]["video"] != true || got.APITokenScopes["tok_hash_abc"]["reading"] != false {
		t.Fatalf("unexpected api_token_scopes round-trip: %+v", got.APITokenScopes)
	}
}
