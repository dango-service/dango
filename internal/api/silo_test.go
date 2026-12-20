package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func siloCall(s *Server, session, method, path string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(data)))
	req.Header.Set("Authorization", "Bearer "+session)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr
}

func TestSiloAnimeMovieUsesMovieForTraktAndAnimeForAnimeTrackers(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"lib","name":"Anime Movies","type":"movies"}]}`)
		case "/api/v2/progress":
			fmt.Fprint(w, `{"items":[{"media_item_id":"film","completed":true,"updated_at":"2020-01-02T03:04:05Z"}],"page":{"has_more":false}}`)
		case "/api/v2/catalog/items/film":
			fmt.Fprint(w, `{"content_id":"film","type":"movie","title":"Anime Film","tmdb_id":"1295026","year":2025}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	cipher, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "anime-movies", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "profile", AllowedLibs: `[]`, IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"trakt", "anilist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker + "-fixture", UserID: user.ID, Tracker: tracker, IsEnabled: true, SyncShows: true, SyncAnime: true, AccessToken: cipher, ClientID: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	routes, _ := json.Marshal(map[string][]string{model.LibraryRouteKey("silo", conn.ID, "lib"): {"trakt", "anilist"}})
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, string(routes)); err != nil {
		t.Fatal(err)
	}
	rr := siloCall(s, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if rr.Code != 200 {
		t.Fatalf("scan: %d %s", rr.Code, rr.Body.String())
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected two tracker events, got %+v", items)
	}
	for _, item := range items {
		format, err := db.GetVideoFormat(ctx, item.ID)
		if err != nil || item.MediaType != "anime" || format != "movie" {
			t.Errorf("%s category=%s format=%s error=%v", item.Tracker, item.MediaType, format, err)
		}
		batch, err := db.GetHistoryBatch(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Tracker == "trakt" && len(batch) != 0 {
			t.Fatal("anime movie was batched as a TV episode")
		}
	}
}

func TestSiloPosterRefreshesSignedSourceForExistingEvents(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	image := testPosterJPEG(t)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/catalog/items/episode":
			fmt.Fprint(w, `{"content_id":"episode","type":"episode","series_id":"series"}`)
		case "/api/v2/catalog/items/series":
			fmt.Fprint(w, `{"content_id":"series","type":"series","title":"Series","tvdb_id":"269640","poster_url":"/api/v2/artwork/series/poster.jpg?sig=fresh"}`)
		case "/api/v2/artwork/series/poster.jpg":
			if r.URL.Query().Get("sig") != "fresh" {
				http.Error(w, "expired", 403)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(image)
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	cipher, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "poster-silo", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "profile", IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "poster-event", IdempotencyKey: "poster-event", UserID: user.ID, Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:269640", SeriesTitle: "Series", SeasonNumber: 1, EpisodeNumber: 3}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "silo:poster-silo:profile:library:episode", Historical: true}); err != nil {
		t.Fatal(err)
	}
	id := "269640"
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "show", Title: "Series", TVDBID: &id, PosterURL: "/api/v2/artwork/old?sig=expired"}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	entries, _, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, Search: "Series"})
	if err != nil || len(entries) != 1 {
		t.Fatalf("library entries: %+v %v", entries, err)
	}
	rr := siloCall(s, session, "GET", "/api/v1/poster/media/"+entries[0].ID, nil)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(rr.Body.Bytes(), image) {
		t.Fatalf("poster response: %d %s", rr.Code, rr.Header().Get("Content-Type"))
	}
}

