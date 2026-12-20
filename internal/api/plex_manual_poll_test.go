package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

func TestPollScanFindsManuallyWatchedPlexEpisodes(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	server.httpClient = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"users":[{"id":123,"username":"testuser","title":"Test User","admin":true}]}`
		if r.URL.Path == "/api/v2/user" {
			body = `{"id":123,"username":"testuser"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}

	now := time.Now().UTC().Unix()
	old := time.Now().UTC().Add(-2 * time.Hour).Unix()
	mockPlex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","type":"show","title":"Anime"}]}}`))
		case "/status/sessions":
			_, _ = w.Write([]byte(`{"MediaContainer":{"size":0}}`))
		case "/status/sessions/history/all":
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"999","type":"episode","accountID":987,"viewedAt":%d}]}}`, now)
		case "/library/sections/1/all":
			if r.URL.Query().Get("type") == "" {
				// The poll also checks saved played flags without dates.
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
				return
			}
			if r.URL.Query().Get("type") != "4" || r.URL.Query().Get("lastViewedAt>>") == "" {
				t.Errorf("poll did not query recent episode watch state: %s", r.URL.String())
			}
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[
				{"ratingKey":"105","type":"episode","title":"Episode 5","index":5,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":1,"lastViewedAt":%d},
				{"ratingKey":"106","type":"episode","title":"Episode 6","index":6,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":1,"lastViewedAt":%d},
				{"ratingKey":"104","type":"episode","title":"Episode 4","index":4,"parentIndex":1,"grandparentTitle":"LOTM","grandparentRatingKey":"200","viewCount":1,"lastViewedAt":%d}
			]}}`, now, now, old)
		case "/library/metadata/200":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"200","type":"show","title":"LOTM","Guid":[{"id":"tvdb://80646"}]}]}}`))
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
		AllowedLibs: `["1"]`, IsActive: true,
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

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("poll returned %d: %s", response.Code, response.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["manual_watch_items"] != float64(2) || result["history_items"] != float64(0) || result["poll_checkpoint_advanced"] != true {
		t.Fatalf("manual watch changes were not found: %v", result)
	}
	items, err := repo.FetchPending(context.Background(), 10)
	if err != nil || len(items) != 2 || items[0].EpisodeNumber != 5 || items[1].EpisodeNumber != 6 {
		t.Fatalf("expected both recent source observations in episode order, got items=%+v err=%v", items, err)
	}
}
