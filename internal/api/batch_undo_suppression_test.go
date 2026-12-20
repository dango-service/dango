package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestBatchUndoSuppressionSubsetAndExpansion(t *testing.T) {
	for _, tracker := range []string{"trakt", "simkl"} {
		t.Run(tracker, func(t *testing.T) {
			s, db, user, token := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

			makeBatch := func(numbers []int, offset time.Duration) int {
				_, collector := withScanHistoryBatches(ctx, "plex", "connection")
				for _, n := range numbers {
					item := &model.OutboxItem{
						ID:             fmt.Sprint("item-", tracker, "-", n),
						IdempotencyKey: fmt.Sprint("episode-", tracker, "-", n),
						UserID:         user.ID,
						Tracker:        tracker,
						MediaType:      "show",
						MediaItemID:    "tvdb:100",
						TargetMediaID:  tracker + ":40",
						SeriesTitle:    "Undo audit " + tracker,
						SeasonNumber:   2,
						EpisodeNumber:  n,
					}
					when := at.Add(offset + time.Duration(n)*time.Minute)
					observation := &model.PlaybackObservation{
						SourceKey:  fmt.Sprint("plex:connection:ep", n, ":same-occurrence"),
						WatchedAt:  &when,
						Historical: true,
					}
					if !collector.collect(ctx, item, observation) {
						t.Fatal("fixture not collected")
					}
				}
				queued, err := collector.flush(ctx, s)
				if err != nil {
					t.Fatal(err)
				}
				return queued
			}

			// 1. Initial batch S2E1-3
			if queued := makeBatch([]int{1, 2, 3}, 0); queued != 1 {
				t.Fatalf("fixture queued=%d", queued)
			}
			pending, err := s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 1 {
				t.Fatalf("fixture pending=%+v err=%v", pending, err)
			}
			original := pending[0]
			if err := s.outboxRepo.MarkCompleted(ctx, original.ID); err != nil {
				t.Fatal(err)
			}

			// 2. Mark undone
			if err := db.MarkEventUndone(ctx, original.ID); err != nil {
				t.Fatal(err)
			}

			// 3. Repeat scan with exact same batch: must be suppressed (0 tasks)
			if queued := makeBatch([]int{1, 2, 3}, 0); queued != 0 {
				t.Fatalf("exact batch was not suppressed: %d", queued)
			}

			// 4. Smaller poll seeing only S2E3: must be suppressed (0 tasks)
			if queued := makeBatch([]int{3}, 0); queued != 0 {
				t.Fatalf("same undone E3 occurrence requeued when poll set shrank: queued=%d", queued)
			}

			// 5. Expanded set S2E1-4: only new E4 should be queued
			if queued := makeBatch([]int{1, 2, 3, 4}, 0); queued != 1 {
				t.Fatalf("new E4 must still be queued: %d", queued)
			}
			pending, err = s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 1 {
				t.Fatalf("expected 1 pending event for E4, got %+v err=%v", pending, err)
			}
			batch, err := db.GetHistoryBatch(ctx, pending[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(batch) != 1 || batch[0].Number != 4 {
				t.Fatalf("new batch must contain exclusively E4, got %+v", batch)
			}
			// Mark E4 completed so it doesn't pollute subsequent steps
			if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
				t.Fatal(err)
			}

			// 6. Distinct rewatch occurrence of E3 with a new date: must NOT be suppressed
			if queued := makeBatch([]int{3}, 24*time.Hour); queued != 1 {
				t.Fatalf("new rewatch of E3 with distinct date must be queued: %d", queued)
			}
			pending, err = s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 1 {
				t.Fatalf("expected 1 pending event for rewatched E3, got %+v err=%v", pending, err)
			}
			if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
				t.Fatal(err)
			}

			// 7. Explicit resync of the original undone batch restores the authorized episodes
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+original.ID+"/resync", token, nil))
			if rec.Code != http.StatusAccepted {
				t.Fatalf("resync failed: %d %s", rec.Code, rec.Body.String())
			}
			pending, err = s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 1 {
				t.Fatalf("resynced event not pending: %+v err=%v", pending, err)
			}
			resyncedBatch, err := db.GetHistoryBatch(ctx, pending[0].ID)
			if err != nil || len(resyncedBatch) != 3 {
				t.Fatalf("resynced batch lost episodes: %+v (%v)", resyncedBatch, err)
			}
		})
	}
}

