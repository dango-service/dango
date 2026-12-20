package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

func durableScopeFixture(t *testing.T, s *Server, user *model.User) model.WatchlistScope {
	t.Helper()
	scope := model.WatchlistScope{UserID: user.ID, Provider: "future-list", ConnectionID: "future-connection", ProfileID: "explicit-profile", ServerURL: "http://fixture.test"}
	if err := s.db.UpsertConnection(context.Background(), &model.MediaConnection{ID: scope.ConnectionID, UserID: user.ID, ServerType: scope.Provider, ServerURL: scope.ServerURL, RemoteUserID: scope.ProfileID, WebhookSecret: "future-secret", AllowedLibs: "[]", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	return scope
}

func durableEntry(native, kind, provider, id string) contracts.WatchlistEntry {
	return contracts.WatchlistEntry{SourceEntryID: native, Title: "Title " + native, Year: 2026, MediaType: contracts.MediaType(kind), State: contracts.WatchlistActive, ProviderIDs: []contracts.WatchlistIdentifier{{Provider: provider, ID: id}}}
}

func durableCount(t *testing.T, db *database.DB, table string) int {
	t.Helper()
	var count int
	if err := db.SQLDB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestDurableWatchlistCoordinatorLocalOnlyResumeAfterServerRestart(t *testing.T) {
	ctx := context.Background()
	s, db, user, _ := setupTestServer(t)
	scope := durableScopeFixture(t, s, user)
	seen := map[string]int{}
	reader := &futureWatchlistModule{read: func(_ context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		seen[req.Cursor]++
		switch req.Cursor {
		case "":
			return contracts.WatchlistPage{HasMore: true, NextCursor: "external", SkippedEntries: 1}, nil
		case "external":
			return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{durableEntry("external:movie:100", "movie", "tmdb", "100")}, HasMore: true, NextCursor: "last"}, nil
		case "last":
			return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{durableEntry("external:show:100", "show", "tmdb", "100")}}, nil
		default:
			return contracts.WatchlistPage{}, fmt.Errorf("bad cursor %q", req.Cursor)
		}
	}}
	if err := s.ProviderRegistry().RegisterLibrary(reader); err != nil {
		t.Fatal(err)
	}
	policy := durableWatchlistPolicy{PageBudget: 1}
	r, err := s.importDurableWatchlist(ctx, user, scope, reader, policy)
	if err != nil || !r.HasMore || r.Checked != 1 || r.Created != 0 {
		t.Fatal(r, err)
	}
	db.Close()
	db, err = database.Open(s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s = NewServer(s.cfg, db)
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, policy)
	if err != nil || !r.HasMore || r.Created != 1 {
		t.Fatal(r, err)
	}
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, policy)
	if err != nil || r.HasMore || r.Created != 1 {
		t.Fatal(r, err)
	}
	if seen[""] != 1 || seen["external"] != 1 || seen["last"] != 1 || durableCount(t, db, "library_entries") != 2 || durableCount(t, db, "sync_outbox") != 0 {
		t.Fatal("durable continuation or local-only policy failed", seen)
	}
	// A completed new scan may rediscover entries, without recreating them.
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{PageBudget: 5})
	if err != nil || r.Created != 0 || r.Queued != 0 {
		t.Fatal(r, err)
	}
}

func TestDurableWatchlistCoordinatorMappedPartAndExplicitDestinations(t *testing.T) {
	ctx := context.Background()
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	scope := durableScopeFixture(t, s, user)
	plexWatchlistFixture(t, s, user)
	reader := &futureWatchlistModule{read: func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{durableEntry("native-series", "show", "tvdb", "100"), durableEntry("film", "movie", "tmdb", "999")}}, nil
	}}
	auth, _ := db.GetTrackerAuth(ctx, user.ID, "trakt")
	auth.SyncShows = true
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatal(err)
	}
	s.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `[{"type":"show","show":{"ids":{"trakt":400}}}]`
		if strings.Contains(r.URL.Path, "/tmdb/") {
			body = `[{"type":"movie","movie":{"ids":{"trakt":900}}}]`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	policy := durableWatchlistPolicy{Trackers: []string{"anilist", "myanimelist", "simkl", "trakt"}}
	r, err := s.importDurableWatchlist(ctx, user, scope, reader, policy)
	if err != nil || r.Created != 2 || r.Queued != 5 {
		t.Fatal(r, err)
	}
	var anilist int
	if err := db.SQLDB().QueryRow(`SELECT anilist_id FROM library_entries WHERE media_type='anime'`).Scan(&anilist); err != nil || anilist != 200 {
		t.Fatal("import selected the wrong anime part", anilist, err)
	}
	var diagnostic string
	if err := db.SQLDB().QueryRow(`SELECT diagnostic FROM watchlist_origins WHERE source_entry_id='film'`).Scan(&diagnostic); err != nil || !strings.Contains(diagnostic, "unsupported") {
		t.Fatal(diagnostic, err)
	}
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, policy)
	if err != nil || r.Created != 0 || r.Queued != 0 {
		t.Fatal("reimport duplicated intent", r, err)
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if (item.MediaType != "plan_anime" && !(item.Tracker == "trakt" && item.MediaType == "plan_movie")) || item.EpisodeNumber != 0 || item.SeasonNumber != 0 {
			t.Fatal("watchlist became playback", item)
		}
		obs, err := db.GetPlaybackObservation(ctx, item.ID)
		if err != nil || obs != nil {
			t.Fatal(obs, err)
		}
	}
	if _, err := db.SQLDB().Exec(`DELETE FROM sync_outbox`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.importDurableWatchlist(ctx, user, scope, reader, policy); err != nil {
		t.Fatal(err)
	}
	if durableCount(t, db, "sync_outbox") != 0 {
		t.Fatal("pruned queue lost durable intent")
	}
}

