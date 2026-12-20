package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddedTranslationAssetsAreAvailableBeforeSignIn(t *testing.T) {
	srv, db, _, _ := setupTestServer(t)
	defer db.Close()
	for _, path := range []string{"/i18n.js", "/i18n.css", "/locales/manifest.json", "/locales/en.json", "/locales/es.json", "/locales/ca.json"} {
		t.Run(path, func(t *testing.T) {
			response := httptest.NewRecorder()
			srv.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("asset returned %d: %s", response.Code, response.Body.String())
			}
			if !strings.Contains(response.Header().Get("Cache-Control"), "no-cache") {
				t.Fatal("translation assets must refresh together with the UI")
			}
			if strings.HasSuffix(path, ".json") {
				if !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") || !json.Valid(response.Body.Bytes()) {
					t.Fatalf("catalog must be JSON: %s", response.Body.String())
				}
			}
		})
	}
}
