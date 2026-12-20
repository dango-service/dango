package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
)

// Exercise the real webhook -> outbox worker -> tracker dispatcher -> timeline
// path. The test never inserts an undo snapshot or a completed outbox event.
func TestServerPlaybackCreatesUndoThroughRealWorker(t *testing.T) {
	for _, source := range []string{"plex", "jellyfin"} {
		t.Run(source, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false, SearchFallbackThreshold: 85}); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755); err != nil {
				t.Fatal(err)
			}
			mapping := `{"tvdb_show:100:s1":{"anilist:10":{"1-12":"1-12"},"mal:20":{"1-12":"1-12"},"simkl:30":{"1-12":"1-12"},"trakt:40":{"1-12":"1-12"}}}`
			if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(mapping), 0600); err != nil {
				t.Fatal(err)
			}
			s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
			if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist","myanimelist","simkl","trakt"]}`); err != nil {
				t.Fatal(err)
			}
			encrypted, err := crypto.Encrypt("test-token", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			for _, tracker := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "auth-" + tracker, UserID: user.ID, Tracker: tracker, AccessToken: encrypted, ClientID: "client", IsEnabled: true, SyncAnime: true, SyncShows: true}); err != nil {
					t.Fatal(err)
				}
			}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/library/metadata/series":
					_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"series","type":"show","title":"Worker anime","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://100"}]}]}}`))
				case "/Users/profile/Items/episode":
					_, _ = w.Write([]byte(`{"Id":"episode","Type":"Episode","Name":"Six","SeriesId":"series","ParentId":"series","UserData":{"Played":true}}`))
				case "/Users/profile/Items/series":
					_, _ = w.Write([]byte(`{"Id":"series","Type":"Series","Name":"Worker anime","ParentId":"library","ProviderIds":{"Tvdb":"100"},"Genres":["Anime"]}`))
				case "/Users/profile/Items/library":
					_, _ = w.Write([]byte(`{"Id":"library","Type":"CollectionFolder","Name":"Anime"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "source", UserID: user.ID, ServerType: source, ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "source-secret", IsActive: true}); err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			var req *http.Request
			if source == "plex" {
				writer := multipart.NewWriter(&body)
				field, _ := writer.CreateFormField("payload")
				_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"episode","type":"episode","index":6,"parentIndex":1,"title":"Six","grandparentTitle":"Worker anime","grandparentRatingKey":"series","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, time.Now().Unix())
				_ = writer.Close()
				req = httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/source-secret", &body)
				req.Header.Set("Content-Type", writer.FormDataContentType())
			} else {
				_, _ = fmt.Fprintf(&body, `{"NotificationType":"PlaybackStop","UserId":"profile","Username":%q,"ItemId":"episode","ItemType":"Episode","Name":"Six","SeriesName":"Worker anime","SeasonNumber":1,"EpisodeNumber":6,"PlayedToCompletion":true,"ProviderIds":{"Tvdb":"100"}}`, user.Username)
				req = httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/source-secret", &body)
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("webhook %d: %s", rec.Code, rec.Body.String())
			}
			pending, err := s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(pending) != 4 {
				t.Fatalf("webhook did not queue four real tracker updates: %+v %v response=%s", pending, err, rec.Body.String())
			}
			for _, task := range pending {
				if snapshot, _ := db.GetUndoSnapshot(ctx, task.ID); snapshot != nil {
					t.Fatal("webhook manufactured a tracker snapshot before dispatch")
				}
			}
			remoteState := newUndoWorkerTracker(t)
			dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, remoteState.client(), nil, nil, nil, nil)
			dispatcher.SetMappingsService(s.mappingsSvc)
			engine := outbox.NewEngine(s.outboxRepo, dispatcher)
			workerCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			engine.Start(workerCtx)
			defer engine.Stop()
			deadline := time.Now().Add(22 * time.Second)
			for {
				completed := 0
				for _, task := range pending {
					stored, err := db.GetOutboxItemByID(ctx, task.ID)
					if err != nil {
						t.Fatal(err)
					}
					if stored.Status == "completed" {
						completed++
					}
				}
				if completed == 4 {
					break
				}
				if time.Now().After(deadline) {
					events, _ := db.GetOutboxEvents(ctx, user.ID, 10, 0)
					t.Fatalf("worker did not complete: %+v", events)
				}
				time.Sleep(30 * time.Millisecond)
			}
			// A scheduled cleanup must not lose the snapshot or the Undo button.
			if _, err := s.outboxRepo.PruneByStatus(ctx, user.ID, "completed", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			list := httptest.NewRecorder()
			s.ServeHTTP(list, authenticatedRequest(http.MethodGet, "/api/v1/events", session, nil))
			if list.Code != http.StatusOK {
				t.Fatalf("timeline %d: %s", list.Code, list.Body.String())
			}
			var events []map[string]any
			if err := json.Unmarshal(list.Body.Bytes(), &events); err != nil || len(events) != 4 {
				t.Fatalf("timeline payload: %s %v", list.Body.String(), err)
			}
			for _, event := range events {
				if event["status"] != "completed" || event["can_undo"] != true || event["undo_before"] == nil || event["sync_after"] == nil {
					t.Fatalf("real %s webhook sync missing Undo: %+v", source, event)
				}
			}
			// Render the exact HTTP payload through the shipped timeline function.
			if node, err := exec.LookPath("node"); err == nil {
				command := exec.Command(node, filepath.Join("..", "..", "web", "source_undo_render.test.mjs"), "--stdin")
				command.Stdin = bytes.NewReader(list.Body.Bytes())
				if output, err := command.CombinedOutput(); err != nil {
					t.Fatalf("actual timeline payload did not render Undo: %s %v", output, err)
				}
			} else {
				t.Log("Node unavailable: HTTP eligibility verified; standalone JS rendering tests cover UI")
			}
		})
	}
}