func TestBatchUndoSuppressionRemoteWriteAndResyncIntegration(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()

			watched := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
			token, err := crypto.Encrypt("fixture-token", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false}); err != nil {
				t.Fatal(err)
			}
			if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Series":["trakt","simkl"]}`); err != nil {
				t.Fatal(err)
			}
			for _, tracker := range []string{"trakt", "simkl"} {
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker, UserID: user.ID, Tracker: tracker, ClientID: "client", AccessToken: token, IsEnabled: true, SyncShows: true}); err != nil {
					t.Fatal(err)
				}
			}

			plexEpisodes := []any{}
			jellyfinEpisodes := []any{}
			for number := 1; number <= 3; number++ {
				wTime := watched.Add(time.Duration(number) * time.Minute)
				plexEpisodes = append(plexEpisodes, map[string]any{
					"ratingKey": fmt.Sprintf("e%d", number), "type": "episode", "title": fmt.Sprint(number),
					"index": number, "parentIndex": 2, "grandparentRatingKey": "series", "grandparentTitle": "Undo Show",
					"librarySectionID": "1", "librarySectionTitle": "Series", "viewCount": 1, "lastViewedAt": wTime.Unix(),
				})
				jellyfinEpisodes = append(jellyfinEpisodes, map[string]any{
					"Id": fmt.Sprintf("e%d", number), "Type": "Episode", "Name": fmt.Sprint(number),
					"SeriesId": "series", "SeriesName": "Undo Show", "IndexNumber": number, "ParentIndexNumber": 2,
					"UserData": map[string]any{"Played": true, "PlayCount": 1, "LastPlayedDate": wTime.Format(time.RFC3339)},
				})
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
					rows := []any{map[string]any{"ratingKey": "series", "type": "show", "title": "Undo Show", "librarySectionID": "1", "librarySectionTitle": "Series", "Guid": []any{map[string]string{"id": "tvdb://410071"}}}}
					if r.URL.Query().Get("type") == "4" {
						rows = plexEpisodes
					}
					body = map[string]any{"MediaContainer": map[string]any{"Metadata": rows}}
				case "/library/metadata/series/allLeaves":
					body = map[string]any{"MediaContainer": map[string]any{"Metadata": plexEpisodes}}
				case "/Users/profile/Items":
					body = map[string]any{"Items": jellyfinEpisodes, "TotalRecordCount": len(jellyfinEpisodes)}
				case "/Users/profile/Items/series":
					body = map[string]any{"Id": "series", "Type": "Series", "Name": "Undo Show", "ParentId": "library", "ProviderIds": map[string]string{"Tvdb": "410071"}}
				case "/Users/profile/Items/library":
					body = map[string]any{"Id": "library", "Type": "CollectionFolder", "Name": "Series"}
				default:
					if strings.HasPrefix(r.URL.Path, "/library/metadata/e") {
						for _, ep := range plexEpisodes {
							m := ep.(map[string]any)
							if strings.TrimPrefix(r.URL.Path, "/library/metadata/") == m["ratingKey"] {
								body = map[string]any{"MediaContainer": map[string]any{"Metadata": []any{ep}}}
								break
							}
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

			if err := db.UpsertConnection(ctx, &model.MediaConnection{
				ID: "source", UserID: user.ID, ServerType: provider, ServerURL: remote.URL, ServerToken: token,
				RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "secret", IsActive: true,
			}); err != nil {
				t.Fatal(err)
			}

			writes := map[string]int{}
			removes := map[string]int{}
			simklWatched := make(map[[2]int]bool)
			traktPlays := []any{}
			for number := 1; number <= 12; number++ {
				simklWatched[[2]int{1, number}] = true
				traktPlays = append(traktPlays, map[string]any{"id": number, "watched_at": "2025-01-01T20:00:00Z", "show": map[string]any{"ids": map[string]int{"trakt": 188054}}, "episode": map[string]int{"season": 1, "number": number}})
			}

			s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var body any
				switch {
				case r.URL.Path == "/api/v2/user":
					body = map[string]any{"id": 1, "username": user.Username}
				case strings.Contains(r.URL.Path, "home/users"):
					body = map[string]any{"users": []any{map[string]any{"id": 1, "username": user.Username, "title": user.Username, "admin": true}}}
				case r.Method == http.MethodGet && (r.URL.Path == "/search/show" || r.URL.Path == "/search/id" || r.URL.Path == "/search/tv"):
					body = []any{map[string]any{"type": "tv", "title": "Undo Show", "ids": map[string]any{"simkl": 188054, "tvdb": "410071"}}}
				case r.Method == http.MethodGet && (r.URL.Path == "/search/tvdb/410071" || strings.HasPrefix(r.URL.Path, "/search/tvdb/")):
					body = []any{map[string]any{"type": "show", "show": map[string]any{"title": "Undo Show", "ids": map[string]any{"trakt": 188054, "tvdb": 410071}}}}
				case r.Method == http.MethodGet && (r.URL.Path == "/sync/all-items/shows" || r.URL.Path == "/sync/all-items/shows/all"):
					seasons := map[int][]any{}
					for coordinate := range simklWatched {
						seasons[coordinate[0]] = append(seasons[coordinate[0]], map[string]int{"number": coordinate[1]})
					}
					rows := []any{}
					for season, episodes := range seasons {
						rows = append(rows, map[string]any{"number": season, "episodes": episodes})
					}
					body = map[string]any{"shows": []any{map[string]any{"status": "watching", "watched_episodes_count": len(simklWatched), "show": map[string]any{"ids": map[string]int{"simkl": 188054}}, "seasons": rows}}}
				case r.Method == http.MethodGet && (strings.HasPrefix(r.URL.Path, "/sync/history/episodes/") || strings.HasPrefix(r.URL.Path, "/sync/history/shows/")):
					body = traktPlays
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/seasons"):
					body = []any{map[string]any{"number": 2, "episodes": []any{
						map[string]any{"season": 2, "number": 1, "title": "1", "ids": map[string]int{"trakt": 201}},
						map[string]any{"season": 2, "number": 2, "title": "2", "ids": map[string]int{"trakt": 202}},
						map[string]any{"season": 2, "number": 3, "title": "3", "ids": map[string]int{"trakt": 203}},
						map[string]any{"season": 2, "number": 4, "title": "4", "ids": map[string]int{"trakt": 204}},
					}}}
				case r.Method == http.MethodPost && (r.URL.Path == "/sync/history/remove" || strings.Contains(r.URL.Path, "/history/remove")):
					if strings.Contains(r.URL.Host, "trakt") {
						var input gotrakt.SyncItems
						_ = json.NewDecoder(r.Body).Decode(&input)
						removes["trakt"]++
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
						_ = json.NewDecoder(r.Body).Decode(&input)
						removes["simkl"]++
						for _, show := range input.Shows {
							for _, season := range show.Seasons {
								for _, episode := range season.Episodes {
									delete(simklWatched, [2]int{season.Number, episode.Number})
								}
							}
						}
					}
					body = map[string]any{"deleted": map[string]int{"episodes": 3}}
				case r.Method == http.MethodPost && r.URL.Path == "/sync/add-to-list":
					body = map[string]any{}
				case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
					if strings.Contains(r.URL.Host, "trakt") {
						var input gotrakt.SyncItems
						_ = json.NewDecoder(r.Body).Decode(&input)
						writes["trakt"]++
						for _, show := range input.Shows {
							for _, season := range show.Seasons {
								for _, episode := range season.Episodes {
									traktPlays = append(traktPlays, map[string]any{
										"id": 100 + episode.Number, "watched_at": episode.WatchedAt,
										"show":    map[string]any{"ids": map[string]int{"trakt": 188054}},
										"episode": map[string]int{"season": season.Number, "number": episode.Number},
									})
								}
							}
						}
					} else {
						var input gosimkl.HistoryInput
						_ = json.NewDecoder(r.Body).Decode(&input)
						writes["simkl"]++
						for _, show := range input.Shows {
							for _, season := range show.Seasons {
								for _, episode := range season.Episodes {
									simklWatched[[2]int{season.Number, episode.Number}] = true
								}
							}
						}
					}
					body = map[string]any{"added": map[string]int{"episodes": 3}}
				default:
					return nil, fmt.Errorf("unexpected tracker request %s %s", r.Method, r.URL)
				}
				encoded, _ := json.Marshal(body)
				return watchlistResponse(r, string(encoded)), nil
			})})

			// 1. Initial scan: creates and dispatches S2E1-3 to Trakt & Simkl
			path := "/api/v1/sync/full-scan?source=" + provider
			response := httptest.NewRecorder()
			s.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, session, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("scan failed: %d %s", response.Code, response.Body.String())
			}
			pending, err := s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 2 {
				t.Fatalf("expected 2 pending tasks, got %d", len(pending))
			}
			dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, s.httpClient, nil, nil, nil, nil)
			for i := range pending {
				if err := dispatcher.Dispatch(ctx, &pending[i]); err != nil {
					t.Fatal(err)
				}
				if err := s.outboxRepo.MarkCompleted(ctx, pending[i].ID); err != nil {
					t.Fatal(err)
				}
			}
			if writes["trakt"] != 1 || writes["simkl"] != 1 {
				t.Fatalf("expected 1 write per tracker, got %v", writes)
			}

			// 2. Undo both events
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				undo := httptest.NewRecorder()
				s.ServeHTTP(undo, authenticatedRequest(http.MethodPost, "/api/v1/events/"+event.ID+"/undo", session, nil))
				if undo.Code != http.StatusOK {
					t.Fatalf("undo failed: %d %s", undo.Code, undo.Body.String())
				}
			}
			if removes["trakt"] != 1 || removes["simkl"] != 1 {
				t.Fatalf("expected 1 remove per tracker, got %v", removes)
			}

			// 3. Repeat scan after undo: must be suppressed (0 tasks queued)
			repeat := httptest.NewRecorder()
			s.ServeHTTP(repeat, authenticatedRequest(http.MethodPost, path, session, nil))
			if repeat.Code != http.StatusOK {
				t.Fatalf("repeat scan failed: %s", repeat.Body.String())
			}
			pending, err = s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 0 {
				t.Fatalf("expected 0 pending tasks after undo, got %d", len(pending))
			}

			// 4. Server gets expanded set with new Episode 4
			wTime4 := watched.Add(4 * time.Minute)
			plexEpisodes = append(plexEpisodes, map[string]any{
				"ratingKey": "e4", "type": "episode", "title": "4", "index": 4, "parentIndex": 2,
				"grandparentRatingKey": "series", "grandparentTitle": "Undo Show", "librarySectionID": "1",
				"librarySectionTitle": "Series", "viewCount": 1, "lastViewedAt": wTime4.Unix(),
			})
			jellyfinEpisodes = append(jellyfinEpisodes, map[string]any{
				"Id": "e4", "Type": "Episode", "Name": "4", "SeriesId": "series", "SeriesName": "Undo Show",
				"IndexNumber": 4, "ParentIndexNumber": 2, "UserData": map[string]any{"Played": true, "PlayCount": 1, "LastPlayedDate": wTime4.Format(time.RFC3339)},
			})

			scanExpanded := httptest.NewRecorder()
			s.ServeHTTP(scanExpanded, authenticatedRequest(http.MethodPost, path, session, nil))
			if scanExpanded.Code != http.StatusOK {
				t.Fatalf("expanded scan failed: %s", scanExpanded.Body.String())
			}
			pending, err = s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 2 {
				t.Fatalf("expected 2 tasks for new E4, got %d", len(pending))
			}
			for i := range pending {
				batch, err := db.GetHistoryBatch(ctx, pending[i].ID)
				if err != nil || len(batch) != 1 || batch[0].Number != 4 {
					t.Fatalf("expanded batch must only contain E4: %+v", batch)
				}
				if err := dispatcher.Dispatch(ctx, &pending[i]); err != nil {
					t.Fatal(err)
				}
				if err := s.outboxRepo.MarkCompleted(ctx, pending[i].ID); err != nil {
					t.Fatal(err)
				}
			}

			// 5. Explicitly resync the first undone event: restores E1-3 and re-dispatches
			firstUndone := events[0]
			resyncRec := httptest.NewRecorder()
			s.ServeHTTP(resyncRec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+firstUndone.ID+"/resync", session, nil))
			if resyncRec.Code != http.StatusAccepted {
				t.Fatalf("resync failed: %d %s", resyncRec.Code, resyncRec.Body.String())
			}
			pending, err = s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 1 {
				t.Fatalf("expected 1 task for resynced event, got %d", len(pending))
			}
			resyncedBatch, err := db.GetHistoryBatch(ctx, pending[0].ID)
			if err != nil || len(resyncedBatch) != 3 {
				t.Fatalf("resynced batch must have 3 episodes: %+v", resyncedBatch)
			}
		})
	}
}

