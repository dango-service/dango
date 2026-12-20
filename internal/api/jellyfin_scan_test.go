package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestJellyfinConnectionRequiresSelectedProfile(t *testing.T) {
	s, db, _, token := setupTestServer(t)
	defer db.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_, _ = w.Write([]byte(`[{"Id":"one","Name":"Alice"},{"Id":"two","Name":"Bob"}]`))
		case "/Users/two/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"anime","Name":"Anime","Type":"CollectionFolder"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	for _, tc := range []struct {
		username string
		status   int
	}{{"", 400}, {"Missing", 400}, {"Bob", 200}} {
		body, _ := json.Marshal(map[string]string{"server_url": remote.URL, "api_key": "test", "username": tc.username})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/jellyfin/connect", strings.NewReader(string(body)))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		resp := httptest.NewRecorder()
		s.ServeHTTP(resp, req)
		if resp.Code != tc.status {
			t.Errorf("username %q: HTTP %d, want %d: %s", tc.username, resp.Code, tc.status, resp.Body.String())
		}
	}
	for _, tc := range []struct {
		libraries string
		status    int
	}{{`["unknown"]`, 400}, {`["anime"]`, 200}} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/jellyfin/libraries", strings.NewReader(`{"libraries":`+tc.libraries+`}`))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		resp := httptest.NewRecorder()
		s.ServeHTTP(resp, req)
		if resp.Code != tc.status {
			t.Errorf("libraries %s: HTTP %d, want %d: %s", tc.libraries, resp.Code, tc.status, resp.Body.String())
		}
	}
}

