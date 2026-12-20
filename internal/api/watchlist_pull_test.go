package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestPullImportsOnlySelectedSourceWatchlistWithoutPlayback(t *testing.T) {
	for _, source := range []string{"plex", "jellyfin"} {
		for _, tc := range []struct {
			name, mode string
			failure    bool
		}{{name: "poll", mode: "poll"}, {name: "full", mode: "full"},
			{name: "poll with inaccessible wishlist", mode: "poll", failure: true},
			{name: "full with inaccessible wishlist", mode: "full", failure: true}} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				srv, db, user, session := setupTestServer(t)
				defer db.Close()
				ctx := context.Background()
				plexWatchlistFixture(t, srv, user)
				// This fixture isolates wishlist pulls; personal-rating pulls have
				// their own source and failure coverage in server_ratings_test.go.
				if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false}); err != nil {
					t.Fatal(err)
				}
				var plexPlayback, jellyfinPlayback atomic.Int32
				plexServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					plexPlayback.Add(1)
					w.Header().Set("Content-Type", "application/json")
					switch req.URL.Path {
					case "/status/sessions", "/status/sessions/history/all":
						_, _ = w.Write([]byte(`{"MediaContainer":{"size":0,"Metadata":[]}}`))
					case "/library/sections":
						_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[]}}`))
					default:
						t.Errorf("unexpected Plex playback request: %s", req.URL)
						http.NotFound(w, req)
					}
				}))
				defer plexServer.Close()
				jellyfinServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					jellyfinPlayback.Add(1)
					if req.URL.Path != "/Users/alice-id/Items" || !strings.Contains(req.URL.Query().Get("filters"), "IsPlayed") {
						t.Errorf("unexpected Jellyfin playback request: %s", req.URL)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
				}))
				defer jellyfinServer.Close()
				plexToken, err := crypto.Encrypt("fixture-plex-token", srv.encKey)
				if err != nil {
					t.Fatal(err)
				}
				jellyfinToken, err := crypto.Encrypt("fixture-jellyfin-token", srv.encKey)
				if err != nil {
					t.Fatal(err)
				}
				for _, connection := range []*model.MediaConnection{
					{ID: "plex-watchlist", UserID: user.ID, ServerType: "plex", IsActive: true, ServerURL: plexServer.URL,
						ServerToken: plexToken, RemoteUsername: "alice", WebhookSecret: "plex-watchlist-secret"},
					{ID: "jellyfin-watchlist", UserID: user.ID, ServerType: "jellyfin", IsActive: true, ServerURL: jellyfinServer.URL,
						ServerToken: jellyfinToken, RemoteUserID: "alice-id", RemoteUsername: "alice", WebhookSecret: "jellyfin-watchlist-secret", AllowedLibs: `["anime-library"]`},
				} {
					if err := db.UpsertConnection(ctx, connection); err != nil {
						t.Fatal(err)
					}
				}
				// Re-save the migrated policy after this fixture changes the server URL.
				enablePlexWatchlistFixturePolicy(t, srv, user)
				var plexWatchlist, jellyfinWatchlist atomic.Int32
				srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host == "plex.tv" {
						if source != "plex" {
							t.Errorf("Jellyfin pull inspected Plex identity: %s", req.URL)
						}
						if req.URL.Path == "/api/v2/home/users" {
							return watchlistResponse(req, `{"users":[{"id":123,"username":"alice","admin":true}]}`), nil
						}
						return watchlistResponse(req, `{"id":123,"username":"alice"}`), nil
					}
					if req.URL.Host == "discover.provider.plex.tv" {
						plexWatchlist.Add(1)
						if source != "plex" {
							t.Error("Jellyfin pull fetched the Plex Watchlist")
						}
						if tc.failure {
							response := watchlistResponse(req, `{"error":"wishlist unavailable"}`)
							response.StatusCode = http.StatusBadGateway
							return response, nil
						}
						return watchlistResponse(req, `{"MediaContainer":{"totalSize":1,"size":1,"Metadata":[{"ratingKey":"cloud1","guid":"plex://show/cloud1","type":"show","title":"Mapped anime","Guid":[{"id":"tvdb://100"}]}]}}`), nil
					}
					if strings.HasPrefix(req.URL.String(), jellyfinServer.URL+"/") {
						if source != "jellyfin" {
							t.Error("Plex pull fetched Jellyfin Favorites")
						}
						switch req.URL.Path {
						case "/Users/alice-id/Items":
							jellyfinWatchlist.Add(1)
							if !strings.Contains(req.URL.Query().Get("filters"), "IsFavorite") {
								t.Errorf("Favorites request lost the configured user's filter: %s", req.URL)
							}
							if tc.failure {
								response := watchlistResponse(req, `{"error":"favorites unavailable"}`)
								response.StatusCode = http.StatusBadGateway
								return response, nil
							}
							return watchlistResponse(req, `{"Items":[{"Id":"series-1","Type":"Series","Name":"Mapped anime","ProviderIds":{"Tvdb":"100"},"UserData":{"IsFavorite":true}}],"TotalRecordCount":1}`), nil
						case "/Items/series-1/Ancestors":
							return watchlistResponse(req, `[{"Id":"anime-library","Name":"Anime","Type":"CollectionFolder"}]`), nil
						case "/Shows/series-1/Episodes":
							return watchlistResponse(req, `{"Items":[],"TotalRecordCount":0}`), nil
						}
					}
					t.Errorf("unexpected watchlist request: %s", req.URL)
					return watchlistResponse(req, `{}`), nil
				})})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/"+tc.mode+"-scan?source="+source, nil)
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
				response := httptest.NewRecorder()
				srv.ServeHTTP(response, req)
				if response.Code != http.StatusOK {
					t.Fatalf("pull returned %d: %s", response.Code, response.Body.String())
				}
				if source == "plex" {
					// An empty poll falls back to the recent full-scan path. That
					// nested scan must share the same single watchlist import.
					if plexWatchlist.Load() != 1 || jellyfinWatchlist.Load() != 0 || plexPlayback.Load() == 0 || jellyfinPlayback.Load() != 0 {
						t.Fatalf("wrong source or repeated fallback import: Plex=%d/Jellyfin=%d playback=%d/%d", plexWatchlist.Load(), jellyfinWatchlist.Load(), plexPlayback.Load(), jellyfinPlayback.Load())
					}
				} else if jellyfinWatchlist.Load() != 0 || plexWatchlist.Load() != 0 || jellyfinPlayback.Load() == 0 || plexPlayback.Load() != 0 {
					t.Fatalf("Jellyfin Favorites must remain disabled during playback pull: Plex=%d/Jellyfin=%d playback=%d/%d", plexWatchlist.Load(), jellyfinWatchlist.Load(), plexPlayback.Load(), jellyfinPlayback.Load())
				}
				events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
				wantEvents := 3
				if tc.failure || source == "jellyfin" {
					wantEvents = 0
				}
				if err != nil || len(events) != wantEvents {
					t.Fatalf("unexpected watchlist plans (%q): %+v, %v", source, events, err)
				}
				for _, event := range events {
					if event.UserID != user.ID || event.MediaType != "plan_anime" || event.EpisodeNumber != 0 ||
						!strings.HasPrefix(event.IdempotencyKey, source+"-watchlist:") {
						t.Fatalf("wrong source or user on planning event: %+v", event)
					}
				}
			})
		}
	}
}