type undoWorkerTracker struct {
	t              *testing.T
	mu             sync.Mutex
	al, mal, simkl int
	history        []int64
}

func newUndoWorkerTracker(t *testing.T) *undoWorkerTracker {
	return &undoWorkerTracker{t: t, al: 5, mal: 5, simkl: 5, history: []int64{1, 2, 3, 4, 5}}
}
func (m *undoWorkerTracker) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(m.request)}
}
func (m *undoWorkerTracker) request(r *http.Request) (*http.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	response := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if strings.Contains(r.URL.Host, "anilist") {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		switch {
		case strings.Contains(request.Query, "Viewer"):
			return response(`{"data":{"Viewer":{"id":1}}}`)
		case strings.Contains(request.Query, "SaveMediaListEntry"):
			m.al = int(request.Variables["progress"].(float64))
			return response(fmt.Sprintf(`{"data":{"SaveMediaListEntry":{"id":1,"mediaId":10,"status":"CURRENT","progress":%d}}}`, m.al))
		case strings.Contains(request.Query, "MediaList("):
			return response(fmt.Sprintf(`{"data":{"MediaList":{"id":1,"mediaId":10,"status":"CURRENT","progress":%d}}}`, m.al))
		default:
			return response(`{"data":{"Media":{"id":10,"idMal":20,"title":{"romaji":"Worker anime"},"format":"TV","status":"RELEASING","episodes":12}}}`)
		}
	}
	if strings.Contains(r.URL.Host, "myanimelist") {
		if r.Method == http.MethodPatch {
			_ = r.ParseForm()
			if raw := r.PostForm.Get("num_watched_episodes"); raw != "" {
				_, _ = fmt.Sscan(raw, &m.mal)
			}
			return response(fmt.Sprintf(`{"status":"watching","num_episodes_watched":%d}`, m.mal))
		}
		return response(fmt.Sprintf(`{"id":20,"title":"Worker anime","num_episodes":12,"status":"currently_airing","my_list_status":{"status":"watching","num_episodes_watched":%d}}`, m.mal))
	}
	if strings.Contains(r.URL.Host, "simkl") {
		if r.Method == http.MethodPost {
			var input struct {
				Anime []struct {
					Episodes []struct {
						Number int `json:"number"`
					} `json:"episodes"`
				} `json:"anime"`
			}
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, entry := range input.Anime {
				for _, episode := range entry.Episodes {
					if episode.Number > m.simkl {
						m.simkl = episode.Number
					}
				}
			}
			return response(`{"added":{"episodes":1}}`)
		}
		var episodes []any
		for ep := 1; ep <= m.simkl; ep++ {
			episodes = append(episodes, map[string]int{"number": ep})
		}
		body, _ := json.Marshal(map[string]any{"anime": []any{map[string]any{"status": "watching", "watched_episodes_count": m.simkl, "show": map[string]any{"ids": map[string]int{"simkl": 30}}, "seasons": []any{map[string]any{"number": 1, "episodes": episodes}}}}})
		return response(string(body))
	}
	if strings.Contains(r.URL.Host, "trakt") {
		if r.Method == http.MethodPost {
			m.history = append(m.history, 6)
			return response(`{"id":6,"action":"scrobble","progress":100}`)
		}
		var history []any
		for _, id := range m.history {
			history = append(history, map[string]any{"id": id, "show": map[string]any{"ids": map[string]int{"trakt": 40}}, "episode": map[string]int{"season": 1, "number": int(id)}})
		}
		body, _ := json.Marshal(history)
		return response(string(body))
	}
	m.t.Errorf("unexpected tracker request %s %s", r.Method, r.URL)
	return response(`{}`)
}
