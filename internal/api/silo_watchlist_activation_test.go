package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestSiloWatchlistReaderDoesNotActivatePlanningImports(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	var listReads atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"video","name":"Series","type":"series"}]}`)
		case "/api/v2/progress":
			fmt.Fprint(w, `{"items":[]}`)
		default:
			listReads.Add(1)
			t.Error("phase 3 must not activate source watchlist reads", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer source.Close()
	token, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "silo", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: token, RemoteUserID: "p", AllowedLibs: "[]", IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", IsEnabled: true, SyncShows: true, AccessToken: token, ClientID: "fixture"}); err != nil {
		t.Fatal(err)
	}
	route := model.LibraryRouteKey("silo", conn.ID, "video")
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, fmt.Sprintf(`{%q:["trakt"]}`, route)); err != nil {
		t.Fatal(err)
	}
	rr := siloCall(s, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"status":"completed"`) {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if _, err := s.syncWatchlists(ctx, user); err != nil {
		t.Fatal(err)
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil || len(items) > 0 || listReads.Load() != 0 {
		t.Fatal("declaring source read capability activated writes", items, err, listReads.Load())
	}
}
