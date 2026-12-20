package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestPlexPollRequiresThresholdAndDeduplicatesSession(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	server.httpClient = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"users":[{"id":123,"username":"testuser","title":"Test User","admin":true}]}`
		if r.URL.Path == "/api/v2/user" {
			body = `{"id":123,"username":"testuser"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}

	position := int64(20000)
	completedAt := int64(0)
	now := time.Now().UTC().Unix()
	old := time.Now().UTC().Add(-2 * time.Hour).Unix()
	mockPlex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","type":"show","title":"Anime"}]}}`))
		case "/status/sessions":
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"size":1,"Metadata":[{"ratingKey":"101","type":"episode","title":"One","index":1,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","librarySectionID":1,"librarySectionTitle":"Anime","duration":100000,"viewOffset":%d,"Session":{"id":"stable-playback"},"User":{"title":"testuser"},"Player":{"state":"playing"}}]}}`, position)
		case "/status/sessions/history/all":
			if completedAt > 0 {
				_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"101","type":"episode","userName":"testuser","viewedAt":%d}]}}`, completedAt)
				return
			}
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"999","type":"episode","accountID":987,"viewedAt":%d}]}}`, now)
		case "/library/sections/1/all":
			if r.URL.Query().Get("type") == "" {
				// Saved undated flags are reconciled separately from recent plays.
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
				return
			}
			if r.URL.Query().Get("type") != "4" || r.URL.Query().Get("lastViewedAt>>") == "" {
				t.Errorf("poll did not query recent episode watch state: %s", r.URL.String())
			}
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[
				{"ratingKey":"105","type":"episode","title":"Episode 5","index":5,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":1,"lastViewedAt":%d},
				{"ratingKey":"106","type":"episode","title":"Episode 6","index":6,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":1,"lastViewedAt":%d},
				{"ratingKey":"104","type":"episode","title":"Episode 4","index":4,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":1,"lastViewedAt":%d},
				{"ratingKey":"107","type":"episode","title":"Previous watched but now 20 percent","index":7,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":3,"lastViewedAt":%d,"duration":100000,"viewOffset":20000}
			]}}`, now, now, old, now)
		case "/library/metadata/200":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"200","type":"show","title":"LOTM","Guid":[{"id":"tvdb://80646"}]}]}}`))
		case "/library/metadata/101":
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"101","type":"episode","title":"One","index":1,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","librarySectionID":1,"librarySectionTitle":"Anime","duration":100000,"lastViewedAt":%d}]}}`, completedAt)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockPlex.Close()

	encToken, err := crypto.Encrypt("fake-plex-token", server.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{
		ID: "conn-manual-poll", UserID: user.ID, ServerType: "plex", ServerName: "TestPlex",
		ServerURL: mockPlex.URL, ServerToken: encToken, RemoteUsername: "testuser",
		AllowedLibs: `["1"]`, IsActive: true, WebhookSecret: "threshold-secret",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{
		ID: "auth-manual-poll", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, SyncAnime: true,
	}); err != nil {
		t.Fatal(err)
	}
	mapDir := filepath.Join(server.cfg.DataDir, "mappings")
	if err := os.MkdirAll(mapDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mapDir, "anime_mapping.json"), []byte(`{"tvdb_show:80646:s1":{"mal:12345":{"1-12":"1-12"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	server.SetMappingsService(mappings.NewService(server.cfg.DataDir, nil))
	repo := outbox.NewRepository(db.SQLDB())
	server.SetOutboxEngine(outbox.NewEngine(repo, &mockSyncDispatcher{}))

	for i := 0; i < 3; i++ {
		if i == 1 {
			position = 85000
		}
		if i == 2 {
			position = 90000
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("poll %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if i == 0 {
			items, err := repo.FetchPending(context.Background(), 20)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if item.EpisodeNumber == 1 {
					t.Fatalf("20 percent session was queued: %+v", item)
				}
			}
		}
		time.Sleep(1100 * time.Millisecond)
	}
	// Plex may mark the same session watched after Dango crossed 85%.
	// Its later scrobble and completed-history pull still represent one play.
	completedAt = time.Now().UTC().Unix()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	field, err := writer.CreateFormField("payload")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"title":"testuser"},"Metadata":{"ratingKey":"101","type":"episode","title":"One","index":1,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","librarySectionID":1,"librarySectionTitle":"Anime","duration":100000,"viewOffset":90000,"lastViewedAt":%d}}`, completedAt)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	webhook := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/threshold-secret", &body)
	webhook.Header.Set("Content-Type", writer.FormDataContentType())
	webhookResponse := httptest.NewRecorder()
	server.ServeHTTP(webhookResponse, webhook)
	if webhookResponse.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", webhookResponse.Code, webhookResponse.Body.String())
	}
	historyRequest := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
	historyRequest.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	historyResponse := httptest.NewRecorder()
	server.ServeHTTP(historyResponse, historyRequest)
	if historyResponse.Code != http.StatusOK {
		t.Fatalf("history: %d %s", historyResponse.Code, historyResponse.Body.String())
	}
	items, err := repo.FetchPending(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, item := range items {
		if item.EpisodeNumber == 7 {
			t.Fatal("a prior watched flag bypassed the threshold in the metadata scan")
		}
		if item.EpisodeNumber == 1 {
			count++
			t.Logf("same session queued id=%s key=%s", item.ID, item.IdempotencyKey)
		}
	}
	if count != 1 {
		t.Fatalf("identical active playback observed twice queued %d independent E1 events", count)
	}
}
