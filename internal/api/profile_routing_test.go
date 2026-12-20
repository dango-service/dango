package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	trackersync "github.com/dango-service/dango/internal/sync"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestLocalProfilesRouteDirectActivityIndependently(t *testing.T) {
	server, db, _, admin := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	call := func(token, path string, body any, code int) *httptest.ResponseRecorder {
		t.Helper()
		resp := siloCall(server, token, "POST", path, body)
		if resp.Code != code {
			t.Fatalf("%s: %d %s", path, resp.Code, resp.Body.String())
		}
		return resp
	}
	profiles := []struct{ name, tracker string }{{"alice", "myanimelist"}, {"bob", "anilist"}}
	for _, profile := range profiles {
		created := call(admin, "/api/v1/admin/users", map[string]string{"username": profile.name}, 200)
		var account struct {
			Temporary string `json:"temporary_password"`
		}
		if err := json.Unmarshal(created.Body.Bytes(), &account); err != nil {
			t.Fatal(err)
		}
		login := func(pass string) string {
			resp := call("", "/api/v1/auth/login", map[string]string{"username": profile.name, "password": pass}, 200)
			for _, cookie := range resp.Result().Cookies() {
				if cookie.Name == auth.SessionCookieName {
					return cookie.Value
				}
			}
			t.Fatal("missing session cookie")
			return ""
		}
		session := login(account.Temporary)
		call(session, "/api/v1/user/password", map[string]string{"old_password": account.Temporary, "new_password": "fixture-personal-pass"}, 200)
		session = login("fixture-personal-pass")
		generated := call(session, "/api/v1/user/tokens", map[string]string{"name": "reader"}, 200)
		var token struct{ Token string }
		if err := json.Unmarshal(generated.Body.Bytes(), &token); err != nil || token.Token == "" {
			t.Fatal("missing personal token")
		}
		user, err := db.GetUserByUsername(ctx, profile.name)
		if err != nil || user == nil || user.PlexUser != "" {
			t.Fatal("local account creation assigned a server identity")
		}
		for _, name := range []string{"myanimelist", "anilist"} {
			secret, err := crypto.Encrypt("tracker-fixture", server.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: user.ID + name, UserID: user.ID, Tracker: name, AccessToken: secret, IsEnabled: true, SyncAnime: true}); err != nil {
				t.Fatal(err)
			}
		}
		call(session, "/api/v1/sync/routing", map[string]any{"routing": map[string][]string{database.ReadingRoutingKey: {profile.tracker}, database.AnimeAPIRoutingKey: {profile.tracker}}}, 200)
		body := map[string]any{"title": "One novel", "chapter": 170, "media_type": "novel", "identifiers": map[string]int{"mal": 162032}}
		call(token.Token, "/api/v1/scrobble", body, 202)
		if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "server-" + profile.name, UserID: user.ID, ServerType: "jellyfin", ServerURL: "https://same.example", RemoteUserID: "remote-" + profile.name, WebhookSecret: "webhook-" + profile.name, IsActive: true}); err != nil {
			t.Fatal(err)
		}
		repeated := call(token.Token, "/api/v1/scrobble/reading", body, 202)
		var receipt struct{ Status string }
		if json.Unmarshal(repeated.Body.Bytes(), &receipt) != nil || receipt.Status != "unchanged" {
			t.Fatalf("retried alias: %s", repeated.Body.String())
		}
		call(token.Token, "/api/v1/scrobble", map[string]any{"media_type": "novel", "title": "Empty", "chapter": 1, "trackers": []string{}}, 400)
		call(token.Token, "/api/v1/scrobble", map[string]any{"media_type": "novel", "title": "Other", "chapter": 1, "identifiers": map[string]int{"mal": 100}, "trackers": []string{"trakt"}}, 409)
		call(token.Token, "/api/v1/scrobble", map[string]any{"media_type": "anime", "title": "Direct anime", "episode": 2, "identifiers": map[string]int{"mal": 999}}, 202)
		for _, id := range []int{123, 456} {
			call(token.Token, "/api/v1/scrobble", map[string]any{"title": "Same name", "media_type": "anime", "episode": 1, "identifiers": map[string]int{"mal": id}}, 202)
		}
		call(session, "/api/v1/sync/routing", map[string]any{"route_updates": map[string][]string{database.AnimeAPIRoutingKey: {}}}, 200)
		pending, err := server.outboxRepo.FetchPending(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		checked := 0
		worker := trackersync.NewMultiDispatcher(db, server.encKey, nil, nil, nil, nil, nil)
		for i := range pending {
			item := &pending[i]
			if item.UserID != user.ID {
				continue
			}
			allowed, err := worker.IsEligible(ctx, item)
			if err != nil || allowed != (item.MediaType == "novel") {
				t.Fatalf("worker route for %s: %v %v", item.MediaType, allowed, err)
			}
			checked++
		}
		if checked != 4 {
			t.Fatalf("expected four pending operations for %s, got %d", profile.name, checked)
		}
		var total, intended, direct int
		err = db.SQLDB().QueryRowContext(ctx, `SELECT count(*),sum(tracker=?),sum(idempotency_key LIKE ? ) FROM sync_outbox o WHERE user_id=?`, profile.tracker, model.DirectVideoKeyPrefix+"%", user.ID).Scan(&total, &intended, &direct)
		if err != nil || total != 4 || intended != 4 || direct != 3 {
			t.Fatalf("%s: total=%d intended=%d direct=%d error=%v", profile.name, total, intended, direct, err)
		}
	}
}

