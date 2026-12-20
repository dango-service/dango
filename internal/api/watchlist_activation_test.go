package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	syncpkg "github.com/dango-service/dango/internal/sync"
)

type watchlistActivationFixture struct {
	s        *Server
	db       *database.DB
	user     *model.User
	session  string
	scope    model.WatchlistScope
	reads    atomic.Int32
	fail     atomic.Bool
	slowHook func()
}

func newWatchlistActivationFixture(t *testing.T) *watchlistActivationFixture {
	t.Helper()
	s, db, user, session := setupTestServer(t)
	t.Cleanup(func() { db.Close() })
	f := &watchlistActivationFixture{s: s, db: db, user: user, session: session}
	plexWatchlistFixture(t, s, user)
	if _, err := db.SQLDB().Exec(`UPDATE user_connections SET is_active=0 WHERE server_type='plex'`); err != nil {
		t.Fatal(err)
	}
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("X-Profile-Id") != "p" {
			t.Error("unexpected native mutation or profile", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[]}`)
		case "/api/v2/capabilities/personal-lists":
			fmt.Fprint(w, `{"membership_supported":true,"revision":"r","state":"available","allowed":true}`)
		case "/api/v2/watchlist":
			f.reads.Add(1)
			if f.slowHook != nil {
				f.slowHook()
			}
			if f.fail.Load() {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `{"items":[{"content_id":"anime","title":"Mapped anime","type":"series","tvdb_id":"100","status":"matched"}]}`)
		case "/api/v2/watchlist/titles":
			f.reads.Add(1)
			fmt.Fprint(w, `{"items":[{"media_type":"movie","tmdb_id":900,"title":"Pending film","status":"active","added_at":"2026-01-01T00:00:00Z"}]}`)
		default:
			t.Error("unexpected source read", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(native.Close)
	ctx := context.Background()
	token, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	f.scope = model.WatchlistScope{UserID: user.ID, Provider: "silo", ConnectionID: "silo", ProfileID: "p", ServerURL: native.URL}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "silo", UserID: user.ID, ServerType: "silo", ServerURL: native.URL, ServerToken: token, RemoteUserID: "p", RemoteUsername: "Reader", WebhookSecret: "silo", AllowedLibs: "[]", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *watchlistActivationFixture) call(method, path, body string) *httptest.ResponseRecorder {
	r := authenticatedRequest(method, path, f.session, strings.NewReader(body))
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	return w
}
func (f *watchlistActivationFixture) save(t *testing.T, enabled, animeOnly bool, trackers ...string) {
	t.Helper()
	p, err := f.db.WatchlistPolicy(context.Background(), f.scope)
	if err != nil {
		t.Fatal(err)
	}
	p.Enabled = enabled
	p.AnimeOnly = animeOnly
	p.Trackers = trackers
	raw, _ := json.Marshal(map[string]any{"watchlist": p})
	rr := f.call("POST", "/api/v1/sync/routing", string(raw))
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
}

func TestWatchlistActivationDefaultOffAndConnectionWithoutLibraries(t *testing.T) {
	f := newWatchlistActivationFixture(t)
	rr := f.call("GET", "/api/v1/sync/routing", "")
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var body SyncRoutingResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Connections) != 1 || !body.Connections[0].WatchlistSupported || body.Connections[0].Watchlist.Enabled || len(body.Connections[0].Watchlist.Trackers) != 0 {
		t.Fatal(body.Connections)
	}
	if rr := f.call("POST", "/api/v1/sync/watchlist?connection_id=silo", ""); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if f.reads.Load() != 0 {
		t.Fatal("Silo was activated without explicit settings")
	}
	f.save(t, true, false)
	if rr := f.call("POST", "/api/v1/sync/watchlist?connection_id=silo", ""); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if durableCount(t, f.db, "library_entries") != 2 || durableCount(t, f.db, "sync_outbox") != 0 {
		t.Fatal("local-only import required trackers or lost external titles")
	}
	view, err := f.db.WatchlistDiagnostics(context.Background(), f.scope)
	if err != nil || view["status"] != "completed" {
		t.Fatal(view, err)
	}
}

func TestWatchlistActivationScanIsolationAndFailureDiagnostics(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			f := newWatchlistActivationFixture(t)
			f.save(t, true, false)
			f.fail.Store(failed)
			rr := f.call("POST", "/api/v1/sync/poll-scan?source=silo", "")
			if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"status":"empty"`) {
				t.Fatal("watchlist failure altered playback outcome", rr.Code, rr.Body.String())
			}
			if f.reads.Load() == 0 {
				t.Fatal("poll did not refresh the configured watchlist")
			}
			view, err := f.db.WatchlistDiagnostics(context.Background(), f.scope)
			if err != nil {
				t.Fatal(err)
			}
			want := "completed"
			if failed {
				want = "failed"
			}
			if view["status"] != want {
				t.Fatal(view)
			}
			if failed && (durableCount(t, f.db, "library_entries") != 0 || !strings.Contains(fmt.Sprint(view["error"]), "503")) {
				t.Fatal("failure became empty-success", view)
			}
		})
	}
}

