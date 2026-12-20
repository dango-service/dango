package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func TestFullScanRetainsNativeRewatchStartAndDeduplicatesExactPlayback(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: user.ID, AutoComplete: true, AutoRewatch: true}))
			must(db.SaveSyncRules(ctx, user.ID, &model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true, UpdateDatesOnRewatch: true}))
			must(os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755))
			// Episode 1 belongs to a native tracker entry halfway through
			// the source TV season; retaining just source episode 1 is unsafe.
			must(os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:200:s1":{"anilist:10":{"13-24":"1-12"}}}`), 0600))
			s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
			must(db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist"]}`))
			secret, err := crypto.Encrypt("test-token", s.encKey)
			must(err)
			must(db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "anilist", AccessToken: secret, IsEnabled: true, SyncAnime: true}))
			at := func(value string) time.Time {
				parsed, err := time.Parse(time.RFC3339, value)
				must(err)
				return parsed
			}
			oldFinal := at("2026-01-12T20:00:00Z")
			first, second, newFinal := at("2026-11-17T20:00:00Z"), at("2026-11-18T20:00:00Z"), at("2026-11-19T20:00:00Z")
			addFinal := false
			s.httpClient = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"users":[{"id":1,"username":%q,"title":%q,"admin":true}]}`, user.Username, user.Username)
				if r.URL.Path == "/api/v2/user" {
					body = fmt.Sprintf(`{"id":1,"username":%q}`, user.Username)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/library/sections":
					fmt.Fprint(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"show","title":"Anime"}]}}`)
				case "/library/sections/1/all":
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
				case "/status/sessions/history/all":
					// Deliberately unordered, including an exact duplicate.
					rows := []map[string]any{}
					for _, entry := range []struct {
						key     string
						watched time.Time
					}{{"e14", second}, {"e24", oldFinal}, {"e13", first}, {"e13", first}} {
						rows = append(rows, map[string]any{"ratingKey": entry.key, "type": "episode", "viewedAt": entry.watched.Unix(), "userName": user.Username})
					}
					if addFinal {
						rows = append(rows, map[string]any{"ratingKey": "e24", "type": "episode", "viewedAt": newFinal.Unix(), "userName": user.Username})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": rows}})
				case "/library/metadata/series":
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"series","type":"show","title":"Rewatch anime","librarySectionID":"1","librarySectionTitle":"Anime","Guid":[{"id":"tvdb://200"}]}]}}`)
				case "/library/metadata/e13", "/library/metadata/e14", "/library/metadata/e24":
					key := strings.TrimPrefix(r.URL.Path, "/library/metadata/")
					var episode int
					_, _ = fmt.Sscanf(key, "e%d", &episode)
					fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":%q,"type":"episode","title":"Episode","parentIndex":1,"index":%d,"grandparentRatingKey":"series","grandparentTitle":"Rewatch anime","librarySectionID":"1","librarySectionTitle":"Anime"}]}}`, key, episode)
				case "/Users/profile/Items":
					finalAt := oldFinal
					if addFinal {
						finalAt = newFinal
					}
					rows := []map[string]any{}
					for _, entry := range []struct {
						episode int
						watched time.Time
					}{{14, second}, {24, finalAt}, {13, first}, {13, first}} {
						rows = append(rows, map[string]any{"Id": fmt.Sprintf("e%d", entry.episode), "Type": "Episode", "Name": "Episode", "SeriesId": "series", "SeriesName": "Rewatch anime", "IndexNumber": entry.episode, "ParentIndexNumber": 1, "UserData": map[string]any{"Played": true, "LastPlayedDate": entry.watched.Format(time.RFC3339)}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Items": rows, "TotalRecordCount": len(rows)})
				case "/Users/profile/Items/e13", "/Users/profile/Items/e14", "/Users/profile/Items/e24":
					key := strings.TrimPrefix(r.URL.Path, "/Users/profile/Items/")
					fmt.Fprintf(w, `{"Id":%q,"Type":"Episode","Name":"Episode","SeriesId":"series","ParentId":"series","UserData":{"Played":true}}`, key)
				case "/Users/profile/Items/series":
					fmt.Fprint(w, `{"Id":"series","Type":"Series","Name":"Rewatch anime","ParentId":"library","ProviderIds":{"Tvdb":"200"},"Genres":["Anime"]}`)
				case "/Users/profile/Items/library":
					fmt.Fprint(w, `{"Id":"library","Type":"CollectionFolder","Name":"Anime"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			must(db.UpsertConnection(ctx, &model.MediaConnection{ID: "scan-connection", UserID: user.ID, ServerType: provider, ServerURL: remote.URL, ServerToken: secret, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "scan-secret", IsActive: true}))
			repo := outbox.NewRepository(db.SQLDB())
			s.SetOutboxEngine(outbox.NewEngine(repo, &mockSyncDispatcher{}))
			scan := func(wantQueued int) {
				t.Helper()
				response := httptest.NewRecorder()
				s.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/sync/full-scan?source="+provider, session, nil))
				var result map[string]any
				must(json.Unmarshal(response.Body.Bytes(), &result))
				queued := result["queued_tasks"]
				if provider == "jellyfin" {
					queued = result["tasks_queued"]
				}
				if response.Code != http.StatusOK || queued != float64(wantQueued) {
					t.Fatalf("scan expected %d new tasks: %d %s", wantQueued, response.Code, response.Body.String())
				}
			}
			scan(3)
			pending, err := repo.FetchPending(ctx, 20)
			must(err)
			if len(pending) != 3 {
				t.Fatalf("exact duplicate or missing native episode 1: %+v", pending)
			}
			for index, episode := range []int{24, 13, 14} {
				if pending[index].EpisodeNumber != episode || pending[index].TargetMediaID != "anilist:10" {
					t.Fatalf("lost chronology or applied mapping twice: %+v", pending)
				}
				observation, err := db.GetPlaybackObservation(ctx, pending[index].ID)
				must(err)
				if observation == nil || !observation.Historical || observation.WatchedAt == nil || !observation.WatchedAt.Equal([]time.Time{oldFinal, first, second}[index]) {
					t.Fatalf("episode %d lost its own historical watched time: %+v", episode, observation)
				}
			}
			scan(0)
			unchanged, err := repo.FetchPending(ctx, 20)
			must(err)
			for index := range pending {
				if len(unchanged) != len(pending) || unchanged[index].ID != pending[index].ID || !unchanged[index].UpdatedAt.Equal(pending[index].UpdatedAt) {
					t.Fatalf("repeated full scan changed an exact pending occurrence: before=%+v after=%+v", pending, unchanged)
				}
			}
			tracker := &rewatchMockTracker{status: "COMPLETED", progress: 12, repeats: 2, startedAt: "2026-01-01", finishedAt: "2026-01-12"}
			dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, tracker.client(), nil, nil, nil, nil)
			dispatcher.SetMappingsService(s.mappingsSvc)
			dispatch := func() {
				t.Helper()
				items, err := repo.FetchPending(ctx, 20)
				must(err)
				for _, item := range items {
					err := dispatcher.Dispatch(ctx, &item)
					if errors.Is(err, outbox.ErrSuperseded) {
						must(repo.MarkSuperseded(ctx, item.ID))
					} else {
						must(err)
						must(repo.MarkCompleted(ctx, item.ID))
					}
				}
			}
			dispatch()
			if tracker.status != "REPEATING" || tracker.progress != 2 || tracker.startedAt != "2026-11-17" || tracker.finishedAt != "" || tracker.repeats != 2 {
				t.Fatalf("full scan lost the last native rewatch: %+v", tracker)
			}
			scan(0)
			addFinal = true
			scan(1)
			dispatch()
			if tracker.status != "COMPLETED" || tracker.progress != 12 || tracker.startedAt != "2026-11-17" || tracker.finishedAt != "2026-11-19" || tracker.repeats != 3 {
				t.Fatalf("new viewing was deduplicated or repeat was counted incorrectly: %+v", tracker)
			}
			scan(0)
		})
	}
}
