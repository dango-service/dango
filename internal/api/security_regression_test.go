package api

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSafeWebAssetPathRejectsTraversalAndPlatformSeparators(t *testing.T) {
	for _, path := range []string{
		"/../secret.txt",
		"/..\\secret.txt",
		"/C:/secret.txt",
		"/nul\x00byte.js",
	} {
		if clean, ok := safeWebAssetPath(path); ok {
			t.Errorf("safeWebAssetPath(%q) = (%q, true); want rejected", path, clean)
		}
	}

	for _, path := range []string{"/app.js", "/assets/logo.svg"} {
		if clean, ok := safeWebAssetPath(path); !ok || clean == "" {
			t.Errorf("safeWebAssetPath(%q) = (%q, false); want accepted asset path", path, clean)
		}
	}
}

func TestOAuthCallbackEscapesUntrustedQueryValues(t *testing.T) {
	srv, db, _, _ := setupTestServer(t)
	defer db.Close()

	attack := `</script><script>alert("xss")</script>`
	req := httptest.NewRequest("GET", "/api/v1/integrations/oauth-callback?code="+url.QueryEscape(attack)+"&state=state", nil)
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)

	if res.Code != 200 {
		t.Fatalf("expected callback response 200, got %d", res.Code)
	}
	if strings.Contains(res.Body.String(), `</script><script>alert`) {
		t.Fatal("untrusted callback query was reflected as executable script markup")
	}
	if !strings.Contains(res.Body.String(), `&lt;/script&gt;&lt;script&gt;`) || !strings.Contains(res.Body.String(), `\u003c/script\u003e\u003cscript\u003e`) {
		t.Fatal("callback value should be escaped in both fallback HTML and JavaScript")
	}
}