func TestJellyfinLibrariesMoveToSyncRoutingWithCollectionType(t *testing.T) {
	s, db, user, token := setupTestServer(t)
	defer db.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/profile/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"anime","Name":"Anime Jellyfin","Type":"CollectionFolder","CollectionType":"tvshows"},{"Id":"movies","Name":"Movies Jellyfin","Type":"CollectionFolder","CollectionType":"movies"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "jellyfin-route", UserID: user.ID, ServerType: "jellyfin", ServerName: "Jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "Alice", AllowedLibs: `["anime"]`, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "mal-route", UserID: user.ID, Tracker: "myanimelist", AccessToken: "test", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/sync/routing", nil)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("routing HTTP %d: %s", response.Code, response.Body.String())
	}
	var result struct {
		Libraries []RoutedLibrary     `json:"libraries"`
		Routing   map[string][]string `json:"routing"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Libraries) != 2 || result.Libraries[0].Type != "tvshows" || result.Libraries[1].Type != "movies" {
		t.Fatalf("unexpected Jellyfin library types: %+v", result.Libraries)
	}
	if got := result.Routing["Movies Jellyfin"]; len(got) != 0 {
		t.Fatalf("previously unselected movie library was enabled: %v", got)
	}
	if got := result.Routing["Anime Jellyfin"]; len(got) != 1 || got[0] != "myanimelist" {
		t.Fatalf("selected anime route was not migrated: %v", got)
	}
	if got := s.FilterTrackersForLibrary(context.Background(), user.ID, "Movies Jellyfin", "movies", false, []string{"myanimelist"}); len(got) != 0 {
		t.Fatalf("disabled movie library had active trackers: %v", got)
	}
}

func TestJellyfinPollPreservesRecentEpisodeOccurrences(t *testing.T) {
	s, db, user, token := setupTestServer(t)
	defer db.Close()
	playedAt := time.Now().UTC().Format(time.RFC3339Nano)
	oldAt := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339Nano)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items":
			_, _ = fmt.Fprintf(w, `{"Items":[{"Id":"e3","Type":"Episode","Name":"Three","SeriesId":"series","SeriesName":"Example","IndexNumber":3,"ParentIndexNumber":1,"UserData":{"Played":true,"LastPlayedDate":%q}},{"Id":"e2","Type":"Episode","Name":"Two","SeriesId":"series","SeriesName":"Example","IndexNumber":2,"ParentIndexNumber":1,"UserData":{"Played":true,"LastPlayedDate":%q}},{"Id":"e4","Type":"Episode","Name":"Four","SeriesId":"series","SeriesName":"Example","IndexNumber":4,"ParentIndexNumber":1,"UserData":{"Played":true,"LastPlayedDate":%q}}],"TotalRecordCount":3}`, playedAt, playedAt, oldAt)
		case "/Users/profile/Items/e2", "/Users/profile/Items/e3", "/Users/profile/Items/e4":
			_, _ = fmt.Fprintf(w, `{"Id":%q,"Type":"Episode","Name":"Episode","SeriesId":"series","ParentId":"series","UserData":{"Played":true}}`, strings.TrimPrefix(r.URL.Path, "/Users/profile/Items/"))
		case "/Users/profile/Items/series":
			_, _ = w.Write([]byte(`{"Id":"series","Type":"Series","Name":"Example","ParentId":"library","ProviderIds":{"Tvdb":"12345"},"Genres":["Anime"]}`))
		case "/Users/profile/Items/library":
			_, _ = w.Write([]byte(`{"Id":"library","Type":"CollectionFolder","Name":"Anime"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "jellyfin-conn", UserID: user.ID, ServerType: "jellyfin", ServerName: "Jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "Alice", WebhookSecret: "test-secret", AllowedLibs: `["library"]`, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "mal-auth", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("poll HTTP %d: %s", response.Code, response.Body.String())
	}
	var result struct {
		Checked int `json:"items_checked"`
		Queued  int `json:"tasks_queued"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Checked != 2 || result.Queued != 2 {
		t.Fatalf("unexpected poll result %+v: %s", result, response.Body.String())
	}
	pending, err := outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].EpisodeNumber != 2 || pending[1].EpisodeNumber != 3 {
		t.Fatalf("unexpected pending items: %+v", pending)
	}
	fullRequest := httptest.NewRequest(http.MethodPost, "/api/v1/sync/full-scan?source=jellyfin", nil)
	fullRequest.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	fullResponse := httptest.NewRecorder()
	s.ServeHTTP(fullResponse, fullRequest)
	if fullResponse.Code != http.StatusOK {
		t.Fatalf("full HTTP %d: %s", fullResponse.Code, fullResponse.Body.String())
	}
	if err := json.Unmarshal(fullResponse.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Checked != 3 || result.Queued != 1 {
		t.Fatalf("unexpected full result %+v: %s", result, fullResponse.Body.String())
	}
	pending, err = outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 3 || pending[0].EpisodeNumber != 4 || pending[1].EpisodeNumber != 2 || pending[2].EpisodeNumber != 3 {
		t.Fatalf("full scan did not retain all played episode occurrences: %+v", pending)
	}
	if err := db.SetSetting(context.Background(), "sync_routing_"+user.ID, `{"Anime":[]}`); err != nil {
		t.Fatal(err)
	}
	ignoredRequest := httptest.NewRequest(http.MethodPost, "/api/v1/sync/full-scan?source=jellyfin", nil)
	ignoredRequest.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	ignoredResponse := httptest.NewRecorder()
	s.ServeHTTP(ignoredResponse, ignoredRequest)
	if ignoredResponse.Code != http.StatusOK {
		t.Fatalf("ignored full scan HTTP %d: %s", ignoredResponse.Code, ignoredResponse.Body.String())
	}
	var ignored struct {
		SkippedReasons map[string]int `json:"skipped_reasons"`
	}
	if err := json.Unmarshal(ignoredResponse.Body.Bytes(), &ignored); err != nil {
		t.Fatal(err)
	}
	if ignored.SkippedReasons["Library not routed to any enabled tracker"] != 3 {
		t.Fatalf("missing reason for unqueued Jellyfin item: %s", ignoredResponse.Body.String())
	}
}

func TestJellyfinWebhookFindsLibraryWhenEpisodeOmitsParentID(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	mappingDir := filepath.Join(t.TempDir(), "mappings")
	if err := os.MkdirAll(mappingDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappingDir, "mappings_anime.json"), []byte(`{"tvdb_show:459942:s1":{"anilist:186541":{"1-13":"1-13"},"mal:60948":{"1-13":"1-13"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s.mappingsSvc = mappings.NewService(filepath.Dir(mappingDir), nil)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items/episode":
			_, _ = w.Write([]byte(`{"Id":"episode","Type":"Episode","Name":"Episode 7","SeriesId":"series","SeriesName":"Reborn as a Space Mercenary","IndexNumber":7,"ParentIndexNumber":1,"Genres":["Anime"],"UserData":{"Played":true}}`))
		case "/Users/profile/Items/series":
			_, _ = w.Write([]byte(`{"Id":"series","Type":"Series","Name":"Reborn as a Space Mercenary","ProviderIds":{"Tvdb":"459942","Tmdb":"283692"},"Genres":["Anime"]}`))
		case "/Items/episode/Ancestors":
			if got := r.URL.Query().Get("userId"); got != "profile" {
				t.Errorf("ancestors userId=%q", got)
			}
			_, _ = w.Write([]byte(`[{"Id":"series","Type":"Series","Name":"Reborn as a Space Mercenary"},{"Id":"library","Type":"CollectionFolder","Name":"Anime Jellyfin"}]`))
		case "/Users/profile/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"library","Type":"CollectionFolder","Name":"Anime Jellyfin","CollectionType":"tvshows"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "jellyfin-conn", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "kaiser", WebhookSecret: "secret", AllowedLibs: `["library"]`, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "mal-auth", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/secret", strings.NewReader(`{"NotificationType":"PlaybackStop","UserId":"profile","Username":"kaiser","ItemId":"episode","ItemType":"Episode","SeriesName":"Reborn as a Space Mercenary","SeasonNumber":1,"EpisodeNumber":7,"PlayedToCompletion":true}`))
	request.SetPathValue("secret", "secret")
	response := httptest.NewRecorder()
	s.handleJellyfinWebhook(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"queued"`) {
		t.Fatalf("webhook HTTP %d: %s", response.Code, response.Body.String())
	}
	items, err := outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
	if err != nil || len(items) != 1 || items[0].EpisodeNumber != 7 || items[0].MediaItemID != "tvdb:459942" || items[0].TargetMediaID != "mal:60948" {
		t.Fatalf("queued items=%+v err=%v", items, err)
	}
}

func TestJellyfinWebhookUsesSeriesTrackerIDWithoutCommunityMapping(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items/episode":
			_, _ = w.Write([]byte(`{"Id":"episode","Type":"Episode","SeriesId":"series","IndexNumber":6,"ParentIndexNumber":1,"Genres":["Anime"],"UserData":{"Played":true}}`))
		case "/Users/profile/Items/series":
			_, _ = w.Write([]byte(`{"Id":"series","Type":"Series","Name":"Space Mercenary","ProviderIds":{"Tvdb":"459942","AniList":"186541","MyAnimeList":"60948"},"Genres":["Anime"]}`))
		case "/Items/episode/Ancestors":
			_, _ = w.Write([]byte(`[{"Id":"library","Type":"CollectionFolder","Name":"Anime Jellyfin"}]`))
		case "/Users/profile/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"library","Type":"CollectionFolder","Name":"Anime Jellyfin"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "jellyfin-conn", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "kaiser", WebhookSecret: "secret", AllowedLibs: `["library"]`, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "mal-auth", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/secret", strings.NewReader(`{"NotificationType":"PlaybackStop","UserId":"profile","Username":"kaiser","ItemId":"episode","ItemType":"Episode","SeriesName":"Space Mercenary","SeasonNumber":1,"EpisodeNumber":6,"PlayedToCompletion":true}`))
	request.SetPathValue("secret", "secret")
	response := httptest.NewRecorder()
	s.handleJellyfinWebhook(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"queued"`) {
		t.Fatalf("webhook HTTP %d: %s", response.Code, response.Body.String())
	}
	items, err := outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
	if err != nil || len(items) != 1 || items[0].MediaItemID != "tvdb:459942" || items[0].TargetMediaID != "mal:60948" {
		t.Fatalf("queued items=%+v err=%v", items, err)
	}
}

func TestJellyfinWebhookMapsSeriesTMDBNotEpisodeTMDB(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	mappingDir := filepath.Join(t.TempDir(), "mappings")
	if err := os.MkdirAll(mappingDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappingDir, "mappings_anime.json"), []byte(`{"tmdb_show:283692:s1":{"mal:60948":{"1-13":"1-13"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s.mappingsSvc = mappings.NewService(filepath.Dir(mappingDir), nil)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items/episode":
			_, _ = w.Write([]byte(`{"Id":"episode","Type":"Episode","SeriesId":"series","IndexNumber":6,"ParentIndexNumber":1,"ProviderIds":{"Tmdb":"7903944"},"Genres":["Anime"],"UserData":{"Played":true}}`))
		case "/Users/profile/Items/series":
			_, _ = w.Write([]byte(`{"Id":"series","Type":"Series","Name":"Space Mercenary","ProviderIds":{"Tmdb":"283692"},"Genres":["Anime"]}`))
		case "/Items/episode/Ancestors":
			_, _ = w.Write([]byte(`[{"Id":"library","Type":"CollectionFolder","Name":"Anime Jellyfin"}]`))
		case "/Users/profile/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"library","Type":"CollectionFolder","Name":"Anime Jellyfin"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "jellyfin-conn", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "kaiser", WebhookSecret: "secret", AllowedLibs: `["library"]`, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "mal-auth", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/secret", strings.NewReader(`{"NotificationType":"PlaybackStop","UserId":"profile","Username":"kaiser","ItemId":"episode","ItemType":"Episode","SeriesName":"Space Mercenary","SeasonNumber":1,"EpisodeNumber":6,"ProviderIds":{"Tmdb":"7903944"},"PlayedToCompletion":true}`))
	request.SetPathValue("secret", "secret")
	response := httptest.NewRecorder()
	s.handleJellyfinWebhook(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"queued"`) {
		t.Fatalf("webhook HTTP %d: %s", response.Code, response.Body.String())
	}
	items, err := outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
	if err != nil || len(items) != 1 || items[0].MediaItemID != "tmdb:283692" || items[0].TargetMediaID != "mal:60948" {
		t.Fatalf("queued items=%+v err=%v", items, err)
	}
}

func TestJellyfinPollScanMetadataFailurePreservesCheckpoint(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	watchedAt := now.Add(-30 * time.Minute).Format(time.RFC3339)
	originalCheckpoint := fmt.Sprintf("%d", now.Add(-time.Hour).Unix())
	key := "jellyfin_playback_checkpoint_" + user.ID + "_jf-poll"
	mode := "error404"

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items":
			fmt.Fprintf(w, `{"Items":[{"Id":"e1","Type":"Episode","Name":"One","SeriesId":"series","SeriesName":"Example","IndexNumber":1,"ParentIndexNumber":1,"UserData":{"Played":true,"LastPlayedDate":%q}}],"TotalRecordCount":1}`, watchedAt)
		case "/Users/profile/Items/e1":
			switch mode {
			case "error404":
				http.NotFound(w, r)
			case "error500":
				http.Error(w, "server error", http.StatusInternalServerError)
			case "blocked":
				fmt.Fprint(w, `{"Id":"e1","Type":"Episode","Name":"One","SeriesId":"series","ParentId":"series","IndexNumber":1,"ParentIndexNumber":1,"Tags":["blocked"],"UserData":{"Played":true}}`)
			case "ok":
				fmt.Fprint(w, `{"Id":"e1","Type":"Episode","Name":"One","SeriesId":"series","ParentId":"series","IndexNumber":1,"ParentIndexNumber":1,"UserData":{"Played":true}}`)
			}
		case "/Users/profile/Items/series":
			fmt.Fprint(w, `{"Id":"series","Type":"Series","Name":"Example","ParentId":"library","ProviderIds":{"Tvdb":"100"}}`)
		case "/Users/profile/Items/library":
			fmt.Fprint(w, `{"Id":"library","Type":"CollectionFolder","Name":"Series"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	encrypted, err := crypto.Encrypt("fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{ExcludedTags: []string{"blocked"}, UserRating: false}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "jf-poll", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "Alice", WebhookSecret: "secret", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "simkl-auth", UserID: user.ID, Tracker: "simkl", ClientID: "client", AccessToken: encrypted, IsEnabled: true, SyncShows: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Series":["simkl"]}`); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, key, originalCheckpoint); err != nil {
		t.Fatal(err)
	}

	poll := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=jellyfin", session, nil))
		return rec
	}

	// 1. Temporary 404 metadata outage preserves checkpoint
	resp1 := poll()
	if resp1.Code != http.StatusOK {
		t.Fatalf("poll 404: %d %s", resp1.Code, resp1.Body.String())
	}
	cp1, err := db.GetSetting(ctx, key)
	if err != nil || cp1 != originalCheckpoint {
		t.Fatalf("checkpoint advanced during 404 metadata outage: cp=%s old=%s", cp1, originalCheckpoint)
	}

	// 2. Recovered metadata successfully queues episode and advances checkpoint
	mode = "ok"
	resp2 := poll()
	if resp2.Code != http.StatusOK {
		t.Fatalf("poll ok: %d %s", resp2.Code, resp2.Body.String())
	}
	var res2 struct {
		Queued int `json:"tasks_queued"`
	}
	if err := json.Unmarshal(resp2.Body.Bytes(), &res2); err != nil || res2.Queued != 1 {
		t.Fatalf("recovered metadata must queue episode: queued=%d body=%s", res2.Queued, resp2.Body.String())
	}
	cp2, err := db.GetSetting(ctx, key)
	if err != nil || cp2 == originalCheckpoint {
		t.Fatalf("checkpoint did not advance after successful sync: cp=%s old=%s", cp2, originalCheckpoint)
	}

	// 3. Genuine exclusion advances checkpoint without queuing
	mode = "blocked"
	_ = db.SetSetting(ctx, key, originalCheckpoint)
	resp3 := poll()
	if resp3.Code != http.StatusOK {
		t.Fatalf("poll blocked: %d %s", resp3.Code, resp3.Body.String())
	}
	var res3 struct {
		Queued int `json:"tasks_queued"`
	}
	if err := json.Unmarshal(resp3.Body.Bytes(), &res3); err != nil || res3.Queued != 0 {
		t.Fatalf("blocked tag should not queue: queued=%d body=%s", res3.Queued, resp3.Body.String())
	}
	cp3, err := db.GetSetting(ctx, key)
	if err != nil || cp3 == originalCheckpoint {
		t.Fatalf("checkpoint must advance for genuine exclusion: cp=%s old=%s", cp3, originalCheckpoint)
	}
}