func TestWatchlistActivationSettingsAreScopedAtomicAndRevisionChecked(t *testing.T) {
	f := newWatchlistActivationFixture(t)
	ctx := context.Background()
	if err := f.db.SetSetting(ctx, "sync_routing_"+f.user.ID, `{"keep":["trakt"]}`); err != nil {
		t.Fatal(err)
	}
	f.save(t, true, true, "anilist")
	raw, err := f.db.GetSetting(ctx, "sync_routing_"+f.user.ID)
	if err != nil || raw != `{"keep":["trakt"]}` {
		t.Fatal("saving a watchlist replaced playback routing", raw, err)
	}
	p, err := f.db.WatchlistPolicy(ctx, f.scope)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := json.Marshal(map[string]any{"watchlist": p})
	f.save(t, false, true, "anilist")
	if rr := f.call("POST", "/api/v1/sync/routing", string(old)); rr.Code != 409 {
		t.Fatal("stale settings overwrote a newer choice", rr.Code, rr.Body.String())
	}
	p, _ = f.db.WatchlistPolicy(ctx, f.scope)
	p.Enabled = true
	p.Trackers = []string{"not-a-tracker"}
	bad, _ := json.Marshal(map[string]any{"watchlist": p})
	if rr := f.call("POST", "/api/v1/sync/routing", string(bad)); rr.Code != 400 {
		t.Fatal("unsupported planning destination accepted", rr.Code)
	}
	p.Trackers = []string{"anilist"}
	if _, err := f.db.SQLDB().Exec(`CREATE TRIGGER deny_policy BEFORE UPDATE ON watchlist_policies BEGIN SELECT RAISE(ABORT,'audit policy denied'); END`); err != nil {
		t.Fatal(err)
	}
	combined, _ := json.Marshal(map[string]any{"watchlist": p, "routing": map[string][]string{"lost": {"simkl"}}})
	if rr := f.call("POST", "/api/v1/sync/routing", string(combined)); rr.Code != 500 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	raw, _ = f.db.GetSetting(ctx, "sync_routing_"+f.user.ID)
	if raw != `{"keep":["trakt"]}` {
		t.Fatal("failed combined save partially changed routing", raw)
	}
	if rr := f.call("POST", "/api/v1/sync/watchlist?connection_id=another-users-connection", ""); rr.Code != 404 {
		t.Fatal(rr.Code)
	}
}