func TestLegacyBatchUndoMemberSuppressionAndIsolation(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	makeBatchWithConn := func(conn string, numbers []int) int {
		_, collector := withScanHistoryBatches(ctx, "plex", conn)
		for _, n := range numbers {
			item := &model.OutboxItem{
				ID:             fmt.Sprintf("item-%s-%d", conn, n),
				IdempotencyKey: fmt.Sprintf("ep-%s-%d", conn, n),
				UserID:         user.ID,
				Tracker:        "trakt",
				MediaType:      "show",
				MediaItemID:    "tvdb:100",
				TargetMediaID:  "trakt:40",
				SeriesTitle:    "Legacy Undo audit",
				SeasonNumber:   2,
				EpisodeNumber:  n,
			}
			when := at.Add(time.Duration(n) * time.Minute)
			observation := &model.PlaybackObservation{
				SourceKey:  fmt.Sprintf("plex:%s:ep%d:same-occurrence", conn, n),
				WatchedAt:  &when,
				Historical: true,
			}
			if !collector.collect(ctx, item, observation) {
				t.Fatal("fixture not collected")
			}
		}
		queued, err := collector.flush(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return queued
	}

	// 1. Initial batch on conn-a: S2E1-3
	if queued := makeBatchWithConn("conn-a", []int{1, 2, 3}); queued != 1 {
		t.Fatalf("fixture queued=%d", queued)
	}
	pending, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("fixture pending=%+v err=%v", pending, err)
	}
	original := pending[0]

	// Strip SourceKey from stored batch to simulate a legacy pre-SourceKey batch
	originalBatch, err := db.GetHistoryBatch(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range originalBatch {
		originalBatch[i].SourceKey = ""
	}
	encoded, err := json.Marshal(originalBatch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_history_batches SET episodes=? WHERE event_id=?`, string(encoded), original.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, original.ID); err != nil {
		t.Fatal(err)
	}

	// 2. Mark undone
	if err := db.MarkEventUndone(ctx, original.ID); err != nil {
		t.Fatal(err)
	}

	// 3. Repeat scan on conn-a with exact same batch: must be suppressed (0 tasks)
	if queued := makeBatchWithConn("conn-a", []int{1, 2, 3}); queued != 0 {
		t.Fatalf("exact legacy batch was not suppressed on same connection: %d", queued)
	}

	// 4. Smaller poll on conn-a seeing only S2E1: must be suppressed (0 tasks)
	if queued := makeBatchWithConn("conn-a", []int{1}); queued != 0 {
		t.Fatalf("same undone E1 occurrence requeued when poll set shrank: queued=%d", queued)
	}

	// 5. Cross-connection isolation: scanning from a DIFFERENT connection (conn-b) must NOT be suppressed
	if queued := makeBatchWithConn("conn-b", []int{1, 2, 3}); queued != 1 {
		t.Fatalf("different connection conn-b must NOT be suppressed by conn-a undo: queued=%d", queued)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 task for conn-b, got %d", len(pending))
	}
	if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}

	// 6. Expanded set on conn-a: S2E1-4 -> only new E4 should be queued
	if queued := makeBatchWithConn("conn-a", []int{1, 2, 3, 4}); queued != 1 {
		t.Fatalf("new E4 must still be queued on conn-a: %d", queued)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 pending event for E4, got %+v err=%v", pending, err)
	}
	batch, err := db.GetHistoryBatch(ctx, pending[0].ID)
	if err != nil || len(batch) != 1 || batch[0].Number != 4 {
		t.Fatalf("expanded batch must contain exclusively E4, got %+v", batch)
	}
}

func TestLegacyBatchRescanPendingAndContradictory(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	makeBatch := func(numbers []int, keyModifier func(n int) string, dateModifier func(n int) time.Time) (int, error) {
		_, collector := withScanHistoryBatches(ctx, "plex", "connection")
		for _, n := range numbers {
			item := &model.OutboxItem{
				ID:             fmt.Sprint("item-", n),
				IdempotencyKey: fmt.Sprint("episode-", n),
				UserID:         user.ID,
				Tracker:        "trakt",
				MediaType:      "show",
				MediaItemID:    "tvdb:100",
				TargetMediaID:  "trakt:40",
				SeriesTitle:    "Legacy Pending audit",
				SeasonNumber:   2,
				EpisodeNumber:  n,
			}
			when := at.Add(time.Duration(n) * time.Minute)
			if dateModifier != nil {
				when = dateModifier(n)
			}
			sKey := fmt.Sprint("plex:connection:ep", n, ":same-occurrence")
			if keyModifier != nil {
				sKey = keyModifier(n)
			}
			observation := &model.PlaybackObservation{
				SourceKey:  sKey,
				WatchedAt:  &when,
				Historical: true,
			}
			if !collector.collect(ctx, item, observation) {
				t.Fatal("fixture not collected")
			}
		}
		return collector.flush(ctx, s)
	}

	// 1. Initial batch S2E1-3: queued in outbox as pending
	queued, err := makeBatch([]int{1, 2, 3}, nil, nil)
	if err != nil || queued != 1 {
		t.Fatalf("expected 1 queued batch, got %d, err=%v", queued, err)
	}
	pending, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 pending task, got %+v", pending)
	}
	original := pending[0]

	// Simulate legacy batch by stripping SourceKey in sync_history_batches while task remains PENDING in outbox
	originalBatch, err := db.GetHistoryBatch(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range originalBatch {
		originalBatch[i].SourceKey = ""
	}
	encoded, err := json.Marshal(originalBatch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_history_batches SET episodes=? WHERE event_id=?`, string(encoded), original.ID); err != nil {
		t.Fatal(err)
	}

	// 2. Rescan while pending: must NOT conflict, must enrich in-place, and must not create duplicate task (queued = 0)
	queued, err = makeBatch([]int{1, 2, 3}, nil, nil)
	if err != nil {
		t.Fatalf("rescan of pending legacy batch failed: %v", err)
	}
	if queued != 0 {
		t.Fatalf("rescan of pending batch must not create duplicate tasks: queued=%d", queued)
	}

	// Check that batch in DB was enriched in-place with SourceKey
	enrichedBatch, err := db.GetHistoryBatch(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(enrichedBatch) != 3 || enrichedBatch[0].SourceKey == "" || enrichedBatch[2].SourceKey == "" {
		t.Fatalf("pending batch was not enriched in-place: %+v", enrichedBatch)
	}

	// 3. Rescan with contradictory SourceKey must fail and be rejected
	_, err = makeBatch([]int{1, 2, 3}, func(n int) string {
		if n == 1 {
			return "plex:connection:ep1:CONTRADICTORY"
		}
		return fmt.Sprint("plex:connection:ep", n, ":same-occurrence")
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "history batch source episodes changed") {
		t.Fatalf("expected error on contradictory SourceKey, got: %v", err)
	}

	// 4. Calling SaveHistoryBatch with contradictory date or coordinates for the same event must fail
	differentDate := at.Add(24 * time.Hour)
	err = db.SaveHistoryBatch(ctx, original.ID, []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &differentDate, SourceKey: "plex:connection:ep1:same-occurrence"},
		{Season: 2, Number: 2, WatchedAt: &at, SourceKey: "plex:connection:ep2:same-occurrence"},
		{Season: 2, Number: 3, WatchedAt: &at, SourceKey: "plex:connection:ep3:same-occurrence"},
	})
	if err == nil || !strings.Contains(err.Error(), "history batch source episodes changed") {
		t.Fatalf("expected error on changed episode date, got: %v", err)
	}

	err = db.SaveHistoryBatch(ctx, original.ID, []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &at, SourceKey: "plex:connection:ep1:same-occurrence"},
		{Season: 2, Number: 99, WatchedAt: &at, SourceKey: "plex:connection:ep2:same-occurrence"},
		{Season: 2, Number: 3, WatchedAt: &at, SourceKey: "plex:connection:ep3:same-occurrence"},
	})
	if err == nil || !strings.Contains(err.Error(), "history batch source episodes changed") {
		t.Fatalf("expected error on changed episode coordinates, got: %v", err)
	}
}