func TestDurableWatchlistCoordinatorReviewCanBeApprovedAndRejectedThroughAPI(t *testing.T) {
	ctx := context.Background()
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	scope := durableScopeFixture(t, s, user)
	unknown := durableEntry("unknown", "show", "", "")
	unknown.ProviderIDs = nil
	reader := &futureWatchlistModule{read: func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{unknown}}, nil
	}}
	r, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{})
	if err != nil || r.Reviews != 1 {
		t.Fatal(r, err)
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 1 {
		t.Fatal(reviews, err)
	}
	call := func(action, body string) *httptest.ResponseRecorder {
		req := authenticatedRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/"+action, session, strings.NewReader(body))
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		return rr
	}
	if rr := call("approve", `{"target_id":"not-a-catalog-id"}`); rr.Code != 400 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if rr := call("approve", `{"target_id":"tmdb:700"}`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if durableCount(t, db, "library_entries") != 1 || durableCount(t, db, "sync_outbox") != 0 {
		t.Fatal("local review approval did not resume a local import")
	}
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{})
	if err != nil || r.Reviews != 0 || r.Created != 0 {
		t.Fatal("source did not reuse accepted identity", r, err)
	}
	unknown.SourceEntryID = "reject-me"
	unknown.ProviderIDs = []contracts.WatchlistIdentifier{{Provider: "tmdb", ID: "800"}}
	unknown.State = contracts.WatchlistNeedsReview
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{})
	if err != nil || r.Reviews != 1 {
		t.Fatal(r, err)
	}
	reviews, err = db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 1 {
		t.Fatal(reviews, err)
	}
	if rr := call("reject", `{}`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	unknown.SourceEntryID = "arrived-after-rejection"
	unknown.State = contracts.WatchlistActive
	r, err = s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{})
	if err != nil || r.Reviews != 0 || r.Created != 0 {
		t.Fatal("rejected item resurrected with another native key", r, err)
	}
}

func TestDurableWatchlistCoordinatorRetainsCursorOnIncompleteOrFailedPage(t *testing.T) {
	for _, failure := range []string{"read", "incomplete", "cancel", "persistence"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			scope := durableScopeFixture(t, s, user)
			fail := true
			firstReads := 0
			reader := &futureWatchlistModule{read: func(_ context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
				if req.Cursor == "" {
					firstReads++
					return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{durableEntry("first", "movie", "tmdb", "100")}, HasMore: true, NextCursor: "second"}, nil
				}
				if fail {
					switch failure {
					case "read":
						return contracts.WatchlistPage{}, errors.New("HTTP 429 Retry-After")
					case "cancel":
						return contracts.WatchlistPage{}, context.Canceled
					case "incomplete":
						return contracts.WatchlistPage{IncompleteCoverage: true}, nil
					}
				}
				return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{durableEntry("second", "movie", "tmdb", "200")}}, nil
			}}
			if _, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{PageBudget: 1}); err != nil {
				t.Fatal(err)
			}
			if failure == "persistence" {
				if _, err := db.SQLDB().Exec(`CREATE TRIGGER deny_import BEFORE INSERT ON library_entries BEGIN SELECT RAISE(ABORT,'audit insert denied'); END`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{}); err == nil {
				t.Fatal("failed page reported success")
			}
			if durableCount(t, db, "library_entries") != 1 {
				t.Fatal("failed page committed a partial entry")
			}
			if failure == "persistence" {
				if _, err := db.SQLDB().Exec(`DROP TRIGGER deny_import`); err != nil {
					t.Fatal(err)
				}
			}
			fail = false
			r, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{})
			if err != nil || r.Created != 1 || r.HasMore || firstReads != 1 {
				t.Fatal("retry did not resume failing page", r, err, firstReads)
			}
		})
	}
}

