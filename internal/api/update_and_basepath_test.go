package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/model"
)

func TestUpdateCheckerWithMockServer(t *testing.T) {
	hits := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_ = json.NewEncoder(w).Encode(map[string]string{
			"tag_name": "v0.2.0",
			"html_url": "https://github.com/dango-service/dango/releases/tag/v0.2.0",
		})
	}))
	defer mock.Close()

	t.Setenv("DANGO_UPDATE_CHECK_URL", mock.URL)
	globalUpdateCache = updateCheckCache{}

	s := &Server{cfg: &config.Config{Version: "0.1.0", DevMode: false}}
	admin := &model.User{ID: "u-admin", Username: "admin", Role: "admin", Enabled: true}
	member := &model.User{ID: "u-member", Username: "member", Role: "member", Enabled: true}

	// Member denied
	mReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/update", nil)
	mReq = mReq.WithContext(withAuthKind(withUser(mReq.Context(), member), authKindSession))
	mRec := httptest.NewRecorder()
	s.handleUpdateCheck(mRec, mReq)
	if mRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member, got %d", mRec.Code)
	}

	// Admin gets update available
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/update", nil)
	req = req.WithContext(withAuthKind(withUser(req.Context(), admin), authKindSession))
	rec := httptest.NewRecorder()
	s.handleUpdateCheck(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var res updateCheckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !res.UpdateAvailable || res.LatestVersion != "v0.2.0" {
		t.Fatalf("unexpected update result: %+v", res)
	}

	// Second call hits cache
	rec2 := httptest.NewRecorder()
	s.handleUpdateCheck(rec2, req)
	if hits != 1 {
		t.Fatalf("expected cached response with 1 upstream hit, got %d", hits)
	}

	if compareSemver("v0.2.0", "0.1.9") != 1 || compareSemver("v0.1.0", "0.1.0") != 0 || compareSemver("0.1.0", "v0.2.0") != -1 {
		t.Fatalf("compareSemver failed sanity checks")
	}
}

func TestBasePathRoutingAndHTMLInjection(t *testing.T) {
	if got := config.NormalizeBasePath(" dango/ "); got != "/dango" {
		t.Fatalf("expected /dango, got %q", got)
	}
	if got := config.NormalizeBasePath("/"); got != "" {
		t.Fatalf("expected empty base path for /, got %q", got)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"online"}`))
	})
	s := &Server{
		cfg: &config.Config{BasePath: "/dango"},
		mux: mux,
	}

	// Redirect /dango -> /dango/
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dango", nil))
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "/dango/" {
		t.Fatalf("expected 308 -> /dango/, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Outside prefix -> 404
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 outside base path, got %d", rec.Code)
	}

	// Inside prefix -> stripped & routed
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dango/api/v1/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"online"`) {
		t.Fatalf("expected 200 online under /dango, got %d %q", rec.Code, rec.Body.String())
	}

	injected := string(injectBasePathHTML([]byte("<html><head><title>D</title></head></html>"), "/dango"))
	if !strings.Contains(injected, `<meta name="dango-base-path" content="/dango">`) || !strings.Contains(injected, `<base href="/dango/">`) {
		t.Fatalf("missing injected base-path tags: %s", injected)
	}
}
