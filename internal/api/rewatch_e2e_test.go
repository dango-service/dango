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
	gosimkl "github.com/dango-service/go-simkl"
)

func fuzzyDateJSON(d string) string {
	if len(d) != 10 {
		return "null"
	}
	var y, m, day int
	_, _ = fmt.Sscanf(d, "%d-%d-%d", &y, &m, &day)
	if y == 0 {
		return "null"
	}
	return fmt.Sprintf(`{"year":%d,"month":%d,"day":%d}`, y, m, day)
}

type rewatchMockTracker struct {
	mu         sync.Mutex
	status     string
	progress   int
	repeats    int
	rewatching bool
	startedAt  string
	finishedAt string
}

func (m *rewatchMockTracker) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(m.request)}
}

func (m *rewatchMockTracker) request(r *http.Request) (*http.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	response := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}

	var request struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)

	switch {
	case strings.Contains(request.Query, "Viewer"):
		return response(`{"data":{"Viewer":{"id":1}}}`)
	case strings.Contains(request.Query, "SaveMediaListEntry"):
		if val, ok := request.Variables["status"].(string); ok {
			m.status = val
		}
		if val, ok := request.Variables["progress"].(float64); ok {
			m.progress = int(val)
		}
		if val, ok := request.Variables["repeat"].(float64); ok {
			m.repeats = int(val)
		}
		if val, ok := request.Variables["startedAt"].(map[string]any); ok {
			if y, okY := val["year"].(float64); okY && y > 0 {
				m.startedAt = fmt.Sprintf("%04d-%02d-%02d", int(y), int(val["month"].(float64)), int(val["day"].(float64)))
			} else {
				m.startedAt = ""
			}
		}
		if val, ok := request.Variables["completedAt"].(map[string]any); ok {
			if y, okY := val["year"].(float64); okY && y > 0 {
				m.finishedAt = fmt.Sprintf("%04d-%02d-%02d", int(y), int(val["month"].(float64)), int(val["day"].(float64)))
			} else {
				m.finishedAt = ""
			}
		}
		m.rewatching = m.status == "REPEATING"

		startJSON := fuzzyDateJSON(m.startedAt)
		finishJSON := fuzzyDateJSON(m.finishedAt)
		return response(fmt.Sprintf(`{"data":{"SaveMediaListEntry":{"id":1,"mediaId":10,"status":%q,"progress":%d,"repeat":%d,"startedAt":%s,"completedAt":%s}}}`,
			m.status, m.progress, m.repeats, startJSON, finishJSON))
	case strings.Contains(request.Query, "MediaList("):
		startJSON := fuzzyDateJSON(m.startedAt)
		finishJSON := fuzzyDateJSON(m.finishedAt)
		return response(fmt.Sprintf(`{"data":{"MediaList":{"id":1,"mediaId":10,"status":%q,"progress":%d,"repeat":%d,"startedAt":%s,"completedAt":%s}}}`,
			m.status, m.progress, m.repeats, startJSON, finishJSON))
	default:
		return response(`{"data":{"Media":{"id":10,"title":{"romaji":"Rewatch anime"},"format":"TV","status":"FINISHED","episodes":12}}}`)
	}
}

