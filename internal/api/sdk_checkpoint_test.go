package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	jellyfinlib "github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	plexlib "github.com/dango-service/dango/internal/providers/libraries/plex"
	"github.com/dango-service/dango/internal/providers/registry"
	jfsdk "github.com/dango-service/go-jellyfin"
	plexsdk "github.com/dango-service/go-plex"
)

func TestSDKInvalidResponseHoldsCheckpointUntilValidRetry(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			var valid atomic.Bool
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !valid.Load() {
					return
				} // A proxy returned 200 with no JSON body.
				if provider == "plex" {
					fmt.Fprint(w, `{"MediaContainer":{"size":0}}`)
					return
				}
				fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
			}))
			defer remote.Close()
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			if provider == "plex" {
				srv.SetHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host != "plex.tv" {
						return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
					}
					body := `{"users":[{"id":123,"username":"testuser","title":"testuser","admin":true}]}`
					if r.URL.Path == "/api/v2/user" {
						body = `{"id":123,"username":"testuser","title":"testuser"}`
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})})
			}
			reg := registry.New()
			var mod contracts.LibraryModule = jellyfinlib.NewModule(jfsdk.WithHTTPClient(remote.Client()))
			if provider == "plex" {
				mod = plexlib.NewModule(plexsdk.WithHTTPClient(remote.Client()))
			}
			if err := reg.RegisterLibrary(mod); err != nil {
				t.Fatal(err)
			}
			srv.SetProviderRegistry(reg)
			token, err := crypto.Encrypt("fixture-token", srv.encKey)
			if err != nil {
				t.Fatal(err)
			}
			connID := provider + "-sdk-response"
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: token, ClientID: "fixture", IsEnabled: true, SyncShows: true}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: connID, UserID: user.ID, ServerType: provider, ServerURL: remote.URL, ServerToken: token, RemoteUserID: "profile", RemoteUsername: "testuser", IsActive: true}); err != nil {
				t.Fatal(err)
			}
			key := "poll_history_checkpoint_" + user.ID + "_" + connID
			path := "/api/v1/sync/full-scan?source=plex&recent_history=1"
			if provider == "jellyfin" {
				key = "jellyfin_playback_checkpoint_" + user.ID + "_" + connID
				path = "/api/v1/sync/poll-scan?source=jellyfin"
			}
			initial := strconv.FormatInt(time.Now().UTC().Add(-time.Hour).Unix(), 10)
			if err := db.SetSetting(ctx, key, initial); err != nil {
				t.Fatal(err)
			}
			failed := httptest.NewRecorder()
			srv.ServeHTTP(failed, authenticatedRequest(http.MethodPost, path, session, nil))
			retained, err := db.GetSetting(ctx, key)
			if err != nil || retained != initial || failed.Code < 400 {
				t.Fatalf("invalid response advanced checkpoint: status=%d checkpoint=%s initial=%s err=%v body=%s", failed.Code, retained, initial, err, failed.Body.String())
			}
			valid.Store(true)
			retry := httptest.NewRecorder()
			srv.ServeHTTP(retry, authenticatedRequest(http.MethodPost, path, session, nil))
			var body map[string]any
			_ = json.Unmarshal(retry.Body.Bytes(), &body)
			advanced, err := db.GetSetting(ctx, key)
			if err != nil || advanced == initial || retry.Code != http.StatusOK {
				t.Fatalf("valid empty retry did not advance checkpoint: status=%d checkpoint=%s err=%v body=%v", retry.Code, advanced, err, body)
			}
		})
	}
}