func TestDurableWatchlistCoordinatorSerializesConcurrentScans(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	scope := durableScopeFixture(t, s, user)
	entered, release := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	reader := &futureWatchlistModule{read: func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		if reads.Add(1) == 1 {
			close(entered)
			<-release
		}
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{durableEntry("one", "movie", "tmdb", "100")}}, nil
	}}
	finished := make(chan error, 1)
	go func() {
		_, err := s.importDurableWatchlist(context.Background(), user, scope, reader, durableWatchlistPolicy{})
		finished <- err
	}()
	<-entered
	_, err := s.importDurableWatchlist(context.Background(), user, scope, reader, durableWatchlistPolicy{})
	close(release)
	if !errors.Is(err, database.ErrWatchlistBusy) {
		t.Fatal("concurrent scan read the same page", err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 1 || durableCount(t, db, "library_entries") != 1 {
		t.Fatal("concurrent import duplicated work")
	}
}

func TestDurableWatchlistApprovalIsAtomicAndKeepsAcceptedIdentityOnRescan(t *testing.T) {
	ctx := context.Background()
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	scope := durableScopeFixture(t, s, user)
	plexWatchlistFixture(t, s, user)
	unknown := durableEntry("needs-review", "anime", "", "")
	unknown.ProviderIDs = nil
	unknown.State = contracts.WatchlistNeedsReview
	reader := &futureWatchlistModule{read: func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{unknown}}, nil
	}}
	if r, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{}); err != nil || r.Reviews != 1 {
		t.Fatal(r, err)
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 1 {
		t.Fatal(reviews, err)
	}
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER deny_approval BEFORE UPDATE OF status ON user_reviews BEGIN SELECT RAISE(ABORT,'audit approval denied'); END`); err != nil {
		t.Fatal(err)
	}
	approve := func() *httptest.ResponseRecorder {
		req := authenticatedRequest("POST", "/api/v1/review/"+reviews[0].ID+"/approve", session, strings.NewReader(`{"target_id":"mal:300"}`))
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		return rr
	}
	if rr := approve(); rr.Code != 500 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if durableCount(t, db, "library_entries") != 0 || durableCount(t, db, "watchlist_works") != 0 {
		t.Fatal("failed approval leaked a local entry")
	}
	if _, err := db.SQLDB().Exec(`DROP TRIGGER deny_approval`); err != nil {
		t.Fatal(err)
	}
	if rr := approve(); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	// The unchanged source still says needs_review and has no IDs. The user's
	// accepted MAL part must remain authoritative when destinations are enabled.
	r, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{Trackers: []string{"anilist", "myanimelist", "simkl"}})
	if err != nil || r.Reviews != 0 || r.Created != 0 || r.Queued != 3 {
		t.Fatal("accepted identity was ignored on rescan", r, err)
	}
	if durableCount(t, db, "library_entries") != 1 || durableCount(t, db, "watchlist_intents") != 3 {
		t.Fatal("accepted part duplicated or failed to resume")
	}
}

func TestDurableWatchlistSiloReaderImportsBothListsWithoutTrackerWrites(t *testing.T) {
	ctx := context.Background()
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	var calls atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.Header.Get("X-Profile-Id") != "profile" {
			t.Error("wrong method or profile", r.Method, r.Header)
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/api/v2/capabilities/personal-lists":
			fmt.Fprint(w, `{"membership_supported":true,"revision":"fixture","state":"available","allowed":true}`)
		case "/api/v2/watchlist":
			fmt.Fprint(w, `{"items":[{"content_id":"native-film","type":"movie","title":"Available film","status":"matched","tmdb_id":"100","added_at":"1990-01-01T00:00:00Z"}]}`)
		case "/api/v2/watchlist/titles":
			fmt.Fprint(w, `{"items":[{"media_type":"movie","tmdb_id":100,"title":"External film","status":"active","added_at":"2026-01-01T00:00:00Z"},{"media_type":"series","tmdb_id":100,"title":"External series","status":"active","added_at":"2026-01-02T00:00:00Z"}]}`)
		default:
			t.Error("watchlist reader used playback/library or write endpoint", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer native.Close()
	scope := model.WatchlistScope{UserID: user.ID, Provider: "silo", ConnectionID: "silo-test", ProfileID: "profile", ServerURL: native.URL}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: scope.ConnectionID, UserID: user.ID, ServerType: "silo", ServerURL: native.URL, RemoteUserID: "profile", WebhookSecret: "silo-test", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	mod, ok := s.ProviderRegistry().GetLibrary("silo")
	if !ok {
		t.Fatal("missing Silo module")
	}
	conn, err := mod.OpenConnection(ctx, contracts.ConnectionBinding{UserID: user.ID, ConnectionID: scope.ConnectionID, ProfileID: "profile", ServerURL: native.URL, Token: "sa_fixture"})
	if err != nil {
		t.Fatal(err)
	}
	reader, ok := conn.(contracts.WatchlistReader)
	if !ok {
		t.Fatal("missing reader")
	}
	r, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{})
	if err != nil || r.Created != 2 || r.Queued != 0 || r.HasMore || calls.Load() != 4 {
		t.Fatal(r, err, calls.Load())
	}
	if durableCount(t, db, "watchlist_origins") != 3 || durableCount(t, db, "sync_outbox") != 0 {
		t.Fatal("native lists lost provenance or generated tracker writes")
	}
}

func TestWatchlistTrackerCategoryReachesLibrary(t *testing.T) {
	ctx := t.Context()
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	plexWatchlistFixture(t, s, user)
	for _, tc := range []struct {
		tracker, id, body string
	}{
		{"trakt", "771", `[{"type":"show","show":{"ids":{"trakt":91},"genres":["animation","anime"]}}]`},
		{"simkl", "772", `[{"type":"anime","ids":{"simkl":92}}]`},
	} {
		t.Run(tc.tracker, func(t *testing.T) {
			auth, err := db.GetTrackerAuth(ctx, user.ID, tc.tracker)
			if err != nil {
				t.Fatal(err)
			}
			auth.SyncShows = true
			if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
				t.Fatal(err)
			}
			s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tc.tracker == "trakt" && (r.URL.Query().Get("extended") != "full" || r.URL.Query().Get("type") != "show") {
					t.Fatalf("missing show metadata: %v", r.URL)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
			})})
			entry := model.WatchlistImportEntry{MediaType: "show", RequestedTrackers: []string{tc.tracker}}
			source := durableEntry("native-"+tc.id, "show", "tvdb", tc.id)
			if tc.tracker == "trakt" {
				err = s.enrichWatchlistTraktIdentity(ctx, user.ID, &entry, source)
			} else {
				err = s.enrichWatchlistSimklIdentity(ctx, user.ID, &entry, source)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertLibraryEntry(ctx, &model.LibraryEntry{UserID: user.ID, MediaType: "show", Title: "Series " + tc.id, TVDBID: &tc.id}); err != nil {
				t.Fatal(err)
			}
			rows, _, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "anime", Search: "Series " + tc.id, CatalogCategories: true})
			if err != nil || len(rows) != 1 || rows[0].LibraryCategory != "anime" {
				t.Fatalf("missing anime category: rows=%+v err=%v", rows, err)
			}
		})
	}
}

func TestWatchlistExpiredSimklImportsLocallyWithoutAbortingPage(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	scope := durableScopeFixture(t, s, user)
	cipher, err := crypto.Encrypt("tok", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	authSimkl := &model.TrackerAuth{ID: "simkl-auth", UserID: user.ID, Tracker: "simkl", IsEnabled: true, SyncShows: true, SyncAnime: true, ClientID: "simkl-cid", AccessToken: cipher}
	authTrakt := &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", IsEnabled: true, SyncShows: true, SyncAnime: true, ClientID: "trakt-cid", AccessToken: cipher}
	if err := db.UpsertTrackerAuth(ctx, authSimkl); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, authTrakt); err != nil {
		t.Fatal(err)
	}
	s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Host, "simkl") {
			return &http.Response{StatusCode: 401, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_token"}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`[{"type":"movie","movie":{"ids":{"trakt":888}}}]`)), Request: r}, nil
	})})

	reader := &futureWatchlistModule{read: func(_ context.Context, _ contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{{SourceEntryID: "ext:dune3", Title: "Dune: Part Three", Year: 2026, MediaType: contracts.MediaTypeMovie, State: contracts.WatchlistActive, ProviderIDs: []contracts.WatchlistIdentifier{{Provider: "tmdb", ID: "1170608"}}}}}, nil
	}}
	if err := s.ProviderRegistry().RegisterLibrary(reader); err != nil {
		t.Fatal(err)
	}
	res, err := s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{Trackers: []string{"simkl", "trakt"}, Revision: 0})
	if err != nil {
		t.Fatalf("expired simkl must not abort watchlist import: %v", err)
	}
	if res.Created != 1 || res.Queued != 1 {
		t.Fatalf("expected 1 local creation and 1 healthy tracker queued, got %+v", res)
	}
	updatedSimkl, err := db.GetTrackerAuth(ctx, user.ID, "simkl")
	if err != nil || strings.TrimSpace(updatedSimkl.AuthError) == "" {
		t.Fatalf("expected persisted auth_error on simkl after 401, got %+v err=%v", updatedSimkl, err)
	}
}
