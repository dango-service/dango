package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/config"
	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-plex"
	"github.com/google/uuid"
)

func setupTestServer(t *testing.T) (*Server, *database.DB, *model.User, string) {
	t.Helper()

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test_dango.db")

	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}

	cfg := &config.Config{
		Port:      8787,
		DBPath:    dbPath,
		DataDir:   tempDir,
		SecretKey: "test-secret-key-32bytes-for-aes!",
	}

	srv := NewServer(cfg, db)

	// Create test user
	user := &model.User{
		ID:          uuid.NewString(),
		Username:    "testuser",
		DisplayName: "Test User",
		Role:        "admin",
		Enabled:     true,
	}
	if err := db.CreateUser(context.Background(), user); err != nil {
		t.Fatalf("failed to create test user: %v", err)
	}

	// Create test session
	rawToken := auth.GenerateToken()
	tokenHash := auth.HashToken(rawToken)
	sess := &model.UserSession{
		TokenHash: tokenHash,
		UserID:    user.ID,
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	if err := db.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	return srv, db, user, rawToken
}

func TestPlexHandlers_PINFlowAndWebhook(t *testing.T) {
	srv, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	// 1. Mock Plex.tv server for PIN creation and checking
	mockPlexServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/pins" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{
				"id": 999123,
				"code": "plx9",
				"product": "dango",
				"clientIdentifier": "dango-test",
				"expiresIn": 900
			}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/pins/999123" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"id": 999123,
				"code": "plx9",
				"product": "dango",
				"clientIdentifier": "dango-test",
				"authToken": "claimed-plex-auth-token-456"
			}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/resources" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[
				{
					"name": "Tower-PMS",
					"product": "Plex Media Server",
					"provides": "server",
					"clientIdentifier": "pms-uuid-123",
					"connections": [
						{"uri": "http://192.168.1.100:32400", "local": true}
					]
				}
			]`))
			return
		}
	}))
	defer mockPlexServer.Close()

	// Configure server to use mock plex service
	mockPlexSvc := plexconn.NewService("dango-test",
		plex.WithPinsURL(mockPlexServer.URL+"/pins"),
		plex.WithDiscoveryURL(mockPlexServer.URL+"/resources"),
		plex.WithHTTPClient(mockPlexServer.Client()),
	)
	srv.SetPlexService(mockPlexSvc)

	// Step 1: Create PIN
	req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/plex/pin", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created from create PIN, got %d: %s", rec.Code, rec.Body.String())
	}
	var pinResp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&pinResp); err != nil {
		t.Fatalf("failed to decode pin response: %v", err)
	}
	if pinResp["code"] != "plx9" {
		t.Errorf("expected pin code plx9, got %v", pinResp["code"])
	}

	// Step 2: Check PIN (Claim token)
	getCheckReq := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/plex/pin/999123", nil)
	getCheckReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	getCheckRec := httptest.NewRecorder()
	srv.ServeHTTP(getCheckRec, getCheckReq)
	if getCheckRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PIN polling must not mutate state through GET, got %d: %s", getCheckRec.Code, getCheckRec.Body.String())
	}
	checkReq := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/plex/pin/999123", nil)
	checkReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	checkRec := httptest.NewRecorder()
	srv.ServeHTTP(checkRec, checkReq)

	if checkRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from check PIN, got %d: %s", checkRec.Code, checkRec.Body.String())
	}
	var claimResp map[string]any
	if err := json.NewDecoder(checkRec.Body).Decode(&claimResp); err != nil {
		t.Fatalf("failed to decode claim response: %v", err)
	}
	if claimResp["claimed"] != true {
		t.Errorf("expected claimed == true, got %v", claimResp["claimed"])
	}
	webhookSecret, ok := claimResp["webhook_secret"].(string)
	if !ok || webhookSecret == "" {
		t.Fatalf("expected non-empty webhook_secret, got %v", claimResp["webhook_secret"])
	}
	connections, err := db.GetConnectionsByUserID(context.Background(), user.ID)
	if err != nil || len(connections) == 0 {
		t.Fatalf("load claimed Plex connection: connections=%d err=%v", len(connections), err)
	}
	connections[0].RemoteUsername = "testuser"
	connections[0].AllowedLibs = `["1"]`
	if err := db.UpsertConnection(context.Background(), &connections[0]); err != nil {
		t.Fatalf("configure claimed Plex profile/library fixture: %v", err)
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
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(`{"tvdb_show:425445:s1":{"anilist:154587":{"1-12":"1-12"}}}`), 0600); err != nil {
		t.Fatalf("write mapping fixture: %v", err)
	}
	srv.SetMappingsService(mappings.NewService(srv.cfg.DataDir, nil))

	// Step 3: Trigger Webhook with multipart payload
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	// Add dummy thumb part (must be discarded by parser without error)
	thumbPart, err := writer.CreateFormFile("thumb", "thumb.jpg")
	if err != nil {
		t.Fatalf("failed to create thumb part: %v", err)
	}
	_, _ = thumbPart.Write([]byte("fake-image-bytes-jpeg"))

	// Add JSON payload part
	payloadPart, err := writer.CreateFormField("payload")
	if err != nil {
		t.Fatalf("failed to create payload part: %v", err)
	}
	payloadJSON := `{
		"event": "media.scrobble",
		"Account": {"title": "testuser"},
		"Server": {"title": "Tower-PMS"},
		"Player": {"title": "Living Room TV"},
		"Metadata": {
			"type": "episode",
			"title": "A New Beginning",
			"parentTitle": "Season 1",
			"parentIndex": 1,
			"index": 1,
			"grandparentTitle": "Frieren: Beyond Journey's End",
			"librarySectionID": 1,
			"librarySectionTitle": "Anime",
			"ratingKey": 77889,
			"Guid": [
				{"id": "anidb://17617"},
				{"id": "tvdb://425445"}
			]
		}
	}`
	_, _ = payloadPart.Write([]byte(payloadJSON))
	_ = writer.Close()

	webhookReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+webhookSecret, &body)
	webhookReq.Header.Set("Content-Type", writer.FormDataContentType())
	webhookRec := httptest.NewRecorder()
	srv.ServeHTTP(webhookRec, webhookReq)

	if webhookRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from webhook, got %d: %s", webhookRec.Code, webhookRec.Body.String())
	}
	var whResp map[string]any
	if err := json.NewDecoder(webhookRec.Body).Decode(&whResp); err != nil {
		t.Fatalf("failed to decode webhook response: %v", err)
	}
	if whResp["status"] != "queued" {
		t.Errorf("expected status 'queued', got %v (response=%+v)", whResp["status"], whResp)
	}
	if whResp["series"] != "Frieren: Beyond Journey's End" {
		t.Errorf("expected series Frieren: Beyond Journey's End, got %v", whResp["series"])
	}

	// Step 4: Verify task entered Outbox in database
	metrics, err := db.GetOutboxMetrics(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("failed to get outbox metrics: %v", err)
	}
	if metrics["pending"] == 0 {
		t.Errorf("expected pending outbox tasks > 0, got %d", metrics["pending"])
	}

	// Step 5: Test Disconnect
	discReq := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/plex/disconnect", nil)
	discReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	discRec := httptest.NewRecorder()
	srv.ServeHTTP(discRec, discReq)

	if discRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from disconnect, got %d: %s", discRec.Code, discRec.Body.String())
	}

	// Webhook should now return 404
	badWhReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+webhookSecret, &body)
	badWhReq.Header.Set("Content-Type", writer.FormDataContentType())
	badWhRec := httptest.NewRecorder()
	srv.ServeHTTP(badWhRec, badWhReq)

	if badWhRec.Code != http.StatusNotFound {
		t.Errorf("expected 404 after disconnect, got %d", badWhRec.Code)
	}
}

func TestPlexLibrariesRejectsCallerURLOverride(t *testing.T) {
	srv, db, _, sessionToken := setupTestServer(t)
	defer db.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/plex/libraries?server_url=http%3A%2F%2F127.0.0.1%3A1", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)

	if res.Code != http.StatusBadRequest {
		t.Fatalf("expected caller URL override to be rejected before token use, got %d: %s", res.Code, res.Body.String())
	}
}

func TestPlexWebhookRejectsOversizedMultipartBody(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()

	const webhookSecret = "bounded-webhook-test-secret"
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{
		ID:            uuid.NewString(),
		UserID:        user.ID,
		ServerType:    "plex",
		ServerName:    "Fixture Plex",
		WebhookSecret: webhookSecret,
		AllowedLibs:   "[]",
		IsActive:      true,
	}); err != nil {
		t.Fatalf("create webhook fixture: %v", err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("thumb", "oversized.jpg")
	if err != nil {
		t.Fatalf("create thumbnail part: %v", err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("x"), MaxBodyBytes+1024)); err != nil {
		t.Fatalf("write thumbnail fixture: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart fixture: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+webhookSecret, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)

	if res.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected oversized webhook to return 413, got %d: %s", res.Code, res.Body.String())
	}
}

func TestPlexExtendedIntegrationEndpoints(t *testing.T) {
	srv, db, _, sessionToken := setupTestServer(t)
	defer db.Close()

	// 1. POST /api/v1/integrations/plex (Save settings)
	saveBody, _ := json.Marshal(map[string]any{
		"url":               "http://127.0.0.1:32400",
		"token":             "my-plex-secret-token",
		"username":          "Plex User",
		"allowed_libraries": []string{"Anime", "Movies"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/plex", bytes.NewReader(saveBody))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on save plex settings, got %d: %s", rr.Code, rr.Body.String())
	}

	// 2. GET /api/v1/user/plex/status (Connected)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/user/plex/status", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on user plex status, got %d", rr.Code)
	}
	var statusResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &statusResp)
	if statusResp["connected"] != true {
		t.Fatalf("expected connected=true, got %v", statusResp["connected"])
	}

	// 3. GET /api/v1/integrations/plex/users
	req = httptest.NewRequest(http.MethodGet, "/api/v1/integrations/plex/users", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on plex users, got %d", rr.Code)
	}
	var usersList []map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &usersList)
	if len(usersList) != 1 {
		t.Fatalf("expected 1 user, got %d", len(usersList))
	}

	// 4. GET /api/v1/integrations/profiles
	req = httptest.NewRequest(http.MethodGet, "/api/v1/integrations/profiles", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on profiles, got %d", rr.Code)
	}
	var profilesList []map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &profilesList)
	if len(profilesList) != 1 {
		t.Fatalf("expected 1 profile, got %d", len(profilesList))
	}

	// 5. POST /api/v1/integrations/plex/test with mock server
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<MediaContainer/>`))
	}))
	defer testServer.Close()

	srv.SetHTTPClient(testServer.Client())

	testBody, _ := json.Marshal(map[string]any{
		"url":   testServer.URL,
		"token": "test-token",
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/integrations/plex/test", bytes.NewReader(testBody))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on plex test, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestPlexWebhook_ExcludedCollections(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()

	// 1. Configure Excluded Collections rule
	rules := &model.SyncRules{
		ExcludedCollections: []string{"Ignored", "Non-Anime"},
	}
	if err := db.SaveSyncRules(context.Background(), user.ID, rules); err != nil {
		t.Fatalf("failed to save sync rules: %v", err)
	}

	// 2. Create active Plex connection
	webhookSecret := "secret-test-ignored-collection"
	conn := &model.MediaConnection{
		ID:             uuid.NewString(),
		UserID:         user.ID,
		ServerType:     "plex",
		ServerName:     "Home Plex",
		WebhookSecret:  webhookSecret,
		RemoteUsername: "testuser",
		AllowedLibs:    "[]",
		IsActive:       true,
	}
	if err := db.UpsertConnection(context.Background(), conn); err != nil {
		t.Fatalf("failed to create connection: %v", err)
	}

	// 3. Create Webhook Payload with Collection "Ignored"
	payload := plex.WebhookPayload{
		Event: plex.EventMediaScrobble,
		Account: plex.WebhookAccount{
			Title: "testuser",
		},
		Metadata: plex.MetadataItem{
			RatingKey:           "12345",
			Type:                "episode",
			Title:               "Test Ep",
			GrandparentTitle:    "Ignored Anime",
			Index:               1,
			ParentIndex:         1,
			LibrarySectionTitle: "Anime",
			Collection: []plex.TagItem{
				{Tag: "Ignored"},
			},
		},
	}
	payloadBytes, _ := json.Marshal(payload)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormField("payload")
	_, _ = part.Write(payloadBytes)
	_ = writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+webhookSecret, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on webhook, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp["status"] != "ignored" {
		t.Fatalf("expected status=ignored, got: %+v", resp)
	}

	// Verify nothing was enqueued
	pending, _ := srv.outboxRepo.FetchPending(context.Background(), 10)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending outbox items for ignored collection, got %d", len(pending))
	}
}