func TestDirectAnimeMovieRetainsFormatAcrossDestinations(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secret, err := crypto.Encrypt("tracker-fixture", server.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: user.ID + tracker, UserID: user.ID, Tracker: tracker, AccessToken: secret, ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
			t.Fatal(err)
		}
	}
	resp := siloCall(server, session, "POST", "/api/v1/scrobble", map[string]any{"title": "Film", "media_type": "anime", "video_format": "movie", "episode": 1, "identifiers": map[string]any{"tmdb_id": 1295026}, "trackers": []string{"anilist", "myanimelist", "simkl", "trakt"}})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("movie request: %d %s", resp.Code, resp.Body.String())
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(items) != 4 {
		t.Fatalf("events=%+v err=%v", items, err)
	}
	for _, item := range items {
		format, err := db.GetVideoFormat(ctx, item.ID)
		if err != nil || item.MediaType != "anime" || format != "movie" {
			t.Fatalf("%s category=%s format=%s err=%v", item.Tracker, item.MediaType, format, err)
		}
		if item.Tracker == "trakt" && item.MediaItemID != "tmdb:1295026" {
			t.Fatalf("wrong Trakt source ID: %s", item.MediaItemID)
		}
	}
	for _, body := range []map[string]any{
		{"title": "bad", "media_type": "movie", "video_format": "series", "episode": 1},
		{"title": "bad", "media_type": "manga", "video_format": "movie", "chapter": 1},
		{"title": "bad", "media_type": "anime", "episode": 1, "identifiers": map[string]any{"tmdb_id": 1.5}},
		{"title": "bad", "media_type": "anime", "episode": 1, "identifiers": map[string]any{"tmdb_id": 12, "tmdb": 13}},
		{"title": "bad", "media_type": "anime", "episode": 1, "watched_at": "2026-12-06T18:00:00Z"},
		{"title": "bad", "media_type": "anime", "episode": 1, "read_at": "2026-12-06T18:00:00Z"},
	} {
		resp := siloCall(server, session, "POST", "/api/v1/scrobble", body)
		if resp.Code != http.StatusUnprocessableEntity {
			t.Fatalf("conflicting format accepted: %d %s", resp.Code, resp.Body.String())
		}
	}
	special := siloCall(server, session, "POST", "/api/v1/scrobble", map[string]any{"title": "Special", "media_type": "anime", "video_format": "series", "season": 0, "episode": 2, "identifiers": map[string]int{"anilist_id": 21416}, "trackers": []string{"anilist"}})
	if special.Code != http.StatusAccepted {
		t.Fatalf("special rejected: %d %s", special.Code, special.Body.String())
	}
	var season int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT season_number FROM sync_outbox WHERE user_id=? AND series_title='Special'`, user.ID).Scan(&season); err != nil || season != 0 {
		t.Fatalf("special season=%d err=%v", season, err)
	}
}

func TestDirectAnimeMovieReachesTraktAsMovieThroughQueue(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secret, err := crypto.Encrypt("tracker-fixture", server.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-film", UserID: user.ID, Tracker: "trakt", AccessToken: secret, ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/search/tmdb/1295026":
			if r.URL.Query().Get("type") != "movie" {
				t.Errorf("wrong lookup type: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `[{"type":"movie","movie":{"title":"Film","year":2025,"ids":{"trakt":1234,"tmdb":1295026}}}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/sync/history/movies/1234":
			if writes == 0 {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `[{"id":42,"movie":{"ids":{"trakt":1234}}}]`)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/scrobble/stop":
			var input gotrakt.ScrobbleInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Movie == nil || input.Show != nil || input.Episode != nil {
				t.Errorf("wrong movie payload: %+v %v", input, err)
			}
			writes++
			fmt.Fprint(w, `{"action":"scrobble","id":42,"progress":100}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	response := siloCall(server, session, "POST", "/api/v1/scrobble", map[string]any{"title": "Film", "media_type": "anime", "video_format": "movie", "episode": 1, "year": 2025, "identifiers": map[string]any{"tmdb_id": 1295026}, "trackers": []string{"trakt"}})
	if response.Code != http.StatusAccepted {
		t.Fatalf("scrobble %d %s", response.Code, response.Body.String())
	}
	items, err := server.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending=%+v err=%v", items, err)
	}
	dispatcher := trackersync.NewMultiDispatcher(db, server.encKey, remote.Client(), nil, nil, []gotrakt.ClientOption{gotrakt.WithBaseURL(remote.URL)}, nil)
	if err := dispatcher.Dispatch(ctx, &items[0]); err != nil || writes != 1 {
		t.Fatalf("dispatch writes=%d err=%v", writes, err)
	}
}

func TestDirectVideoOccurrenceDeduplicatesRetriesAndPreservesNewPlays(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secret, err := crypto.Encrypt("tracker-fixture", server.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist", "simkl"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: user.ID + tracker, UserID: user.ID, Tracker: tracker, AccessToken: secret, ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
			t.Fatal(err)
		}
	}
	body := map[string]any{"title": "Fixture", "media_type": "anime", "video_format": "series", "season": 1, "episode": 1, "occurrence_id": "player-session-one", "identifiers": map[string]any{"mal_id": 52991}, "trackers": []string{"anilist", "myanimelist"}}
	first := siloCall(server, session, "POST", "/api/v1/scrobble", body)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	retry := siloCall(server, session, "POST", "/api/v1/scrobble", body)
	var receipt struct {
		Status string `json:"status"`
		Queued int    `json:"queued_tasks"`
	}
	if retry.Code != http.StatusAccepted || json.Unmarshal(retry.Body.Bytes(), &receipt) != nil || receipt.Status != "unchanged" || receipt.Queued != 0 {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body.String())
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(items) != 2 {
		t.Fatalf("events=%+v err=%v", items, err)
	}
	var firstAt *time.Time
	for _, item := range items {
		obs, err := db.GetPlaybackObservation(ctx, item.ID)
		if err != nil || obs == nil || obs.WatchedAt == nil || obs.Historical {
			t.Fatalf("observation=%+v err=%v", obs, err)
		}
		if firstAt == nil {
			firstAt = obs.WatchedAt
		} else if !firstAt.Equal(*obs.WatchedAt) {
			t.Fatal("destinations have different occurrence times")
		}
	}
	body["trackers"] = []string{"simkl"}
	later := siloCall(server, session, "POST", "/api/v1/scrobble", body)
	if later.Code != http.StatusAccepted || json.Unmarshal(later.Body.Bytes(), &receipt) != nil || receipt.Queued != 1 {
		t.Fatalf("later destination: %d %s", later.Code, later.Body.String())
	}
	items, err = db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Tracker == "simkl" {
			obs, err := db.GetPlaybackObservation(ctx, item.ID)
			if err != nil || obs == nil || obs.WatchedAt == nil || !firstAt.Equal(*obs.WatchedAt) {
				t.Fatalf("later destination lost original timestamp: %+v %v", obs, err)
			}
		}
	}
	body["trackers"] = []string{"anilist", "myanimelist"}
	body["episode"] = 2
	conflict := siloCall(server, session, "POST", "/api/v1/scrobble", body)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("different playback reused ID: %d %s", conflict.Code, conflict.Body.String())
	}
	body["episode"], body["occurrence_id"] = 1, "player-session-two"
	next := siloCall(server, session, "POST", "/api/v1/scrobble", body)
	if next.Code != http.StatusAccepted || json.Unmarshal(next.Body.Bytes(), &receipt) != nil || receipt.Queued != 2 {
		t.Fatalf("new playback: %d %s", next.Code, next.Body.String())
	}
}

func TestManagedPlexLinkUsesChildCredential(t *testing.T) {
	server, db, admin, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secret, err := crypto.Encrypt("owner-token", server.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.UpsertConnection(ctx, &model.MediaConnection{ID: "owner-connection", UserID: admin.ID, ServerType: "plex", ServerURL: "https://plex.example", ServerToken: secret, RemoteUserID: "1", RemoteUsername: "Owner", WebhookSecret: "owner-hook", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		if err := db.CreateUser(ctx, &model.User{ID: name, Username: name, Role: "member", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	server.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.Host != "plex.tv" || r.URL.Path != "/api/home/users/42/switch" || r.Header.Get("X-Plex-Token") != "owner-token" {
			t.Fatalf("unexpected Plex switch: %s", r.URL)
		}
		return watchlistResponse(r, `<user id="42" title="Child" restricted="1" authenticationToken="child-token"/>`), nil
	})}
	for i, name := range []string{"first", "second"} {
		response := siloCall(server, session, "POST", "/api/v1/admin/users/"+name+"/plex-home", map[string]int{"id": 42})
		if (i == 0 && response.Code != 200) || (i == 1 && response.Code != 409) {
			t.Fatalf("link %s: %s", name, response.Body.String())
		}
	}
	connections, err := db.GetConnectionsByUserID(ctx, "first")
	if err != nil || len(connections) != 1 {
		t.Fatal("missing managed connection", err)
	}
	child, err := crypto.Decrypt(connections[0].ServerToken, server.encKey)
	if err != nil || child != "child-token" || connections[0].RemoteUserID != "42" || connections[0].WebhookSecret == "owner-hook" {
		t.Fatal("incorrect managed binding")
	}
}

func TestPlaybackCheckpointFollowsBindingAndDestination(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	conn := model.MediaConnection{ID: "a", UserID: user.ID, ServerType: "jellyfin", ServerURL: "https://same.example", RemoteUserID: "remote", AllowedLibs: "[]"}
	trackers := []model.TrackerAuth{{Tracker: "trakt", IsEnabled: true, SyncShows: true}}
	load := func(auth []model.TrackerAuth) playbackCheckpoints {
		t.Helper()
		p, err := server.playbackCheckpoints(ctx, "test-playback", &conn, auth)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	check := func(auth []model.TrackerAuth, want string) {
		t.Helper()
		got, err := load(auth).load(ctx, db)
		if err != nil || got != want {
			t.Fatalf("watermark=%q want %q err=%v", got, want, err)
		}
	}
	if err := db.SetSetting(ctx, "test-playback", "99"); err != nil {
		t.Fatal(err)
	}
	check(trackers, "99")
	if err := load(trackers).save(ctx, db, 100); err != nil {
		t.Fatal(err)
	}
	conn.ServerToken = "rotated"
	check(trackers, "100")
	both := append(append([]model.TrackerAuth{}, trackers...), model.TrackerAuth{Tracker: "simkl", IsEnabled: true, SyncShows: true})
	check(both, "")
	check(trackers, "100")
	conn.RemoteUserID = "another-remote-user"
	check(trackers, "")
}
