package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	jfconn "github.com/dango-service/dango/internal/connections/jellyfin"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-jellyfin"
	"github.com/google/uuid"
)

func TestJellyfinHandlers_ConnectAndWebhook(t *testing.T) {
	srv, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	// Mock Jellyfin server
	mockJellyfin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/Users" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[
				{"Id": "jf-u-101", "Name": "Test User"}
			]`))
			return
		}
		if r.URL.Path == "/Users/jf-u-101/Views" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"Items": [
					{"Id": "anime-view-1", "Name": "Anime 1080p", "CollectionType": "tvshows"}
				]
			}`))
			return
		}
		if r.URL.Path == "/Users/jf-u-101/Items/jf-item-777" {
			_, _ = w.Write([]byte(`{"Id":"jf-item-777","Type":"Episode","Name":"Prologue of the Beginning and the End","ParentId":"anime-view-1","SeriesName":"Steins;Gate (Anime)","UserData":{"Played":true}}`))
			return
		}
		if r.URL.Path == "/Users/jf-u-101/Items/anime-view-1" {
			_, _ = w.Write([]byte(`{"Id":"anime-view-1","Name":"Anime 1080p","Type":"CollectionFolder","CollectionType":"tvshows"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockJellyfin.Close()

	srv.SetJellyfinService(jfconn.NewService("dango-test", jellyfin.WithHTTPClient(mockJellyfin.Client())))

	// Step 1: Connect Jellyfin
	connectBody, _ := json.Marshal(map[string]string{
		"server_url": mockJellyfin.URL,
		"api_key":    "valid-jellyfin-api-key",
		"username":   "Test User",
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/jellyfin/connect", bytes.NewReader(connectBody))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from connect, got %d: %s", rec.Code, rec.Body.String())
	}
	var connResp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&connResp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	webhookSecret, ok := connResp["webhook_secret"].(string)
	if !ok || webhookSecret == "" {
		t.Fatalf("expected non-empty webhook_secret, got %v", connResp["webhook_secret"])
	}
	updateBody, _ := json.Marshal(map[string]string{"server_url": mockJellyfin.URL, "username": "Test User"})
	updateReq := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/jellyfin/connect", bytes.NewReader(updateBody))
	updateReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	updateResp := httptest.NewRecorder()
	srv.ServeHTTP(updateResp, updateReq)
	if updateResp.Code != http.StatusOK {
		t.Fatalf("updating connected Jellyfin without reentering API key: HTTP %d: %s", updateResp.Code, updateResp.Body.String())
	}
	var updated map[string]any
	if err := json.Unmarshal(updateResp.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated["webhook_secret"] != webhookSecret {
		t.Fatalf("editing the same Jellyfin connection rotated its webhook secret")
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{
		ID: uuid.NewString(), UserID: user.ID, Tracker: "anilist", AccessToken: "fixture-token",
		IsEnabled: true, SyncAnime: true,
	}); err != nil {
		t.Fatalf("configure enabled AniList fixture: %v", err)
	}
	mappingsDir := filepath.Join(srv.cfg.DataDir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0755); err != nil {
		t.Fatalf("create mapping fixture directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(`{"tvdb_show:246151:s1":{"anilist:154587":{"1-24":"1-24"}}}`), 0600); err != nil {
		t.Fatalf("write mapping fixture: %v", err)
	}
	srv.SetMappingsService(mappings.NewService(srv.cfg.DataDir, nil))

	// Step 2: Query Libraries
	libReq := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/jellyfin/libraries", nil)
	libReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	libRec := httptest.NewRecorder()
	srv.ServeHTTP(libRec, libReq)

	if libRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from libraries, got %d: %s", libRec.Code, libRec.Body.String())
	}

	// Step 3: Trigger Webhook
	webhookJSON := `{
		"NotificationType": "PlaybackStop",
		"Username": "Test User",
		"ServerName": "Home-Jellyfin",
		"ItemType": "Episode",
		"SeriesName": "Steins;Gate (Anime)",
		"Name": "Prologue of the Beginning and the End",
		"SeasonNumber": 1,
		"EpisodeNumber": 1,
		"PlayedToCompletion": true,
		"ItemId": "jf-item-777",
		"ProviderIds": {
			"AniDB": "7729",
			"Tvdb": "246151"
		}
	}`
	whReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/"+webhookSecret, bytes.NewReader([]byte(webhookJSON)))
	whReq.Header.Set("Content-Type", "application/json")
	whRec := httptest.NewRecorder()
	srv.ServeHTTP(whRec, whReq)

	if whRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from webhook, got %d: %s", whRec.Code, whRec.Body.String())
	}
	var whResp map[string]any
	_ = json.NewDecoder(whRec.Body).Decode(&whResp)
	if whResp["status"] != "queued" {
		t.Errorf("expected status queued, got %v", whResp["status"])
	}

	// Step 4: Verify task entered Outbox in database
	metrics, err := db.GetOutboxMetrics(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("failed to query metrics: %v", err)
	}
	if metrics["pending"] == 0 {
		t.Errorf("expected pending tasks > 0, got %d", metrics["pending"])
	}

	// Step 5: Disconnect
	discReq := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/jellyfin/disconnect", nil)
	discReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	discRec := httptest.NewRecorder()
	srv.ServeHTTP(discRec, discReq)

	if discRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from disconnect, got %d: %s", discRec.Code, discRec.Body.String())
	}
}
