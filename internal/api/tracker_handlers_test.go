package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestTrackerHandlers(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := t.Context()

	t.Run("OAuth URL generation", func(t *testing.T) {
		for _, trk := range []string{"anilist", "mal", "trakt", "simkl"} {
			redirectURI := "https://dango.example.test/api/v1/integrations/oauth-callback"
			body, _ := json.Marshal(map[string]string{
				"tracker":      trk,
				"client_id":    "client-123",
				"redirect_uri": redirectURI,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-url", bytes.NewReader(body))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})

			rr := httptest.NewRecorder()
			server.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("expected 200 for %s, got %d: %s", trk, rr.Code, rr.Body.String())
			}

			var resp map[string]string
			_ = json.NewDecoder(rr.Body).Decode(&resp)
			if resp["auth_url"] == "" {
				t.Errorf("expected non-empty auth_url for %s", trk)
			}
			if trk == "mal" {
				if !strings.Contains(resp["auth_url"], "code_challenge="+resp["code_verifier"]) {
					t.Errorf("mal auth_url must have code_challenge matching code_verifier, got %s", resp["auth_url"])
				}
			}
			if trk == "trakt" && !strings.HasPrefix(resp["auth_url"], "https://auth.trakt.tv/oauth/authorize?") {
				t.Errorf("Trakt auth URL must use its current authorization host, got %s", resp["auth_url"])
			}
			if trk == "trakt" {
				authorizeURL, err := url.Parse(resp["auth_url"])
				if err != nil {
					t.Fatalf("parse Trakt authorization URL: %v", err)
				}
				params := authorizeURL.Query()
				if params.Get("redirect_uri") != redirectURI {
					t.Errorf("Trakt authorization URL redirect_uri = %q, want %q", params.Get("redirect_uri"), redirectURI)
				}
				if params.Get("code_challenge_method") != "S256" || params.Get("code_challenge") == "" {
					t.Errorf("Trakt authorization URL must include an S256 PKCE challenge, got %s", resp["auth_url"])
				}
				verifierHash := sha256.Sum256([]byte(resp["code_verifier"]))
				wantChallenge := base64.RawURLEncoding.EncodeToString(verifierHash[:])
				if params.Get("code_challenge") != wantChallenge {
					t.Errorf("Trakt challenge does not match returned verifier")
				}
				if params.Has("client_secret") {
					t.Errorf("Trakt PKCE authorization URL must not include a Client Secret")
				}
			}
			if trk == "simkl" {
				authorizeURL, err := url.Parse(resp["auth_url"])
				if err != nil {
					t.Fatalf("parse Simkl authorization URL: %v", err)
				}
				params := authorizeURL.Query()
				if params.Get("scope") != "media:read media:write" {
					t.Errorf("Simkl authorization URL scope = %q, want media:read media:write", params.Get("scope"))
				}
				if params.Get("code_challenge_method") != "S256" || params.Get("code_challenge") == "" {
					t.Errorf("Simkl authorization URL must include an S256 PKCE challenge, got %s", resp["auth_url"])
				}
			}
		}
	})

	t.Run("Trakt PKCE rejects insecure redirect URIs", func(t *testing.T) {
		for _, redirectURI := range []string{
			"http://192.0.2.10:8787/api/v1/integrations/oauth-callback",
			"http://localhost:8787/api/v1/integrations/oauth-callback",
			"https://localhost:8787/api/v1/integrations/oauth-callback",
		} {
			body, _ := json.Marshal(map[string]string{
				"tracker":      "trakt",
				"client_id":    "client-123",
				"redirect_uri": redirectURI,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-url", bytes.NewReader(body))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
			resp := httptest.NewRecorder()
			server.ServeHTTP(resp, req)
			if resp.Code != http.StatusBadRequest {
				t.Errorf("expected %q to be rejected, got %d: %s", redirectURI, resp.Code, resp.Body.String())
			}
		}
	})

	t.Run("Trakt PKCE exchange needs only Client ID", func(t *testing.T) {
		redirectURI := "https://dango.example.test/api/v1/integrations/oauth-callback"
		verifier := strings.Repeat("a", 64)
		tokenExchangeSeen := false
		server.SetHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			response := func(body string) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
			}
			switch r.URL.Path {
			case "/oauth/token":
				var payload map[string]string
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode Trakt PKCE token request: %v", err)
				}
				if payload["grant_type"] != "authorization_code" || payload["code"] != "code-123" || payload["redirect_uri"] != redirectURI || payload["code_verifier"] != verifier {
					t.Errorf("unexpected Trakt PKCE token request: %#v", payload)
				}
				if _, ok := payload["client_secret"]; ok {
					t.Errorf("PKCE token request must omit client_secret: %#v", payload)
				}
				tokenExchangeSeen = true
				return response(`{"access_token":"access-123","refresh_token":"refresh-123","token_type":"bearer","expires_in":604800}`), nil
			case "/users/settings":
				if r.Header.Get("Authorization") != "Bearer access-123" {
					t.Errorf("Trakt verification request did not use the exchanged access token")
				}
				return response(`{"user":{"username":"test-trakt-user"}}`), nil
			default:
				t.Errorf("unexpected Trakt request path %s", r.URL.Path)
				return response(`{}`), nil
			}
		})})

		body, _ := json.Marshal(map[string]string{
			"tracker":       "trakt",
			"code":          "code-123",
			"client_id":     "client-123",
			"client_secret": "must-not-be-sent",
			"redirect_uri":  redirectURI,
			"code_verifier": verifier,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-exchange", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		resp := httptest.NewRecorder()
		server.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("expected PKCE exchange to return 200, got %d: %s", resp.Code, resp.Body.String())
		}
		if !tokenExchangeSeen {
			t.Fatal("expected Trakt token exchange request")
		}
		stored, err := db.GetTrackerAuth(ctx, user.ID, "trakt")
		if err != nil || stored == nil || stored.ClientID != "client-123" || stored.ClientSecret != "" {
			t.Fatalf("expected Trakt auth saved with only Client ID, got auth=%#v err=%v", stored, err)
		}
	})

	t.Run("OAuth callback endpoint", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/oauth-callback?code=test-code-123&state=test-state-456", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		body := rr.Body.String()
		if !strings.Contains(body, "test-code-123") || !strings.Contains(body, "test-state-456") {
			t.Errorf("expected response to contain code and state, got: %s", body)
		}
	})

	t.Run("Direct token error when empty or invalid", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"tracker": "anilist",
			"token":   "",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-direct-token", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})

		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for empty token, got %d", rr.Code)
		}
	})

	t.Run("Generic disconnect", func(t *testing.T) {
		// First seed a tracker
		encTok, _ := crypto.Encrypt("tok-123", server.encKey)
		_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID:          "track-auth-1",
			UserID:      user.ID,
			Tracker:     "myanimelist",
			AccessToken: encTok,
			IsEnabled:   true,
		})

		body, _ := json.Marshal(map[string]string{
			"tracker": "mal",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/disconnect", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})

		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		// Verify deleted from db
		auth, _ := db.GetTrackerAuth(ctx, user.ID, "myanimelist")
		if auth != nil {
			t.Error("expected tracker to be deleted")
		}
	})

	t.Run("Sync options endpoint", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"auto_scrobble":     true,
			"min_watch_percent": 90,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})

		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestIsolatedOAuthRequiresMemberClientID(t *testing.T) {
	server, db, admin, adminSession := setupTestServer(t)
	defer db.Close()
	ctx := t.Context()
	member := &model.User{ID: "oauth-member", Username: "oauth-member", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, member); err != nil {
		t.Fatal(err)
	}
	token := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{TokenHash: auth.HashToken(token), UserID: member.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := server.saveTrackerDevCredentials(ctx, admin.ID, "anilist", "server-client", "server-secret"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, "profile_oauth_mode", "isolated"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/integrations/oauth-url", "/api/v1/integrations/oauth-exchange"} {
		for _, tc := range []struct{ session, body string }{
			{token, `{"tracker":"anilist","code":"example"}`},
			{adminSession, `{"tracker":"anilist","profile":"oauth-member","code":"example"}`},
		} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tc.session})
			res := httptest.NewRecorder()
			server.ServeHTTP(res, req)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "own OAuth Client ID") {
				t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
			}
		}
	}
	received := false
	server.SetHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(payload, []byte("server-secret")) {
			t.Fatal("isolated OAuth exchange used the server client secret")
		}
		received = true
		return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})})
	isolatedRequest := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-exchange", strings.NewReader(`{"tracker":"anilist","client_id":"member-client","client_secret":"member-secret","code":"example","redirect_uri":"https://dango.example.test/api/v1/integrations/oauth-callback"}`))
	isolatedRequest.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	isolatedResponse := httptest.NewRecorder()
	server.ServeHTTP(isolatedResponse, isolatedRequest)
	if !received {
		t.Fatalf("isolated exchange did not reach provider: %s", isolatedResponse.Body.String())
	}
	if err := db.SetSetting(ctx, "profile_oauth_mode", "shared"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-url", strings.NewReader(`{"tracker":"anilist","redirect_uri":"https://dango.example.test/api/v1/integrations/oauth-callback"}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "server-client") {
		t.Fatalf("shared OAuth: %d %s", res.Code, res.Body.String())
	}
	for _, tracker := range []string{"simkl", "trakt"} {
		if err := server.saveTrackerDevCredentials(ctx, admin.ID, tracker, "shared-"+tracker, ""); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/oauth-url", strings.NewReader(fmt.Sprintf(`{"tracker":%q,"redirect_uri":"https://dango.example.test/api/v1/integrations/oauth-callback"}`, tracker)))
		request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "shared-"+tracker) {
			t.Fatalf("%s shared OAuth: %d %s", tracker, response.Code, response.Body.String())
		}
	}
}

