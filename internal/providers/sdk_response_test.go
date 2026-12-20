package providers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/providers/contracts"
	jf "github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	plex "github.com/dango-service/dango/internal/providers/libraries/plex"
)

func TestSDKEmpty200MustNotBecomeExhaustedDangoScan(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
			defer srv.Close()
			var mod contracts.LibraryModule
			if provider == "plex" {
				mod = plex.NewModule()
			} else {
				mod = jf.NewModule()
			}
			conn, err := mod.OpenConnection(context.Background(), contracts.ConnectionBinding{ConnectionID: "connection", ServerURL: srv.URL, UserID: "u", ProfileID: "p", Token: "fixture", Scopes: []string{"library"}})
			if err != nil {
				t.Fatal(err)
			}
			page, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{Limit: 100})
			if err == nil && !page.IncompleteCoverage && !page.HasMore {
				t.Fatalf("invalid HTTP response became exhausted complete scan: observations=%d", len(page.Observations))
			}
		})
	}
}