func TestSiloInvalidRoutesMustNotConfirmCheckpoint(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/user/libraries" {
			t.Error("progress must not be read after an invalid routing configuration")
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"lib","name":"Series","type":"series"}]}`)
	}))
	defer source.Close()
	cipher, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "broken-route-conn", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "profile", AllowedLibs: `["lib"]`, IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, "{broken"); err != nil {
		t.Fatal(err)
	}
	rr := siloCall(s, session, "POST", "/api/v1/sync/poll-scan?source=silo", nil)
	if rr.Code != 500 || !strings.Contains(rr.Body.String(), "library routes") {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if checkpoint, err := db.GetSetting(ctx, "silo_playback_checkpoint_"+user.ID+"_"+conn.ID); err != nil || checkpoint != "" {
		t.Fatalf("invalid routes must retain the checkpoint: value=%q err=%v", checkpoint, err)
	}
}

func TestSiloConnectionRequiresExplicitProfileAndLibraryOptIn(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa_fixture" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v2/profiles":
			fmt.Fprint(w, `{"items":[{"id":"a","name":"Alice"},{"id":"b","name":"Bob"}]}`)
		case "/api/v2/user/libraries":
			if r.Header.Get("X-Profile-Id") == "" {
				t.Error("libraries read without a selected profile")
			}
			fmt.Fprint(w, `{"items":[{"id":"lib","name":"Series","type":"series"},{"id":"books","name":"Books","type":"ebooks"}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer source.Close()
	base := map[string]any{"server_url": source.URL, "api_key": "sa_fixture"}
	rr := siloCall(s, session, "POST", "/api/v1/integrations/silo/connect", base)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if conns, _ := db.GetConnectionsByUserID(ctx, user.ID); len(conns) != 0 {
		t.Fatal("profile discovery persisted an implicit user")
	}
	base["profile_id"] = "a"
	rr = siloCall(s, session, "POST", "/api/v1/integrations/silo/connect", base)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	conn, _ := s.siloConnection(ctx, user.ID)
	if conn == nil || conn.RemoteUserID != "a" || conn.AllowedLibs != "[]" || strings.Contains(conn.ServerToken, "sa_fixture") {
		t.Fatalf("unsafe saved connection: %+v", conn)
	}
	oldID := conn.ID
	for _, bad := range []string{"unknown", "books"} {
		rr = siloCall(s, session, "POST", "/api/v1/integrations/silo/libraries", map[string]any{"libraries": []string{bad}})
		if rr.Code != 400 {
			t.Fatal("unverified library accepted", rr.Code)
		}
	}
	rr = siloCall(s, session, "POST", "/api/v1/integrations/silo/libraries", map[string]any{"libraries": []string{"lib"}})
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	oldRoutes, _ := json.Marshal(map[string][]string{model.LibraryRouteKey("silo", oldID, "lib"): {"trakt"}, model.LibraryRouteKey("plex", "other", "lib"): {"trakt"}})
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, string(oldRoutes)); err != nil {
		t.Fatal(err)
	}
	base["profile_id"] = "b"
	rr = siloCall(s, session, "POST", "/api/v1/integrations/silo/connect", base)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	conn, _ = s.siloConnection(ctx, user.ID)
	conns, _ := db.GetConnectionsByUserID(ctx, user.ID)
	if len(conns) != 1 || conn.ID == oldID || conn.RemoteUserID != "b" || conn.AllowedLibs != "[]" {
		t.Fatal("profile replacement retained the previous source scope")
	}
	rawRoutes, err := db.GetSetting(ctx, "sync_routing_"+user.ID)
	if err != nil {
		t.Fatal(err)
	}
	var routes map[string][]string
	if err := json.Unmarshal([]byte(rawRoutes), &routes); err != nil {
		t.Fatal(err)
	}
	if _, inherited := routes[model.LibraryRouteKey("silo", oldID, "lib")]; inherited || len(routes[model.LibraryRouteKey("plex", "other", "lib")]) != 1 {
		t.Fatal("changed profile inherited old routes or removed another source", rawRoutes)
	}
	if strings.Contains(rr.Body.String(), "sa_fixture") {
		t.Fatal("API key exposed in response")
	}
}

