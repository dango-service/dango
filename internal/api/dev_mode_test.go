package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestAPITokenSettingsBoundaryRespectsDevMode(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "devmode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	admin := &model.User{ID: "admin-1", Username: "admin", PasswordHash: "x", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	sessToken := "session-cookie-secret"
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(sessToken),
		UserID:    admin.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	apiToken := "dango_tok_test_secret"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash:   auth.HashToken(apiToken),
		UserID:      admin.ID,
		Name:        "test-token",
		TokenPrefix: "dango_tok",
	}); err != nil {
		t.Fatal(err)
	}

	check := func(devMode bool) {
		t.Helper()
		srv := NewServer(&config.Config{
			DataDir:   filepath.Join(t.TempDir(), "data"),
			SecretKey: "test-secret",
			DevMode:   devMode,
		}, db)
		defer srv.Close()

		// 1. Read-only GET works with API token in both modes.
		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/sync-options", nil)
		getReq.Header.Set("Authorization", "Bearer "+apiToken)
		getRec := httptest.NewRecorder()
		srv.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("devMode=%v GET sync-options got %d: %s", devMode, getRec.Code, getRec.Body.String())
		}

		// 2. Scrobble works with API token in both modes (returns 400/200 depending on payload, never 403 dev-mode block).
		scrobReq := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", strings.NewReader(`{}`))
		scrobReq.Header.Set("Authorization", "Bearer "+apiToken)
		scrobRec := httptest.NewRecorder()
		srv.ServeHTTP(scrobRec, scrobReq)
		if scrobRec.Code == http.StatusForbidden {
			t.Fatalf("devMode=%v POST scrobble should not hit dev-mode block: %s", devMode, scrobRec.Body.String())
		}

		// 3. Settings/routing/policy/maintenance mutations with API token depend on DevMode.
		blockedPaths := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/v1/integrations/sync-options", `{"auto_complete":true}`},
			{http.MethodPost, "/api/v1/sync/routing", `{"routing":{}}`},
			{http.MethodPut, "/api/v1/rating-policies", `{}`},
			{http.MethodPost, "/api/v1/integrations/disconnect", `{"provider":"mal"}`},
			{http.MethodPost, "/api/v1/sync/pause", `{}`},
		}
		for _, tc := range blockedPaths {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+apiToken)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if !devMode && rec.Code != http.StatusForbidden {
				t.Fatalf("production API token %s %s expected 403, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			if devMode && rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "DANGO_DEV_MODE") {
				t.Fatalf("dev-mode API token %s %s should not be blocked by dev-mode gate: %s", tc.method, tc.path, rec.Body.String())
			}
		}

		// 4. Web UI session cookie always retains full settings access even when DevMode is false.
		sessReq := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"auto_complete":true}`))
		sessReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessToken})
		sessRec := httptest.NewRecorder()
		srv.ServeHTTP(sessRec, sessReq)
		if sessRec.Code != http.StatusOK {
			t.Fatalf("devMode=%v session cookie POST sync-options got %d: %s", devMode, sessRec.Code, sessRec.Body.String())
		}
	}

	check(false)
	check(true)
}
