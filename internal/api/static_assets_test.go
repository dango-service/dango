package api

import (
	"bytes"
	"io/fs"
	"net/http"
	"testing"

	"github.com/dango-service/dango/web"
)

func TestSiloIconIsEmbeddedAndServed(t *testing.T) {
	asset, err := fs.ReadFile(web.StaticFS, "assets/silo-server.svg")
	if err != nil {
		t.Fatalf("Silo icon is absent from the packaged application: %v", err)
	}
	s, db, _, session := setupTestServer(t)
	defer db.Close()
	rr := siloCall(s, session, http.MethodGet, "/assets/silo-server.svg", nil)
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/svg+xml" || !bytes.Equal(rr.Body.Bytes(), asset) {
		t.Fatalf("packaged SVG not served: status=%d type=%q", rr.Code, rr.Header().Get("Content-Type"))
	}
}

func TestOfflineAssetsAreEmbeddedAndServed(t *testing.T) {
	s, db, _, session := setupTestServer(t)
	defer db.Close()
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/offline.html", "text/html; charset=utf-8"},
		{"/sw.js", "application/javascript; charset=utf-8"},
	} {
		rr := siloCall(s, session, http.MethodGet, tc.path, nil)
		if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != tc.want {
			t.Fatalf("%s not served cleanly: status=%d type=%q", tc.path, rr.Code, rr.Header().Get("Content-Type"))
		}
		if rr.Body.Len() == 0 {
			t.Fatalf("%s returned empty body", tc.path)
		}
	}
}