func TestServerRewatchFullCycle_WebhookToWorker(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	// 1. Enable AutoRewatch, AutoComplete, StartedAt, FinishedAt, Repeats
	if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{
		UserID:       user.ID,
		AutoComplete: true,
		AutoRewatch:  true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{
		StartedAt:            true,
		FinishedAt:           true,
		Repeats:              true,
		UpdateDatesOnRewatch: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Mappings & Tracker Auth
	if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	mapping := `{"tvdb_show:200:s1":{"anilist:10":{"1-12":"1-12"}}}`
	if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(mapping), 0600); err != nil {
		t.Fatal(err)
	}
	s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))

	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist"]}`); err != nil {
		t.Fatal(err)
	}
	encrypted, err := crypto.Encrypt("test-token", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "auth-anilist", UserID: user.ID, Tracker: "anilist",
		AccessToken: encrypted, ClientID: "client", IsEnabled: true, SyncAnime: true,
	}); err != nil {
		t.Fatal(err)
	}

	remoteMedia := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/series200":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"series200","type":"show","title":"Rewatch anime","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://200"}]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteMedia.Close()

	if err := db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "conn-plex", UserID: user.ID, ServerType: "plex",
		ServerURL: remoteMedia.URL, ServerToken: encrypted,
		RemoteUserID: "plex-user", RemoteUsername: user.Username,
		WebhookSecret: "plex-secret", IsActive: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-seed mock tracker as already COMPLETED from first viewing
	trackerMock := &rewatchMockTracker{
		status:     "COMPLETED",
		progress:   12,
		repeats:    0,
		rewatching: false,
		startedAt:  "2026-01-10",
		finishedAt: "2026-01-15",
	}

	dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, trackerMock.client(), nil, nil, nil, nil)
	dispatcher.SetMappingsService(s.mappingsSvc)
	engine := outbox.NewEngine(s.outboxRepo, dispatcher)
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	engine.Start(workerCtx)
	defer engine.Stop()

	// STEP 1: Rewatch Episode 1 via Plex webhook
	rewatchPlayTime := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC).Unix()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	field, _ := writer.CreateFormField("payload")
	_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"ep1","type":"episode","index":1,"parentIndex":1,"title":"One","grandparentTitle":"Rewatch anime","grandparentRatingKey":"series200","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, rewatchPlayTime)
	_ = writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/plex-secret", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook ep 1: %d %s", rec.Code, rec.Body.String())
	}

	// Wait for worker to process episode 1
	deadline := time.Now().Add(15 * time.Second)
	for {
		trackerMock.mu.Lock()
		st := trackerMock.status
		rep := trackerMock.repeats
		fin := trackerMock.finishedAt
		trackerMock.mu.Unlock()
		if st == "REPEATING" {
			if fin != "" {
				t.Fatalf("expected finishedAt to be cleared on rewatch start, got %q", fin)
			}
			if rep != 0 {
				t.Fatalf("expected repeat count to NOT increment when starting episode 1, got %d", rep)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker timed out processing ep 1 rewatch; tracker status=%q", st)
		}
		time.Sleep(30 * time.Millisecond)
	}

	// STEP 2: Finish Rewatch (Episode 12) via Plex webhook
	finishPlayTime := time.Date(2026, 6, 10, 22, 0, 0, 0, time.UTC).Unix()
	body.Reset()
	writer = multipart.NewWriter(&body)
	field, _ = writer.CreateFormField("payload")
	_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"ep12","type":"episode","index":12,"parentIndex":1,"title":"Twelve","grandparentTitle":"Rewatch anime","grandparentRatingKey":"series200","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, finishPlayTime)
	_ = writer.Close()

	req = httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/plex-secret", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook ep 12: %d %s", rec.Code, rec.Body.String())
	}

	// Wait for worker to complete episode 12
	deadline = time.Now().Add(15 * time.Second)
	for {
		trackerMock.mu.Lock()
		st := trackerMock.status
		rep := trackerMock.repeats
		fin := trackerMock.finishedAt
		trackerMock.mu.Unlock()
		if st == "COMPLETED" && rep == 1 {
			if fin != "2026-06-10" {
				t.Fatalf("expected finishedAt 2026-06-10, got %q", fin)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker timed out completing rewatch; status=%q repeats=%d", st, rep)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestJellyfinRewatch_Webhook(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	_ = db.UpsertSyncSettings(ctx, &model.SyncSettings{AutoComplete: true, AutoRewatch: true})
	_ = db.SaveSyncRules(ctx, user.ID, &model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true, UpdateDatesOnRewatch: true})

	_ = os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755)
	mapping := `{"tvdb_show:300:s1":{"anilist:30":{"1-12":"1-12"}}}`
	_ = os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(mapping), 0600)
	s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist"]}`)

	encrypted, _ := crypto.Encrypt("test-token", s.encKey)
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "auth-al-jf", UserID: user.ID, Tracker: "anilist",
		AccessToken: encrypted, ClientID: "client", IsEnabled: true, SyncAnime: true,
	})

	remoteJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/jf-user/Items/jf-ep1":
			_, _ = w.Write([]byte(`{"Id":"jf-ep1","Type":"Episode","Name":"One","SeriesId":"jf-series","ParentId":"jf-series","UserData":{"Played":true}}`))
		case "/Users/jf-user/Items/jf-series":
			_, _ = w.Write([]byte(`{"Id":"jf-series","Type":"Series","Name":"Rewatch anime","ParentId":"jf-lib","ProviderIds":{"Tvdb":"300"},"Genres":["Anime"]}`))
		case "/Users/jf-user/Items/jf-lib":
			_, _ = w.Write([]byte(`{"Id":"jf-lib","Type":"CollectionFolder","Name":"Anime"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteJF.Close()

	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "conn-jf", UserID: user.ID, ServerType: "jellyfin",
		ServerURL: remoteJF.URL, ServerToken: encrypted,
		RemoteUserID: "jf-user", RemoteUsername: user.Username,
		WebhookSecret: "jf-secret", IsActive: true,
	})

	trackerMock := &rewatchMockTracker{
		status:     "COMPLETED",
		progress:   12,
		repeats:    0,
		startedAt:  "2026-01-01",
		finishedAt: "2026-01-10",
	}

	dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, trackerMock.client(), nil, nil, nil, nil)
	dispatcher.SetMappingsService(s.mappingsSvc)
	engine := outbox.NewEngine(s.outboxRepo, dispatcher)
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	engine.Start(workerCtx)
	defer engine.Stop()

	// Send Jellyfin webhook for Episode 1 rewatch
	body := fmt.Sprintf(`{"NotificationType":"PlaybackStop","UserId":"jf-user","Username":%q,"ItemId":"jf-ep1","ItemType":"Episode","Name":"One","SeriesName":"Rewatch anime","SeasonNumber":1,"EpisodeNumber":1,"PlayedToCompletion":true,"UtcTimestamp":"2026-07-01T20:00:00Z","ProviderIds":{"Tvdb":"300"}}`, user.Username)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/jf-secret", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	t.Logf("jellyfin webhook code=%d body=%s", rec.Code, rec.Body.String())
	if rec.Code != http.StatusOK {
		t.Fatalf("jellyfin webhook: %d %s", rec.Code, rec.Body.String())
	}
	pending, _ := s.outboxRepo.FetchPending(ctx, 10)
	t.Logf("pending count=%d", len(pending))

	deadline := time.Now().Add(15 * time.Second)
	for {
		trackerMock.mu.Lock()
		st := trackerMock.status
		rep := trackerMock.repeats
		fin := trackerMock.finishedAt
		trackerMock.mu.Unlock()
		if st == "REPEATING" {
			if fin != "" {
				t.Fatalf("expected finishedAt to be cleared on rewatch start, got %q", fin)
			}
			if rep != 0 {
				t.Fatalf("expected repeat count to NOT increment when starting episode 1, got %d", rep)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for jellyfin ep 1 rewatch; tracker status=%q", st)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestSimklRewatchSafety_NonPremium(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	_ = db.UpsertSyncSettings(ctx, &model.SyncSettings{AutoComplete: true, AutoRewatch: true})
	_ = db.SaveSyncRules(ctx, user.ID, &model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true, UpdateDatesOnRewatch: true})

	_ = os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755)
	mapping := `{"tvdb_show:400:s1":{"simkl:40":{"1-12":"1-12"}}}`
	_ = os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(mapping), 0600)
	s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["simkl"]}`)

	encrypted, _ := crypto.Encrypt("test-simkl-token", s.encKey)
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "auth-simkl", UserID: user.ID, Tracker: "simkl",
		AccessToken: encrypted, ClientID: "client", IsEnabled: true, SyncAnime: true,
	})

	// Simkl mock: simulate an account where episode 1 is already watched, and returning a VIP error if rewatch attempted
	simklServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/sync/all-items"):
			// Return list indicating all 12 episodes were already watched
			_, _ = w.Write([]byte(`{"anime":[{"status":"completed","watched_episodes_count":12,"show":{"ids":{"simkl":40}},"seasons":[{"number":1,"episodes":[{"number":1},{"number":2},{"number":3},{"number":4},{"number":5},{"number":6},{"number":7},{"number":8},{"number":9},{"number":10},{"number":11},{"number":12}]}]}]}`))
		case strings.Contains(r.URL.Path, "/sync/history"):
			// If a rewatch write arrives, simulate Simkl VIP error for non-premium accounts
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"Rewatch is a VIP feature"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer simklServer.Close()

	remoteMedia := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"series400","type":"show","title":"Simkl anime","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://400"}]}]}}`))
	}))
	defer remoteMedia.Close()

	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "conn-simkl-plex", UserID: user.ID, ServerType: "plex",
		ServerURL: remoteMedia.URL, ServerToken: encrypted,
		RemoteUserID: "plex-user", RemoteUsername: user.Username,
		WebhookSecret: "plex-simkl-secret", IsActive: true,
	})

	simklOpts := []gosimkl.ClientOption{gosimkl.WithBaseURL(simklServer.URL)}
	dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, simklServer.Client(), nil, nil, nil, simklOpts)
	dispatcher.SetMappingsService(s.mappingsSvc)
	engine := outbox.NewEngine(s.outboxRepo, dispatcher)
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	engine.Start(workerCtx)
	defer engine.Stop()

	// Scrobble Episode 1 rewatch
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	field, _ := writer.CreateFormField("payload")
	_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"simkl-ep1","type":"episode","index":1,"parentIndex":1,"title":"One","grandparentTitle":"Simkl anime","grandparentRatingKey":"series400","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, time.Now().Unix())
	_ = writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/plex-simkl-secret", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}

	pending, _ := s.outboxRepo.FetchPending(ctx, 10)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending item, got %d", len(pending))
	}
	taskID := pending[0].ID

	// Wait for worker to handle the rewatch task
	deadline := time.Now().Add(15 * time.Second)
	for {
		item, err := db.GetOutboxItemByID(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status == "superseded" || item.Status == "completed" {
			// Succeeded gracefully: did not fail or deadlock in dead-letter queue!
			break
		}
		if item.Status == "dead" {
			t.Fatalf("task was marked dead due to VIP error: %v", item.LastError)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for task to process; status=%s error=%v", item.Status, item.LastError)
		}
		time.Sleep(30 * time.Millisecond)
	}
}