func TestTraktExpiredSessionReportsNeedsReauthInIntegrations(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := t.Context()

	redirectURI := "https://dango.example.test/api/v1/integrations/oauth-callback"
	encAccess, _ := crypto.Encrypt("old-trakt-access", server.encKey)
	encRefresh, _ := crypto.Encrypt("old-trakt-refresh", server.encKey)
	expired := time.Now().Add(-2 * time.Hour)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID:           "trakt-expired",
		UserID:       user.ID,
		Tracker:      "trakt",
		AccessToken:  encAccess,
		RefreshToken: encRefresh,
		ClientID:     "trakt-client-1",
		RedirectURI:  redirectURI,
		ExpiresAt:    &expired,
		IsEnabled:    true,
		SyncShows:    true,
	}); err != nil {
		t.Fatal(err)
	}

	server.SetHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload["redirect_uri"] != redirectURI {
			t.Errorf("refresh redirect_uri = %q, want %q", payload["redirect_uri"], redirectURI)
		}
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"redirect_uri: Invalid URL"}`)),
			Request:    r,
		}, nil
	})})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/integrations", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/integrations failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Trakt struct {
			Connected   bool   `json:"connected"`
			NeedsReauth bool   `json:"needs_reauth"`
			Status      string `json:"status"`
			LastError   string `json:"last_error"`
		} `json:"trakt"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Trakt.Connected || !resp.Trakt.NeedsReauth || resp.Trakt.Status != "expired" || resp.Trakt.LastError == "" {
		t.Fatalf("expected expired needs_reauth trakt status, got %+v", resp.Trakt)
	}
}
