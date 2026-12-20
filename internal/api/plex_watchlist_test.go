package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-plex"
)

func plexWatchlistFixture(t *testing.T, srv *Server, user *model.User) {
	t.Helper()
	ctx := context.Background()
	token, err := crypto.Encrypt("fixture-plex-token", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.db.UpsertConnection(ctx, &model.MediaConnection{ID: "plex-watchlist", UserID: user.ID, ServerType: "plex", IsActive: true,
		ServerURL: "http://offline-plex.fixture", ServerToken: token, RemoteUsername: "alice", WebhookSecret: "plex-watchlist-secret"}); err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
		if err := srv.db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker + "-fixture", UserID: user.ID, Tracker: tracker,
			IsEnabled: true, SyncAnime: true, ClientID: "fixture-client", AccessToken: token}); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0700); err != nil {
		t.Fatal(err)
	}
	data := `{"tvdb_show:100:s1":{"anilist:200":{"1-12":"1-12"},"mal:300":{"1-12":"1-12"},"simkl:400":{"1-12":"1-12"}},"tvdb_show:100:s2":{"anilist:201":{"1-12":"1-12"},"mal:301":{"1-12":"1-12"}},"tvdb_show:101:s1":{"anilist:202":{"1-12":"1-12"},"mal:302":{"1-12":"1-12"},"simkl:402":{"1-12":"1-12"}}}`
	if err := os.WriteFile(filepath.Join(dir, "mappings", "anime_mapping.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv.SetMappingsService(mappings.NewService(dir, nil))
	enablePlexWatchlistFixturePolicy(t, srv, user)
}

func enablePlexWatchlistFixturePolicy(t *testing.T, srv *Server, user *model.User) {
	t.Helper()
	ctx := context.Background()
	conn, err := srv.db.GetConnectionByID(ctx, "plex-watchlist", user.ID)
	if err != nil {
		t.Fatal(err)
	}
	scope := watchlistConnectionScope(user, conn)
	policy, err := srv.db.WatchlistPolicy(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled = true
	policy.AnimeOnly = true
	policy.Trackers = []string{"anilist", "myanimelist", "simkl"}
	tx, err := srv.db.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.SaveWatchlistPolicyTx(ctx, tx, user.ID, policy); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func watchlistResponse(req *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

func TestPlexWatchlistImportsMappedAnimeAndDeduplicates(t *testing.T) {
	srv, db, user, session := setupTestServer(t)
	defer db.Close()
	plexWatchlistFixture(t, srv, user)
	requests := 0
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "plex.tv":
			if req.URL.Path == "/api/v2/home/users" {
				return watchlistResponse(req, `{"users":[{"id":123,"username":"alice","admin":true}]}`), nil
			}
			return watchlistResponse(req, `{"id":123,"username":"alice"}`), nil
		case "discover.provider.plex.tv":
			requests++
			if req.Header.Get("X-Plex-Token") != "fixture-plex-token" {
				t.Error("watchlist did not use the connected user's token")
			}
			if req.Header.Get("X-Plex-Container-Start") == "0" {
				return watchlistResponse(req, `{"MediaContainer":{"totalSize":3,"size":1,"Metadata":[{"ratingKey":"cloud1","guid":"plex://show/cloud1","type":"show","title":"Mapped anime","Guid":[{"id":"tvdb://100"}]}]}}`), nil
			}
			if req.Header.Get("X-Plex-Container-Start") == "1" {
				return watchlistResponse(req, `{"MediaContainer":{"totalSize":3,"size":2,"Metadata":[{"ratingKey":"cloud2","guid":"plex://show/cloud2","type":"show","title":"Unmapped animation","Genre":[{"tag":"Animation"}],"Guid":[{"id":"tvdb://999"}]},{"ratingKey":"cloud3","guid":"plex://movie/cloud3","type":"movie","title":"Unmapped film","Guid":[{"id":"imdb://tt999"}]}]}}`), nil
			}
		default:
			t.Errorf("unexpected request outside Plex cloud: %s", req.URL)
		}
		return watchlistResponse(req, `{}`), nil
	})})
	req := authenticatedRequest(http.MethodPost, "/api/v1/sync/watchlist", session, strings.NewReader(`{"title":"ignored manual title","anilist_id":9999}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync returned %d: %s", rec.Code, rec.Body.String())
	}
	var result watchlistSyncResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Checked != 3 || result.Queued != 3 || result.Skipped != 2 || requests != 2 {
		t.Fatalf("result=%+v, page requests=%d", result, requests)
	}
	events, err := db.GetOutboxEvents(context.Background(), user.ID, 10, 0)
	if err != nil || len(events) != 3 {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	want := map[string]string{"anilist": "anilist:200", "myanimelist": "mal:300", "simkl": "simkl:400"}
	for _, event := range events {
		if event.MediaType != "plan_anime" || event.EpisodeNumber != 0 || event.MediaItemID != "anilist:200" || event.TargetMediaID != want[event.Tracker] {
			t.Fatalf("wrong planning event (or season selected): %+v", event)
		}
		if got := formatEventItem(event)["server"]; got != "Plex Watchlist" {
			t.Fatalf("event source = %v", got)
		}
	}
	result, err = srv.syncPlexWatchlist(context.Background(), user)
	if err != nil || result.Queued != 0 {
		t.Fatalf("repeat import=%+v err=%v", result, err)
	}
	for _, event := range events {
		if err := srv.outboxRepo.MarkCompleted(context.Background(), event.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SQLDB().Exec(`DELETE FROM sync_outbox`); err != nil {
		t.Fatal(err)
	}
	result, err = srv.syncPlexWatchlist(context.Background(), user)
	if err != nil || result.Queued != 0 {
		t.Fatalf("archived plan imported twice: %+v %v", result, err)
	}
}

func TestPlexWatchlistRefusesDifferentProfile(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()
	plexWatchlistFixture(t, srv, user)
	cloudRequests := 0
	srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "plex.tv" {
			cloudRequests++
		}
		if req.URL.Path == "/api/v2/home/users" {
			return watchlistResponse(req, `{"users":[{"id":999,"username":"alice"}]}`), nil
		}
		return watchlistResponse(req, `{"id":123,"username":"owner"}`), nil
	})})
	if _, err := srv.syncPlexWatchlist(context.Background(), user); err == nil || !strings.Contains(err.Error(), "selected profile") {
		t.Fatalf("profile mismatch not rejected: %v", err)
	}
	if cloudRequests != 0 {
		t.Fatal("read another account's cloud watchlist")
	}
}

func TestPlexWatchlistDoesNotDemoteProgress(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	plexWatchlistFixture(t, srv, user)
	aniID, malID := 200, 300
	entry := &model.LibraryEntry{UserID: user.ID, Title: "Mapped anime", MediaType: "anime", AniListID: &aniID, MALID: &malID, Progress: 7, Status: "CURRENT"}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	count, err := srv.enqueuePlexWatchlistAnime(ctx, user.ID, plex.MetadataItem{Title: entry.Title}, watchlistAnimeIDs{AniList: 200, MAL: 300, Simkl: 400})
	if err != nil || count != 0 {
		t.Fatalf("existing progress queued a plan: %d %v", count, err)
	}
	stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil || stored.Progress != 7 || stored.Status != "CURRENT" {
		t.Fatalf("watchlist demoted library state: %+v %v", stored, err)
	}
}

func TestPlexWatchlistRejectsConflictingIDsAndMovieNamespace(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()
	plexWatchlistFixture(t, srv, user)
	for _, tc := range []struct {
		name     string
		item     plex.MetadataItem
		conflict bool
	}{
		{name: "conflicting mapped providers", conflict: true, item: plex.MetadataItem{Type: "show", Guids: []plex.Guid{{ID: "tvdb://100"}, {ID: "tvdb://101"}}}},
		{name: "conflicting native providers", conflict: true, item: plex.MetadataItem{Type: "show", Guids: []plex.Guid{{ID: "anilist://200"}, {ID: "mal://302"}}}},
		{name: "movie does not use TVDB show", item: plex.MetadataItem{Type: "movie", Guids: []plex.Guid{{ID: "tvdb://100"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids, err := srv.watchlistAnimeIDs(tc.item)
			if tc.conflict && err == nil {
				t.Fatalf("accepted conflicting IDs: %+v", ids)
			}
			if !tc.conflict && tc.item.Type == "movie" && (ids.AniList > 0 || ids.MAL > 0) {
				t.Fatalf("movie matched an unrelated TV entry: %+v", ids)
			}
		})
	}
}