func TestWatchlistActivationPolicyChangeDuringReadCannotCommit(t *testing.T) {
	f := newWatchlistActivationFixture(t)
	f.save(t, true, false, "anilist")
	f.slowHook = func() { f.slowHook = nil; f.save(t, false, false, "anilist") }
	if rr := f.call("POST", "/api/v1/sync/watchlist?connection_id=silo", ""); rr.Code != 502 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if durableCount(t, f.db, "library_entries") != 0 || durableCount(t, f.db, "sync_outbox") != 0 {
		t.Fatal("disabled policy committed an in-flight page")
	}
}

func TestWatchlistActivationSourceToDangoToTrackerAndSuspension(t *testing.T) {
	f := newWatchlistActivationFixture(t)
	ctx := context.Background()
	f.save(t, true, true, "anilist")
	if rr := f.call("POST", "/api/v1/sync/watchlist?connection_id=silo", ""); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	items, err := f.db.GetOutboxEvents(ctx, f.user.ID, 10, 0)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	writes := 0
	reads := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reads++
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		data := `{"data":{"Viewer":{"id":42}}}`
		if strings.Contains(body.Query, "MediaList(") {
			data = `{"data":{"MediaList":null}}`
		} else if strings.Contains(body.Query, "mutation") {
			writes++
			if body.Variables["status"] != "PLANNING" || body.Variables["progress"] != float64(0) || body.Variables["mediaId"] != float64(200) {
				t.Error("unexpected planning payload", body.Variables)
			}
			data = `{"data":{"SaveMediaListEntry":{"id":10,"mediaId":200,"status":"PLANNING","progress":0}}}`
		}
		return watchlistResponse(req, data), nil
	})}
	dispatcher := syncpkg.NewMultiDispatcher(f.db, f.s.encKey, client, nil, nil, nil, nil)
	f.save(t, false, true, "anilist")
	if eligible, err := dispatcher.IsEligible(ctx, &items[0]); err != nil || eligible {
		t.Fatal("disabled watchlist route remained eligible", eligible, err)
	}
	if err := dispatcher.Dispatch(ctx, &items[0]); !errors.Is(err, contracts.ErrProviderSuspended) || reads != 0 || writes != 0 {
		t.Fatal("disabled source route accessed tracker", err, reads, writes)
	}
	f.save(t, true, true, "anilist")
	if err := dispatcher.Dispatch(ctx, &items[0]); err != nil || writes != 1 {
		t.Fatal(err, writes)
	}
	if rr := f.call("POST", "/api/v1/sync/watchlist?connection_id=silo", ""); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if durableCount(t, f.db, "sync_outbox") != 1 || durableCount(t, f.db, "library_entries") != 1 {
		t.Fatal("reimport duplicated planning or ignored anime-only setting")
	}
	if _, err := f.db.SQLDB().Exec(`UPDATE user_connections SET server_url=server_url||'/changed' WHERE id='silo'`); err != nil {
		t.Fatal(err)
	}
	if eligible, err := dispatcher.IsEligible(ctx, &items[0]); err != nil || eligible {
		t.Fatal("changed server reused old watchlist authority", eligible, err)
	}
}

func TestWatchlistActivationUsesExistingSchedulerWithoutInfoNoise(t *testing.T) {
	f := newWatchlistActivationFixture(t)
	f.save(t, true, true)
	var running sync.Map
	f.s.launchScheduledScan(context.Background(), f.user, "poll", &running)
	f.s.backgroundTasksWG.Wait()
	if f.reads.Load() != 2 || durableCount(t, f.db, "library_entries") != 1 {
		t.Fatal("scheduled scan did not refresh the selected watchlist", f.reads.Load())
	}
	var summaries int
	for _, entry := range f.s.logBuf.GetAll() {
		if strings.Contains(entry.Msg, "silo watchlist refresh checked") {
			summaries++
			if entry.Level != "DEBUG" || entry.Module != "SCAN" {
				t.Fatal("scheduled watchlist telemetry became operational noise", entry)
			}
		}
	}
	if summaries != 1 {
		t.Fatal("duplicate or missing watchlist summary", summaries)
	}
}
