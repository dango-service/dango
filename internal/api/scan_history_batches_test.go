package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	trackersync "github.com/dango-service/dango/internal/sync"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestSavedSeasonImportsUseOneExactBatchInFullAndPoll(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		for _, mode := range []string{"full-scan", "poll-scan", "full-scan-undated", "poll-scan-undated"} {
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
				watched := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
				watchedUnix, watchedString := watched.Unix(), watched.Format(time.RFC3339)
				if strings.HasSuffix(mode, "-undated") {
					watchedUnix, watchedString = 0, ""
				}
				token, err := crypto.Encrypt("fixture-token", s.encKey)
				must(err)
				must(db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false}))
				must(db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Series":["trakt","simkl"]}`))
				for _, tracker := range []string{"trakt", "simkl"} {
					must(db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker, UserID: user.ID, Tracker: tracker, ClientID: "client", AccessToken: token, IsEnabled: true, SyncShows: true}))
				}
				plexEpisodes := []any{}
				jellyfinEpisodes := []any{}
				for number := 1; number <= 3; number++ {
					plexEpisodes = append(plexEpisodes, map[string]any{"ratingKey": fmt.Sprintf("e%d", number), "type": "episode", "title": fmt.Sprint(number), "index": number, "parentIndex": 2,
						"grandparentRatingKey": "series", "grandparentTitle": "Gilly and Keeves", "librarySectionID": "1", "librarySectionTitle": "Series", "viewCount": 1, "lastViewedAt": watchedUnix})
					jellyfinEpisodes = append(jellyfinEpisodes, map[string]any{"Id": fmt.Sprintf("e%d", number), "Type": "Episode", "Name": fmt.Sprint(number), "SeriesId": "series", "SeriesName": "Gilly and Keeves", "IndexNumber": number, "ParentIndexNumber": 2,
						"UserData": map[string]any{"Played": true, "PlayCount": 0, "LastPlayedDate": watchedString}})
				}
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					var body any
					switch r.URL.Path {
					case "/library/sections":
						body = map[string]any{"MediaContainer": map[string]any{"Directory": []any{map[string]string{"key": "1", "type": "show", "title": "Series"}}}}
					case "/status/sessions", "/status/sessions/history/all":
						body = map[string]any{"MediaContainer": map[string]any{"Metadata": []any{}}}
					case "/library/sections/1/all", "/library/metadata/series":
						rows := []any{map[string]any{"ratingKey": "series", "type": "show", "title": "Gilly and Keeves", "librarySectionID": "1", "librarySectionTitle": "Series", "Guid": []any{map[string]string{"id": "tvdb://410071"}}}}
						if r.URL.Query().Get("type") == "4" {
							rows = plexEpisodes
						}
						body = map[string]any{"MediaContainer": map[string]any{"Metadata": rows}}
					case "/library/metadata/series/allLeaves":
						body = map[string]any{"MediaContainer": map[string]any{"Metadata": plexEpisodes}}
					case "/Users/profile/Items":
						body = map[string]any{"Items": jellyfinEpisodes, "TotalRecordCount": 3}
					case "/Users/profile/Items/series":
						body = map[string]any{"Id": "series", "Type": "Series", "Name": "Gilly and Keeves", "ParentId": "library", "ProviderIds": map[string]string{"Tvdb": "410071"}}
					case "/Users/profile/Items/library":
						body = map[string]any{"Id": "library", "Type": "CollectionFolder", "Name": "Series"}
					default:
						if strings.HasPrefix(r.URL.Path, "/library/metadata/e") {
							number, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/library/metadata/e"))
							if number >= 1 && number <= 3 {
								body = map[string]any{"MediaContainer": map[string]any{"Metadata": []any{plexEpisodes[number-1]}}}
							}
						} else if strings.HasPrefix(r.URL.Path, "/Users/profile/Items/e") {
							body = map[string]any{"Id": strings.TrimPrefix(r.URL.Path, "/Users/profile/Items/"), "Type": "Episode", "SeriesId": "series", "ParentId": "series", "UserData": map[string]bool{"Played": true}}
						}
					}
					if body == nil {
						http.NotFound(w, r)
						return
					}
					_ = json.NewEncoder(w).Encode(body)
				}))
				defer remote.Close()
				must(db.UpsertConnection(ctx, &model.MediaConnection{ID: "source", UserID: user.ID, ServerType: provider, ServerURL: remote.URL, ServerToken: token, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "secret", IsActive: true}))
				simklWatched := make(map[[2]int]bool)
				traktPlays := []any{}
				for number := 1; number <= 12; number++ {
					simklWatched[[2]int{1, number}] = true
					traktPlays = append(traktPlays, map[string]any{"id": number, "watched_at": "2025-01-01T20:00:00Z", "show": map[string]any{"ids": map[string]int{"trakt": 188054}}, "episode": map[string]int{"season": 1, "number": number}})
				}
				writes := map[string]int{}
				removes := map[string]int{}
				s.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var body any
					switch {
					case r.URL.Path == "/api/v2/user":
						body = map[string]any{"id": 1, "username": user.Username}
					case strings.Contains(r.URL.Path, "home/users"):
						body = map[string]any{"users": []any{map[string]any{"id": 1, "username": user.Username, "title": user.Username, "admin": true}}}
					case strings.HasPrefix(r.URL.Path, "/search/tvdb/"):
						body = []any{map[string]any{"type": "show", "show": map[string]any{"title": "Gilly and Keeves", "ids": map[string]int{"trakt": 188054}}}}
					case r.URL.Path == "/search/id":
						body = []any{map[string]any{"type": "tv", "title": "Gilly and Keeves", "ids": map[string]any{"simkl": 1732120, "tvdb": "410071"}}}
					case r.URL.Path == "/sync/history/shows/188054":
						body = traktPlays
					case r.URL.Path == "/shows/188054/seasons":
						body = []any{map[string]int{"number": 1, "aired_episodes": 12}, map[string]int{"number": 2, "aired_episodes": 10}}
					case r.URL.Path == "/sync/all-items/shows/all":
						seasons := map[int][]any{}
						for coordinate := range simklWatched {
							seasons[coordinate[0]] = append(seasons[coordinate[0]], map[string]int{"number": coordinate[1]})
						}
						rows := []any{}
						for season, episodes := range seasons {
							rows = append(rows, map[string]any{"number": season, "episodes": episodes})
						}
						body = map[string]any{"shows": []any{map[string]any{"status": "watching", "watched_episodes_count": len(simklWatched), "show": map[string]any{"ids": map[string]int{"simkl": 1732120}}, "seasons": rows}}}
					case r.Method == http.MethodPost && r.URL.Path == "/sync/history/remove":
						if strings.Contains(r.URL.Host, "trakt") {
							var input gotrakt.SyncItems
							must(json.NewDecoder(r.Body).Decode(&input))
							removes["trakt"]++
							if len(input.HistoryIDs) != 3 {
								t.Errorf("batch undo must remove exactly its three plays: %+v", input)
							}
							owned := make(map[int64]bool)
							for _, id := range input.HistoryIDs {
								owned[id] = true
							}
							retained := []any{}
							for _, play := range traktPlays {
								if !owned[int64(play.(map[string]any)["id"].(int))] {
									retained = append(retained, play)
								}
							}
							traktPlays = retained
						} else {
							var input gosimkl.HistoryInput
							must(json.NewDecoder(r.Body).Decode(&input))
							removes["simkl"]++
							if len(input.Shows) != 1 || len(input.Shows[0].Seasons) != 1 || input.Shows[0].Seasons[0].Number != 2 || len(input.Shows[0].Seasons[0].Episodes) != 3 {
								t.Errorf("batch undo must preserve season one: %+v", input)
							}
							for _, season := range input.Shows[0].Seasons {
								for _, episode := range season.Episodes {
									delete(simklWatched, [2]int{season.Number, episode.Number})
								}
							}
						}
						body = map[string]any{"deleted": map[string]int{"episodes": 3}}
					case r.Method == http.MethodPost && r.URL.Path == "/sync/add-to-list":
						body = map[string]any{}
					case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
						if strings.Contains(r.URL.Host, "trakt") {
							var input gotrakt.SyncItems
							must(json.NewDecoder(r.Body).Decode(&input))
							writes["trakt"]++
							if len(input.Shows) != 1 || len(input.Shows[0].Seasons) != 1 || input.Shows[0].Seasons[0].Number != 2 || len(input.Shows[0].Seasons[0].Episodes) != 3 {
								t.Errorf("Trakt did not receive the full selected season batch: %+v", input)
							}
							expectedDate := watchedString
							if expectedDate == "" {
								expectedDate = "unknown"
							}
							for _, episode := range input.Shows[0].Seasons[0].Episodes {
								if episode.WatchedAt != expectedDate {
									t.Errorf("Trakt lost watched date: %+v", episode)
								}
								traktPlays = append(traktPlays, map[string]any{"id": 100 + episode.Number, "watched_at": episode.WatchedAt, "show": map[string]any{"ids": map[string]int{"trakt": 188054}}, "episode": map[string]int{"season": 2, "number": episode.Number}})
							}
						} else {
							var input gosimkl.HistoryInput
							must(json.NewDecoder(r.Body).Decode(&input))
							writes["simkl"]++
							if len(input.Shows) != 1 || len(input.Shows[0].Seasons) != 1 || input.Shows[0].Seasons[0].Number != 2 || len(input.Shows[0].Seasons[0].Episodes) != 3 {
								t.Errorf("SIMKL did not receive the full selected season batch: %+v", input)
							}
							for _, episode := range input.Shows[0].Seasons[0].Episodes {
								if episode.WatchedAt != watchedString {
									t.Errorf("SIMKL lost watched date: %+v", episode)
								}
								simklWatched[[2]int{2, episode.Number}] = true
							}
						}
						body = map[string]any{"added": map[string]int{"episodes": 3}}
					default:
						t.Errorf("unexpected tracker request: %s %s", r.Method, r.URL)
						return nil, fmt.Errorf("unexpected tracker request")
					}
					encoded, _ := json.Marshal(body)
					return watchlistResponse(r, string(encoded)), nil
				})}
				path := "/api/v1/sync/" + strings.TrimSuffix(mode, "-undated") + "?source=" + provider
				response := httptest.NewRecorder()
				s.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, session, nil))
				if response.Code != http.StatusOK {
					t.Fatalf("scan failed: %d %s", response.Code, response.Body.String())
				}
				pending, err := s.outboxRepo.FetchPending(ctx, 10)
				must(err)
				if len(pending) != 2 {
					t.Fatalf("expected one durable batch per tracker, got %+v; %s", pending, response.Body.String())
				}
				dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, s.httpClient, nil, nil, nil, nil)
				for i := range pending {
					item := &pending[i]
					batch, err := db.GetHistoryBatch(ctx, item.ID)
					must(err)
					if len(batch) != 3 || batch[0].Season != 2 || batch[0].Number != 1 || batch[2].Number != 3 {
						t.Fatalf("saved watched set was lost: %+v", batch)
					}
					observation, err := db.GetPlaybackObservation(ctx, item.ID)
					must(err)
					if observation == nil || !observation.Historical {
						t.Fatalf("saved watch state was treated as a live play: %+v", observation)
					}
					must(dispatcher.Dispatch(ctx, item))
					must(s.outboxRepo.MarkCompleted(ctx, item.ID))
				}
				if writes["trakt"] != 1 || writes["simkl"] != 1 || len(simklWatched) != 15 || len(traktPlays) != 15 {
					t.Fatalf("season import repeated or lost episodes: writes=%v Simkl=%d Trakt=%d", writes, len(simklWatched), len(traktPlays))
				}
				response = httptest.NewRecorder()
				s.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, session, nil))
				if response.Code != http.StatusOK {
					t.Fatalf("repeat scan failed: %s", response.Body.String())
				}
				pending, err = s.outboxRepo.FetchPending(ctx, 10)
				must(err)
				if len(pending) != 0 {
					t.Fatalf("repeating saved season produced duplicate work: %+v", pending)
				}
				if provider == "plex" && mode == "full-scan" {
					events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
					must(err)
					for _, event := range events {
						undo := httptest.NewRecorder()
						s.ServeHTTP(undo, authenticatedRequest(http.MethodPost, "/api/v1/events/"+event.ID+"/undo", session, nil))
						if undo.Code != http.StatusOK {
							t.Fatalf("season batch undo failed: %d %s", undo.Code, undo.Body.String())
						}
					}
					if removes["trakt"] != 1 || removes["simkl"] != 1 || len(simklWatched) != 12 || len(traktPlays) != 12 {
						t.Fatalf("undo did not restore original season history: removes=%v Simkl=%d Trakt=%d", removes, len(simklWatched), len(traktPlays))
					}
					// Repeat scan immediately after Undo must be completely suppressed: zero new tasks
					repeatAfterUndo := httptest.NewRecorder()
					s.ServeHTTP(repeatAfterUndo, authenticatedRequest(http.MethodPost, path, session, nil))
					if repeatAfterUndo.Code != http.StatusOK {
						t.Fatalf("repeat scan after undo failed: %s", repeatAfterUndo.Body.String())
					}
					pending, err = s.outboxRepo.FetchPending(ctx, 10)
					must(err)
					if len(pending) != 0 {
						t.Fatalf("repeat scan after undo must be suppressed, got: %+v", pending)
					}
				}
			})
		}
	}
}