func TestSiloScanResumesBatchesWithoutRepeatingMembersAndHonorsWorkerRoutes(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	s.testScanPageBudget = 1
	failSecond := false
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("source server was mutated")
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("X-Profile-Id") != "profile-a" {
			t.Error("profile scope lost")
		}
		switch r.URL.Path {
		case "/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"lib","name":"Series","type":"series"}]}`)
		case "/api/v2/progress":
			if r.URL.Query().Get("library_id") != "lib" {
				t.Error("library scope lost")
			}
			if r.URL.Query().Get("cursor") == "second" {
				if failSecond {
					w.WriteHeader(503)
					return
				}
				fmt.Fprint(w, `{"items":[{"media_item_id":"ep2","completed":true,"updated_at":"2020-01-03T03:04:05.123456789Z"}],"page":{"has_more":false}}`)
			} else {
				fmt.Fprint(w, `{"items":[{"media_item_id":"ep1","completed":true,"updated_at":"2020-01-02T03:04:05Z"}],"page":{"has_more":true,"next_cursor":"second"}}`)
			}
		case "/api/v2/catalog/items/ep1", "/api/v2/catalog/items/ep2":
			n := 1
			if strings.HasSuffix(r.URL.Path, "ep2") {
				n = 2
			}
			fmt.Fprintf(w, `{"content_id":"ep%d","type":"episode","title":"Episode","series_id":"series","tvdb_id":"900%d","season_number":2,"episode_number":%d}`, n, n, n)
		case "/api/v2/catalog/items/series":
			fmt.Fprint(w, `{"content_id":"series","type":"series","title":"Show","tvdb_id":"100"}`)
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer source.Close()
	cipher, _ := crypto.Encrypt("sa_fixture", s.encKey)
	conn := &model.MediaConnection{ID: "silo-conn", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "profile-a", RemoteUsername: "Alice", AllowedLibs: `[]`, IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", IsEnabled: true, SyncShows: true, AccessToken: cipher, ClientID: "fixture"}); err != nil {
		t.Fatal(err)
	}
	key := model.LibraryRouteKey("silo", conn.ID, "lib")
	routes, _ := json.Marshal(map[string][]string{key: {"trakt"}})
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, string(routes)); err != nil {
		t.Fatal(err)
	}
	// A second page is initially unavailable. Completed first-page work is
	// durable, but no checkpoint may be confirmed before coverage is complete.
	rr := siloCall(s, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"status":"partial"`) {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if checkpoint, _ := db.GetSetting(ctx, "silo_playback_checkpoint_"+user.ID+"_"+conn.ID); checkpoint != "" {
		t.Fatal("partial scan advanced checkpoint")
	}
	stateKey := scanContinuationKey("silo", "full", user.ID, conn.ID)
	raw, _ := db.GetSetting(ctx, stateKey)
	var state scanContinuationState
	_ = json.Unmarshal([]byte(raw), &state)
	failSecond = true
	rr = siloCall(s, session, "POST", "/api/v1/sync/full-scan?source=silo&cursor="+state.NextCursor, nil)
	if rr.Code != 502 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	failSecond = false
	// A new Server over the same SQLite must resume durably without ?cursor.
	restarted := NewServer(s.cfg, db)
	restarted.testScanPageBudget = 3
	rr = siloCall(restarted, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"status":"completed"`) {
		t.Fatal(rr.Code, rr.Body.String())
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	members := map[int]int{}
	for _, item := range items {
		batch, err := db.GetHistoryBatch(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, ep := range batch {
			members[ep.Number]++
			if ep.WatchedAt == nil {
				t.Fatal("batch source date lost")
			}
		}
	}
	if members[1] != 1 || members[2] != 1 || len(items) != 2 {
		t.Fatalf("overlap replayed batch members: %v tasks=%d", members, len(items))
	}
	// Repeating a full scan after completion must not enqueue a different batch
	// containing those same members.
	rr = siloCall(restarted, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	items, _ = db.GetOutboxEvents(ctx, user.ID, 50, 0)
	if len(items) != 2 {
		t.Fatalf("repeated full scan duplicated saved episodes: %d", len(items))
	}
	checkpoint, _ := db.GetSetting(ctx, "silo_playback_checkpoint_"+user.ID+"_"+conn.ID)
	if checkpoint == "" {
		t.Fatal("complete coverage did not advance checkpoint")
	}
	dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, nil, nil, nil, nil, nil)
	if eligible, err := dispatcher.IsEligible(ctx, &items[0]); err != nil || !eligible {
		t.Fatalf("queued source not eligible: %v %v", eligible, err)
	}
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{}`); err != nil {
		t.Fatal(err)
	}
	if eligible, err := dispatcher.IsEligible(ctx, &items[0]); err != nil || eligible {
		t.Fatalf("disabled library route stayed eligible: %v %v", eligible, err)
	}
	// Scheduler must include Silo without callers adding a dedicated switch.
	restarted.launchScheduledScan(ctx, user, "poll", &sync.Map{})
	restarted.backgroundTasksWG.Wait()
}

func TestLibrarySourceRoutesKeepSameNamesSeparateAndWarnWithinOneUser(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	a := &model.MediaConnection{ID: "plex-a", UserID: user.ID, ServerType: "plex"}
	b := &model.MediaConnection{ID: "silo-b", UserID: user.ID, ServerType: "silo"}
	ak, bk := model.LibraryRouteKey(a.ServerType, a.ID, "1"), model.LibraryRouteKey(b.ServerType, b.ID, "1")
	raw, _ := json.Marshal(map[string][]string{"Anime": {"simkl"}, ak: {"trakt"}, bk: {}})
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, string(raw))
	if got := s.FilterTrackersForConnection(ctx, a, "Anime", "1", true, []string{"simkl", "trakt"}); len(got) != 1 || got[0] != "trakt" {
		t.Fatalf("Plex scoped route ignored: %v", got)
	}
	if got := s.FilterTrackersForConnection(ctx, b, "Anime", "1", true, []string{"simkl", "trakt"}); len(got) != 0 {
		t.Fatalf("Silo inherited another Anime route: %v", got)
	}
	libs := []RoutedLibrary{{Name: "Anime", ID: "1", Server: "plex", ConnectionID: a.ID, Trackers: []string{"trakt"}}, {Name: "Anime", ID: "1", Server: "silo", ConnectionID: b.ID, Trackers: []string{"trakt"}}}
	if warnings := librarySourceWarnings(libs); len(warnings) != 1 || warnings[0].Kind != "same_name" {
		t.Fatalf("missing overlap warning: %+v", warnings)
	}
	libs[1].Trackers = nil
	if warnings := librarySourceWarnings(libs); len(warnings) != 0 {
		t.Fatal("disabled route falsely warned")
	}
	// Legacy numeric library IDs still work until a scoped key is configured.
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, `{"1":["simkl"]}`)
	if got := s.FilterTrackersForConnection(ctx, a, "Renamed", "1", false, []string{"simkl"}); len(got) != 1 {
		t.Fatal("legacy ID route was lost")
	}
}

func TestSiloPollQueuesLiveObservationsWithoutHistoryBatchSuppression(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	now := time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339Nano)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"lib","name":"Anime","type":"series"}]}`)
		case "/api/v2/progress":
			fmt.Fprintf(w, `{"items":[{"media_item_id":"ep5","completed":true,"updated_at":%q}],"page":{"has_more":false}}`, now)
		case "/api/v2/catalog/items/ep5":
			fmt.Fprint(w, `{"content_id":"ep5","type":"episode","series_id":"ser1","season":1,"episode":5,"season_number":1,"episode_number":5,"title":"Episode 5"}`)
		case "/api/v2/catalog/items/ser1":
			fmt.Fprint(w, `{"content_id":"ser1","type":"series","title":"Polled Anime","tvdb_id":"999111","year":2026}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	cipher, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "poll-live-conn", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "profile", AllowedLibs: `["lib"]`, IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "simkl-poll", UserID: user.ID, Tracker: "simkl", IsEnabled: true, SyncShows: true, SyncAnime: true, AccessToken: cipher, ClientID: "fixture"}); err != nil {
		t.Fatal(err)
	}
	routes, _ := json.Marshal(map[string][]string{model.LibraryRouteKey("silo", conn.ID, "lib"): {"simkl"}})
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, string(routes)); err != nil {
		t.Fatal(err)
	}
	rr := siloCall(s, session, "POST", "/api/v1/sync/poll-scan?source=silo", nil)
	if rr.Code != 200 {
		t.Fatalf("poll-scan: %d %s", rr.Code, rr.Body.String())
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 outbox item, got %+v err=%v", items, err)
	}
	batch, err := db.GetHistoryBatch(ctx, items[0].ID)
	if err != nil || len(batch) != 0 {
		t.Fatalf("expected live poll observation without single-item history batch, got batch=%+v err=%v", batch, err)
	}
	obs, err := db.GetPlaybackObservation(ctx, items[0].ID)
	if err != nil || obs == nil || obs.Historical {
		t.Fatalf("expected Historical=false on live Silo poll observation, got %+v err=%v", obs, err)
	}
}