func TestPlexWebhookPosterCacheDoesNotStoreRatingKeyUnderTVDB(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer srv.Close()
	defer db.Close()

	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode portrait PNG fixture: %v", err)
	}

	plexServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/51":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"51","type":"show","title":"Poster Show","year":2024,"Guid":[{"id":"tvdb://425445"}]}]}}`))
		case "/library/metadata/51/thumb/1":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexServer.Close()

	encToken, err := crypto.Encrypt("plex-tok", srv.encKey)
	if err != nil {
		t.Fatalf("encrypt Plex token: %v", err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{
		ID:             uuid.NewString(),
		UserID:         user.ID,
		ServerType:     "plex",
		ServerName:     "PlexTest",
		ServerURL:      plexServer.URL,
		ServerToken:    encToken,
		RemoteUserID:   "1",
		RemoteUsername: user.Username,
		WebhookSecret:  "plex-poster-key-secret",
		AllowedLibs:    `["Anime"]`,
		IsActive:       true,
	}); err != nil {
		t.Fatalf("upsert Plex connection: %v", err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{
		ID: uuid.NewString(), UserID: user.ID, Tracker: "anilist", AccessToken: "fixture-token",
		IsEnabled: true, SyncAnime: true,
	}); err != nil {
		t.Fatalf("upsert AniList tracker: %v", err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormField("payload")
	_, _ = fmt.Fprintf(part, `{"event":"media.scrobble","Account":{"title":%q},"Metadata":{"ratingKey":"900","type":"episode","title":"Ep 1","grandparentTitle":"Poster Show","grandparentRatingKey":"51","grandparentThumb":"/library/metadata/51/thumb/1","index":1,"parentIndex":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://425445"}]}}`, user.Username)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/plex-poster-key-secret", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if data, _, _ := srv.getPosterImage(context.Background(), "plex_51.jpg"); len(data) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if data, _, _ := srv.getPosterImage(context.Background(), "plex_51.jpg"); len(data) == 0 {
		t.Fatal("expected plex_51.jpg to be cached asynchronously")
	}
	if data, _, _ := srv.getPosterImage(context.Background(), "tvdb_425445.jpg"); len(data) == 0 {
		t.Fatal("expected tvdb_425445.jpg to be cached for real TVDB ID")
	}
	if data, _, _ := srv.getPosterImage(context.Background(), "tvdb_51.jpg"); len(data) > 0 {
		t.Fatalf("local Plex ratingKey 51 must never be cached under tvdb_51.jpg (got %d bytes)", len(data))
	}
}
