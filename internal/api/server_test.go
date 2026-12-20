package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/api"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/database"
)

func setupTestServer(t *testing.T) (*api.Server, *database.DB) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "dango_api_test.db")

	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := &config.Config{
		Port:    8787,
		DBPath:  dbPath,
		DataDir: dir,
		Debug:   true,
	}

	srv := api.NewServer(cfg, db)
	return srv, db
}

func TestServer_SetupAndAuthFlow(t *testing.T) {
	srv, _ := setupTestServer(t)

	// 1. Initial request to / should redirect to /setup.html and include security headers
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/setup.html" {
		t.Fatalf("expected redirect to /setup.html, got %s", loc)
	}

	// Verify Defensive Security Headers
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing X-Content-Type-Options header")
	}
	if rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Errorf("missing X-Frame-Options header")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("missing Content-Security-Policy header")
	}

	// 2. Test Input Validation Rejections during setup
	// A. Invalid username characters
	badUserBody := `{"username":"admin/root!","password":"Administrator123!","display_name":"Bad"}`
	req = httptest.NewRequest("POST", "/api/v1/setup", strings.NewReader(badUserBody))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for bad username characters, got %d", rec.Code)
	}

	// B. Password too short (<8)
	shortPwBody := `{"username":"admin","password":"123","display_name":"Short"}`
	req = httptest.NewRequest("POST", "/api/v1/setup", strings.NewReader(shortPwBody))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for short password, got %d", rec.Code)
	}

	// 3. Perform valid setup
	setupBody := `{"username":"admin","password":"Administrator123!"}`
	req = httptest.NewRequest("POST", "/api/v1/setup", strings.NewReader(setupBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("setup failed with status %d: %s", rec.Code, rec.Body.String())
	}

	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie after setup")
	}
	sessionCookie := cookies[0]

	// 4. Second setup call must be rejected (idempotency guard)
	req = httptest.NewRequest("POST", "/api/v1/setup", strings.NewReader(setupBody))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 on duplicate setup, got %d", rec.Code)
	}

	// 5. Request / with session cookie should serve index.html (200 OK)
	req = httptest.NewRequest("GET", "/", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for index.html with valid session, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "dango") {
		t.Errorf("expected index.html content to contain 'dango'")
	}

	// 6. Test /api/v1/status
	req = httptest.NewRequest("GET", "/api/v1/status", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status endpoint failed: %d", rec.Code)
	}
	var statusResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("failed to decode status json: %v", err)
	}
	if statusResp["status"] != "online" || statusResp["version"] != "0.1.0" {
		t.Errorf("unexpected status response: %+v", statusResp)
	}

	ram, ok := statusResp["system_ram"].(map[string]any)
	if !ok || ram["alloc_mib"] == nil {
		t.Fatalf("missing measured heap: %+v", ram)
	}
	if _, found := ram["limit_mib"]; found {
		t.Fatal("status advertised an unmeasured memory limit")
	}
	stats, ok := statusResp["profile_stats"].(map[string]any)
	if !ok || stats["active_servers"] != float64(0) || stats["pending"] != float64(0) || stats["processing"] != float64(0) {
		t.Fatalf("unexpected statistics for a new profile: %+v", stats)
	}

	// 7. Test /api/v1/auth/me
	req = httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("/api/v1/auth/me failed: %d", rec.Code)
	}
	var meResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &meResp)
	if meResp["current_user"] == nil {
		t.Errorf("expected current_user in me response")
	}

	// 8. Test Protected Endpoint without auth -> must return 401
	unauthReq := httptest.NewRequest("GET", "/api/v1/integrations", nil)
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized without session, got %d", unauthRec.Code)
	}

	// 9. Test Protected Endpoint with auth -> must return 200
	authReq := httptest.NewRequest("GET", "/api/v1/integrations", nil)
	authReq.AddCookie(sessionCookie)
	authRec := httptest.NewRecorder()
	srv.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Errorf("expected 200 OK with session, got %d", authRec.Code)
	}

	// 10. Test Admin Config Endpoint with auth -> must return 200 text/yaml
	cfgReq := httptest.NewRequest("GET", "/api/v1/config", nil)
	cfgReq.AddCookie(sessionCookie)
	cfgRec := httptest.NewRecorder()
	srv.ServeHTTP(cfgRec, cfgReq)
	if cfgRec.Code != http.StatusOK {
		t.Errorf("expected 200 OK for admin config, got %d", cfgRec.Code)
	}

	// 11. Test Logout
	req = httptest.NewRequest("POST", "/api/v1/auth/logout", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout failed: %d", rec.Code)
	}

	// 12. Test Login with credentials
	loginBody := `{"username":"admin","password":"Administrator123!"}`
	req = httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewBufferString(loginBody))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d - %s", rec.Code, rec.Body.String())
	}
	loginCookies := rec.Result().Cookies()
	if len(loginCookies) == 0 {
		t.Fatalf("expected session cookie after login")
	}
	loginCookie := loginCookies[0]

	// 13. Ensure anonymous mode cannot be enabled and login remains strictly mandatory
	legacyPayload := `{"basic_auth_enabled":false,"basic_auth_username":"admin","basic_auth_password":""}`
	req = httptest.NewRequest("POST", "/api/v1/integrations/sync-options", strings.NewReader(legacyPayload))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(loginCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when saving sync options, got %d: %s", rec.Code, rec.Body.String())
	}

	// Root and static dashboard without auth must redirect to /login.html
	unauthRootReq := httptest.NewRequest("GET", "/", nil)
	unauthRootRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRootRec, unauthRootReq)
	if unauthRootRec.Code != http.StatusFound || unauthRootRec.Header().Get("Location") != "/login.html" {
		t.Errorf("expected 302 redirect to /login.html, got %d (loc: %s)", unauthRootRec.Code, unauthRootRec.Header().Get("Location"))
	}

	unauthIndexReq := httptest.NewRequest("GET", "/index.html", nil)
	unauthIndexRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthIndexRec, unauthIndexReq)
	if unauthIndexRec.Code != http.StatusFound || unauthIndexRec.Header().Get("Location") != "/login.html" {
		t.Errorf("expected 302 redirect to /login.html for /index.html, got %d (loc: %s)", unauthIndexRec.Code, unauthIndexRec.Header().Get("Location"))
	}

	// Private API endpoints without auth must return 401
	unauthMeReq := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	unauthMeRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthMeRec, unauthMeReq)
	if unauthMeRec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for /api/v1/auth/me without auth, got %d", unauthMeRec.Code)
	}

	unauthOptionsReq := httptest.NewRequest("GET", "/api/v1/integrations/sync-options", nil)
	unauthOptionsRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthOptionsRec, unauthOptionsReq)
	if unauthOptionsRec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for /api/v1/integrations/sync-options without auth, got %d", unauthOptionsRec.Code)
	}

	// Setup page when users already exist must redirect to /login.html
	unauthSetupReq := httptest.NewRequest("GET", "/setup.html", nil)
	unauthSetupRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthSetupRec, unauthSetupReq)
	if unauthSetupRec.Code != http.StatusFound || unauthSetupRec.Header().Get("Location") != "/login.html" {
		t.Errorf("expected 302 redirect to /login.html for /setup.html with existing users, got %d (loc: %s)", unauthSetupRec.Code, unauthSetupRec.Header().Get("Location"))
	}

	// Verify real HTTP/1.1 TCP server drains small POST bodies on early 403 / empty-body POST routes without TCP RST
	ts := httptest.NewServer(srv)
	defer ts.Close()
	client := &http.Client{}

	tokReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/user/tokens", strings.NewReader(`{"name":"http11-drain-check"}`))
	tokReq.Header.Set("Content-Type", "application/json")
	tokReq.AddCookie(loginCookie)
	tokResp, err := client.Do(tokReq)
	if err != nil || tokResp.StatusCode != http.StatusOK {
		t.Fatalf("failed to create test API token: err=%v resp=%+v", err, tokResp)
	}
	var tokBody map[string]any
	_ = json.NewDecoder(tokResp.Body).Decode(&tokBody)
	_ = tokResp.Body.Close()
	apiToken, _ := tokBody["token"].(string)

	optReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/integrations/sync-options", strings.NewReader(`{"auto_complete":false}`))
	optReq.Header.Set("Content-Type", "application/json")
	optReq.Header.Set("Authorization", "Bearer "+apiToken)
	optResp, err := client.Do(optReq)
	if err != nil {
		t.Fatalf("HTTP/1.1 POST 403 returned connection reset/error: %v", err)
	}
	_ = optResp.Body.Close()
	if optResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for API token sync-options mutation, got %d", optResp.StatusCode)
	}

	wlReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/sync/watchlist", strings.NewReader(`{}`))
	wlReq.Header.Set("Content-Type", "application/json")
	wlReq.AddCookie(loginCookie)
	wlResp, err := client.Do(wlReq)
	if err != nil {
		t.Fatalf("HTTP/1.1 POST /api/v1/sync/watchlist with {} body returned connection reset/error: %v", err)
	}
	_ = wlResp.Body.Close()
	if wlResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for POST /api/v1/sync/watchlist with {}, got %d", wlResp.StatusCode)
	}

	// Verify dynamic build version propagates through Config.Version into /api/v1/status
	verDir := t.TempDir()
	verDB, err := database.Open(filepath.Join(verDir, "ver.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer verDB.Close()
	verSrv := api.NewServer(&config.Config{Port: 8787, DBPath: filepath.Join(verDir, "ver.db"), DataDir: verDir, SecretKey: "ver-secret", Version: "0.2.0-rc1"}, verDB)
	defer verSrv.Close()
	verSetupRec := httptest.NewRecorder()
	verSrv.ServeHTTP(verSetupRec, httptest.NewRequest("POST", "/api/v1/setup", strings.NewReader(`{"username":"veradmin","password":"verpassword123"}`)))
	if verSetupRec.Code != http.StatusOK {
		t.Fatalf("ver setup failed: %d", verSetupRec.Code)
	}
	var verCookie *http.Cookie
	for _, c := range verSetupRec.Result().Cookies() {
		if c.Name == "dango_session" {
			verCookie = c
		}
	}
	verStatReq := httptest.NewRequest("GET", "/api/v1/status", nil)
	verStatReq.AddCookie(verCookie)
	verStatRec := httptest.NewRecorder()
	verSrv.ServeHTTP(verStatRec, verStatReq)
	var verStatBody map[string]any
	_ = json.Unmarshal(verStatRec.Body.Bytes(), &verStatBody)
	if verStatBody["version"] != "0.2.0-rc1" {
		t.Fatalf("expected dynamic version 0.2.0-rc1, got %v", verStatBody["version"])
	}
}
