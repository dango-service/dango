package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/providers/contracts"
	plexsdk "github.com/dango-service/go-plex"
)

func TestWatchlistReaderPreservesScopeAndPlanningEvidence(t *testing.T) {
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++
		if r.Header.Get("X-Plex-Token") != "fixture" || r.Method != "GET" {
			t.Error("source scope changed or source was mutated")
		}
		if r.Header.Get("X-Plex-Container-Start") == "0" {
			fmt.Fprint(w, `{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"cloud1","guid":"plex://show/cloud1","type":"show","title":"Uno","Guid":[{"id":"tvdb://100"},{"id":"tvdb://200"}]}]}}`)
		} else {
			fmt.Fprint(w, `{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"cloud2","type":"movie","title":"Two","viewCount":1}]}}`)
		}
	}))
	defer srv.Close()
	mod := NewModule(plexsdk.WithHTTPClient(srv.Client()), plexsdk.WithWatchlistURL(srv.URL))
	binding := contracts.ConnectionBinding{ConnectionID: "connection", UserID: "user", ServerURL: "http://pms.invalid", Token: "fixture", ProfileAliases: []string{"chosen"}, ManualProfileMatches: true}
	conn, err := mod.OpenConnection(context.Background(), binding)
	if err != nil {
		t.Fatal(err)
	}
	reader, ok := conn.(contracts.WatchlistReader)
	if !ok {
		t.Fatal("advertised reader missing")
	}
	page, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1})
	if err != nil || !page.HasMore || len(page.Entries) != 1 {
		t.Fatal(page, err)
	}
	entry := page.Entries[0]
	if entry.AddedAt != nil || entry.MediaType != contracts.MediaTypeShow || entry.CatalogScope != contracts.WatchlistCatalogUnknown || len(entry.ProviderIDs) != 2 || entry.ProviderIDs[0].ID == entry.ProviderIDs[1].ID {
		t.Fatalf("native identity/date evidence lost: %+v", entry)
	}
	last, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1, Cursor: page.NextCursor})
	if err != nil || last.HasMore || !last.Entries[0].HasPlayback {
		t.Fatal(last, err)
	}
	other := binding
	other.ConnectionID = "other"
	otherConn, _ := mod.OpenConnection(context.Background(), other)
	if _, err := otherConn.(contracts.WatchlistReader).ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1, Cursor: page.NextCursor}); err == nil || reads != 2 {
		t.Fatal("cursor crossed connection scope", err, reads)
	}
	unverified := binding
	unverified.ManualProfileMatches = false
	unverifiedConn, _ := mod.OpenConnection(context.Background(), unverified)
	if _, err := unverifiedConn.(contracts.WatchlistReader).ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1}); err == nil || reads != 2 {
		t.Fatal("unverified profile reached account list", err, reads)
	}
}

func TestWatchlistNormalizerPreservesLegacyAncestorFallback(t *testing.T) {
	for _, fixture := range []struct{ name, guid, parent, want string }{
		{"ancestor", "plex://show/native", "com.plexapp.agents.thetvdb://100?lang=es", "100"},
		{"own_id_wins", "tvdb://200", "tvdb://100", "200"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			entry := NormalizeWatchlistEntry(plexsdk.MetadataItem{Guid: fixture.guid, ParentGuid: fixture.parent, Type: "show", Title: "Source"})
			var ids []string
			for _, id := range entry.ProviderIDs {
				if id.Provider == "tvdb" {
					ids = append(ids, id.ID)
				}
			}
			if len(ids) != 1 || ids[0] != fixture.want {
				t.Fatal("ancestor fallback changed native identity precedence", ids)
			}
		})
	}
}
