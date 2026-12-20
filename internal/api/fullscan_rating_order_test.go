package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestFullScanQueuesRatingsAfterPlaybackAndOnlyAfterSuccessfulRead(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		for _, mode := range []string{"playback", "empty", "read_error", "credentials_error", "empty_poll"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				s, db, user, session := setupTestServer(t)
				defer db.Close()
				ctx := context.Background()
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				// Disable source score imports to isolate fullscan reconciliation
				// of a Dango score to a newly enabled tracker.
				must(db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false}))
				must(os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755))
				must(os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:200:s1":{"anilist:10":{"1-12":"1-12"}}}`), 0600))
				s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
				must(db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist"]}`))
				aniID := 10
				entry := &model.LibraryEntry{UserID: user.ID, Title: "Rated anime", MediaType: "anime", AniListID: &aniID, Status: "CURRENT"}
				must(db.UpsertLibraryEntry(ctx, entry))
				must(db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 8.5))
				secret, err := crypto.Encrypt("token", s.encKey)
				must(err)
				must(db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "anilist", AccessToken: secret, IsEnabled: true, SyncAnime: true}))
				s.httpClient = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					body := fmt.Sprintf(`{"users":[{"id":1,"username":%q,"admin":true}]}`, user.Username)
					if r.URL.Path == "/api/v2/user" {
						body = fmt.Sprintf(`{"id":1,"username":%q}`, user.Username)
					}
					return watchlistResponse(r, body), nil
				})}
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/library/sections":
						fmt.Fprint(w, `{"MediaContainer":{"Directory":[]}}`)
					case "/status/sessions":
						fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
					case "/status/sessions/history/all":
						if mode == "read_error" {
							http.Error(w, "history unavailable", http.StatusBadGateway)
						} else if mode == "playback" {
							fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"e1","type":"episode","viewedAt":1794859200,"userName":%q}]}}`, user.Username)
						} else {
							fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
						}
					case "/library/metadata/e1":
						fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"e1","type":"episode","title":"Episode","index":1,"parentIndex":1,"grandparentRatingKey":"series","grandparentTitle":"Rated anime","librarySectionTitle":"Anime"}]}}`)
					case "/library/metadata/series":
						fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"series","type":"show","title":"Rated anime","Guid":[{"id":"tvdb://200"}]}]}}`)
					case "/Users/profile/Items":
						if mode == "read_error" {
							http.Error(w, "items unavailable", http.StatusBadGateway)
						} else if mode == "playback" {
							fmt.Fprint(w, `{"Items":[{"Id":"e1","Type":"Episode","SeriesId":"series","SeriesName":"Rated anime","IndexNumber":1,"ParentIndexNumber":1,"UserData":{"Played":true,"LastPlayedDate":"2026-11-17T20:00:00Z"}}],"TotalRecordCount":1}`)
						} else {
							fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
						}
					case "/Users/profile/Items/e1":
						fmt.Fprint(w, `{"Id":"e1","Type":"Episode","SeriesId":"series","ParentId":"series","UserData":{"Played":true}}`)
					case "/Users/profile/Items/series":
						fmt.Fprint(w, `{"Id":"series","Type":"Series","Name":"Rated anime","ParentId":"library","ProviderIds":{"Tvdb":"200"},"Genres":["Anime"]}`)
					case "/Users/profile/Items/library":
						fmt.Fprint(w, `{"Id":"library","Type":"CollectionFolder","Name":"Anime"}`)
					default:
						http.NotFound(w, r)
					}
				}))
				defer remote.Close()
				connection := &model.MediaConnection{ID: "rating-order", UserID: user.ID, ServerType: provider, ServerURL: remote.URL, ServerToken: secret, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "rating-order-secret", IsActive: true}
				if mode == "credentials_error" {
					connection.ServerToken = "invalid-encrypted-token"
				}
				must(db.UpsertConnection(ctx, connection))
				repo := outbox.NewRepository(db.SQLDB())
				s.SetOutboxEngine(outbox.NewEngine(repo, &mockSyncDispatcher{}))
				endpoint := "/api/v1/sync/full-scan?source=" + provider
				if mode == "empty_poll" {
					endpoint = "/api/v1/sync/poll-scan?source=" + provider
				}
				response := httptest.NewRecorder()
				s.ServeHTTP(response, authenticatedRequest(http.MethodPost, endpoint, session, nil))
				if strings.HasSuffix(mode, "_error") && response.Code < 400 || !strings.HasSuffix(mode, "_error") && response.Code != http.StatusOK {
					t.Fatalf("unexpected scan result: %d %s", response.Code, response.Body.String())
				}
				items, err := repo.FetchPending(ctx, 20)
				must(err)
				switch mode {
				case "playback":
					if len(items) != 1 || items[0].MediaType != "anime" {
						t.Fatalf("new tracker must receive playback before its rating: %+v", items)
					}
					must(repo.MarkCompleted(ctx, items[0].ID))
					ratings, err := repo.FetchPending(ctx, 20)
					must(err)
					if len(ratings) != 1 || ratings[0].MediaType != "rate_anime" {
						t.Fatalf("rating must become ready only after its playback: %+v", ratings)
					}
				case "empty":
					if len(items) != 1 || items[0].MediaType != "rate_anime" {
						t.Fatalf("successful empty fullscan lost an existing local rating: %+v", items)
					}
				default:
					if len(items) != 0 {
						t.Fatalf("failed scan or poll exported fullscan ratings: %+v", items)
					}
				}
			})
		}
	}
}