func TestHistoricalUndoUpgradeBackfill(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	makeBatchWithConnAndDates := func(conn string, numbers []int, undated bool) int {
		_, collector := withScanHistoryBatches(ctx, "plex", conn)
		for _, n := range numbers {
			item := &model.OutboxItem{
				ID:             fmt.Sprintf("item-%s-%d", conn, n),
				IdempotencyKey: fmt.Sprintf("ep-%s-%d", conn, n),
				UserID:         user.ID,
				Tracker:        "trakt",
				MediaType:      "show",
				MediaItemID:    "tvdb:100",
				TargetMediaID:  "trakt:40",
				SeriesTitle:    "Historical Undo Backfill",
				SeasonNumber:   2,
				EpisodeNumber:  n,
			}
			var when *time.Time
			if !undated {
				w := at.Add(time.Duration(n) * time.Minute)
				when = &w
			}
			observation := &model.PlaybackObservation{
				SourceKey:  fmt.Sprintf("plex:%s:ep%d:same-occurrence", conn, n),
				WatchedAt:  when,
				Historical: true,
			}
			if !collector.collect(ctx, item, observation) {
				t.Fatal("fixture not collected")
			}
		}
		queued, err := collector.flush(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return queued
	}

	// 1. Prepare batch A on conn-1 (dated: S2E1-3)
	if queued := makeBatchWithConnAndDates("conn-1", []int{1, 2, 3}, false); queued != 1 {
		t.Fatalf("fixture A queued=%d", queued)
	}
	pending, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending A %+v", pending)
	}
	eventA := pending[0]
	// strip SourceKey in sync_history_batches to represent legacy batch
	batchA, err := db.GetHistoryBatch(ctx, eventA.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range batchA {
		batchA[i].SourceKey = ""
	}
	encodedA, _ := json.Marshal(batchA)
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_history_batches SET episodes=? WHERE event_id=?`, string(encodedA), eventA.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, eventA.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, eventA.ID); err != nil {
		t.Fatal(err)
	}

	// 2. Prepare batch B on conn-1 (undated: S2E10-11)
	_, collectorB := withScanHistoryBatches(ctx, "plex", "conn-1")
	for _, n := range []int{10, 11} {
		item := &model.OutboxItem{
			ID:             fmt.Sprintf("item-undated-%d", n),
			IdempotencyKey: fmt.Sprintf("ep-undated-%d", n),
			UserID:         user.ID,
			Tracker:        "trakt",
			MediaType:      "show",
			MediaItemID:    "tvdb:200",
			TargetMediaID:  "trakt:50",
			SeriesTitle:    "Undated Show",
			SeasonNumber:   1,
			EpisodeNumber:  n,
		}
		obs := &model.PlaybackObservation{
			SourceKey:  fmt.Sprintf("plex:conn-1:undated-ep%d", n),
			WatchedAt:  nil,
			Historical: true,
		}
		collectorB.collect(ctx, item, obs)
	}
	if queued, err := collectorB.flush(ctx, s); err != nil || queued != 1 {
		t.Fatalf("fixture B queued=%d err=%v", queued, err)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending B %+v", pending)
	}
	eventB := pending[0]
	if err := s.outboxRepo.MarkCompleted(ctx, eventB.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, eventB.ID); err != nil {
		t.Fatal(err)
	}

	// 3. Prepare batch C: undone and then resynced BEFORE migration
	_, collectorC := withScanHistoryBatches(ctx, "plex", "conn-1")
	for _, n := range []int{20, 21} {
		item := &model.OutboxItem{
			ID:             fmt.Sprintf("item-resynced-%d", n),
			IdempotencyKey: fmt.Sprintf("ep-resynced-%d", n),
			UserID:         user.ID,
			Tracker:        "trakt",
			MediaType:      "show",
			MediaItemID:    "tvdb:300",
			TargetMediaID:  "trakt:60",
			SeriesTitle:    "Resynced Show",
			SeasonNumber:   1,
			EpisodeNumber:  n,
		}
		when := at.Add(time.Duration(n) * time.Minute)
		obs := &model.PlaybackObservation{
			SourceKey:  fmt.Sprintf("plex:conn-1:resynced-ep%d", n),
			WatchedAt:  &when,
			Historical: true,
		}
		collectorC.collect(ctx, item, obs)
	}
	if queued, err := collectorC.flush(ctx, s); err != nil || queued != 1 {
		t.Fatalf("fixture C queued=%d err=%v", queued, err)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending C %+v", pending)
	}
	eventC := pending[0]
	if err := s.outboxRepo.MarkCompleted(ctx, eventC.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, eventC.ID); err != nil {
		t.Fatal(err)
	}
	// Resync eventC BEFORE migration (clears undo suppression)
	if err := db.ClearUndoSuppression(ctx, eventC.ID); err != nil {
		t.Fatal(err)
	}

	// 4. Simulate pre-migration database by dropping sync_undo_member_suppressions
	if _, err := db.SQLDB().ExecContext(ctx, `DROP TABLE sync_undo_member_suppressions`); err != nil {
		t.Fatal(err)
	}

	// 5. Close and reopen with database.Open (triggers migration and backfill)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	migratedDB, err := database.Open(s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	db = migratedDB
	s.db = migratedDB
	s.outboxRepo = outbox.NewRepository(migratedDB.SQLDB())

	// 6. Test idempotency with a second start
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	migratedDB2, err := database.Open(s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer migratedDB2.Close()
	db = migratedDB2
	s.db = migratedDB2
	s.outboxRepo = outbox.NewRepository(migratedDB2.SQLDB())

	// 7. Verify eventC (resynced before migration) was NOT backfilled
	var countC int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT count(*) FROM sync_undo_member_suppressions WHERE event_id=?`, eventC.ID).Scan(&countC); err != nil || countC != 0 {
		t.Fatalf("eventC resynced before migration was unexpectedly backfilled, count=%d", countC)
	}

	// 8. Smaller poll on conn-1 with only S2E1: must be suppressed (0 tasks)
	if queued := makeBatchWithConnAndDates("conn-1", []int{1}, false); queued != 0 {
		t.Fatalf("undone E1 requeued on smaller poll after upgrade: queued=%d", queued)
	}

	// 9. Undated poll on conn-1 with S1E10: must be suppressed (0 tasks)
	_, collectorUndated := withScanHistoryBatches(ctx, "plex", "conn-1")
	itemUndated := &model.OutboxItem{
		ID:             "item-undated-10",
		IdempotencyKey: "ep-undated-10",
		UserID:         user.ID,
		Tracker:        "trakt",
		MediaType:      "show",
		MediaItemID:    "tvdb:200",
		TargetMediaID:  "trakt:50",
		SeriesTitle:    "Undated Show",
		SeasonNumber:   1,
		EpisodeNumber:  10,
	}
	obsUndated := &model.PlaybackObservation{
		SourceKey:  "plex:conn-1:undated-ep10",
		WatchedAt:  nil,
		Historical: true,
	}
	collectorUndated.collect(ctx, itemUndated, obsUndated)
	if queued, err := collectorUndated.flush(ctx, s); err != nil || queued != 0 {
		t.Fatalf("undated undone episode was not suppressed after backfill: queued=%d err=%v", queued, err)
	}

	// 10. Expanded poll on conn-1 with S2E1-4: only new E4 must be queued!
	if queued := makeBatchWithConnAndDates("conn-1", []int{1, 2, 3, 4}, false); queued != 1 {
		t.Fatalf("expected 1 task for new E4, got %d", queued)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected pending task for E4, got %+v", pending)
	}
	newBatch, err := db.GetHistoryBatch(ctx, pending[0].ID)
	if err != nil || len(newBatch) != 1 || newBatch[0].Number != 4 {
		t.Fatalf("expected only E4 in new batch, got %+v", newBatch)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}

	// 11. Different connection (conn-2) seeing S2E1-3: must NOT be suppressed
	if queued := makeBatchWithConnAndDates("conn-2", []int{1, 2, 3}, false); queued != 1 {
		t.Fatalf("different connection conn-2 must not be suppressed: queued=%d", queued)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 task for conn-2, got %d", len(pending))
	}
	if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}

	// 12. Explicit resync of eventA after migration: clears suppression and re-enqueues
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+eventA.ID+"/resync", session, nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("resync failed: %d %s", rec.Code, rec.Body.String())
	}
	var countA int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT count(*) FROM sync_undo_member_suppressions WHERE event_id=?`, eventA.ID).Scan(&countA); err != nil || countA != 0 {
		t.Fatalf("expected 0 member suppression rows after resync, got %d", countA)
	}
}

func TestLegacyParentKeyFallbackUpgradeIntegration(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	makeBatchWithConn := func(conn string, numbers []int) int {
		_, collector := withScanHistoryBatches(ctx, "plex", conn)
		for _, n := range numbers {
			item := &model.OutboxItem{
				ID:             fmt.Sprintf("item-%s-%d", conn, n),
				IdempotencyKey: fmt.Sprintf("ep-%s-%d", conn, n),
				UserID:         user.ID,
				Tracker:        "trakt",
				MediaType:      "show",
				MediaItemID:    "tvdb:100",
				TargetMediaID:  "trakt:40",
				SeriesTitle:    "Parent Fallback Audit",
				SeasonNumber:   2,
				EpisodeNumber:  n,
			}
			when := at.Add(time.Duration(n) * time.Minute)
			observation := &model.PlaybackObservation{
				SourceKey:  fmt.Sprintf("plex:%s:ep%d:same-occurrence", conn, n),
				WatchedAt:  &when,
				Historical: true,
			}
			if !collector.collect(ctx, item, observation) {
				t.Fatal("fixture not collected")
			}
		}
		queued, err := collector.flush(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return queued
	}

	if queued := makeBatchWithConn("connection", []int{1, 2, 3}); queued != 1 {
		t.Fatalf("fixture queued=%d", queued)
	}
	pending, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending %+v", pending)
	}
	original := pending[0]
	originalBatch, err := db.GetHistoryBatch(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range originalBatch {
		originalBatch[i].SourceKey = ""
	}
	encoded, _ := json.Marshal(originalBatch)
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_history_batches SET episodes=? WHERE event_id=?`, string(encoded), original.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, original.ID); err != nil {
		t.Fatal(err)
	}

	// Corrupt member suppression rows to simulate v1 fallback (all members having parent's source_key)
	parentSourceKey := "plex:connection:ep3:same-occurrence"
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_undo_member_suppressions SET source_key=? WHERE event_id=?`, parentSourceKey, original.ID); err != nil {
		t.Fatal(err)
	}

	// Reopen with database.Open: repairLegacyParentKeyFallback must fix the attribution
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	migratedDB, err := database.Open(s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	db = migratedDB
	s.db = migratedDB
	s.outboxRepo = outbox.NewRepository(migratedDB.SQLDB())

	// Exact batch must be suppressed
	if queued := makeBatchWithConn("connection", []int{1, 2, 3}); queued != 0 {
		t.Fatalf("exact batch was not suppressed: %d", queued)
	}

	// Smaller poll seeing only E1 must be suppressed
	if queued := makeBatchWithConn("connection", []int{1}); queued != 0 {
		t.Fatalf("smaller poll was not suppressed: %d", queued)
	}

	// Expanded set (1-4): only new E4 must be queued
	if queued := makeBatchWithConn("connection", []int{1, 2, 3, 4}); queued != 1 {
		t.Fatalf("expanded set must queue only E4: %d", queued)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 task for E4, got %+v", pending)
	}
	batch, err := db.GetHistoryBatch(ctx, pending[0].ID)
	if err != nil || len(batch) != 1 || batch[0].Number != 4 {
		t.Fatalf("expected batch with only E4, got %+v", batch)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}

	// Different connection must NOT be suppressed
	if queued := makeBatchWithConn("different-conn", []int{1, 2, 3}); queued != 1 {
		t.Fatalf("different connection must not be suppressed: %d", queued)
	}
	pending, err = s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 task for different connection, got %+v", pending)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}

	// Second startup: must be idempotent
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	dbSecond, err := database.Open(s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dbSecond.Close()
	db = dbSecond
	s.db = dbSecond
	s.outboxRepo = outbox.NewRepository(dbSecond.SQLDB())

	if queued := makeBatchWithConn("connection", []int{1, 2, 3}); queued != 0 {
		t.Fatalf("exact batch was not suppressed after second startup: %d", queued)
	}
}
