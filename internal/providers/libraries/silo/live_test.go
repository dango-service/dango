package silo

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	siloconn "github.com/dango-service/go-silo"
)

// Explicit opt-in. Only GET requests are made; no tracker account is opened.
func TestSiloLiveReadOnly(t *testing.T) {
	base, key, profile := os.Getenv("DANGO_SILO_TEST_URL"), os.Getenv("DANGO_SILO_TEST_KEY"), os.Getenv("DANGO_SILO_TEST_PROFILE")
	if base == "" || key == "" || profile == "" {
		t.Skip("read-only Silo integration not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client, err := siloconn.NewClient(base, key, siloconn.WithProfile(profile), siloconn.WithHTTPClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	libs, err := client.Libraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var selected []string
	for _, lib := range libs {
		if VideoLibrary(lib.Type) {
			selected = append(selected, lib.ID)
		}
	}
	conn, err := NewModule(nil).OpenConnection(ctx, contracts.ConnectionBinding{ConnectionID: "read-only-verification", UserID: "read-only-verification", ProfileID: profile, ServerURL: base, Token: key, Scopes: selected})
	if err != nil {
		t.Fatal(err)
	}
	cursor, count := "", 0
	for n := 0; n < 50; n++ {
		page, err := conn.ReadObservations(ctx, contracts.ScanRequest{Limit: 50, Cursor: cursor, Until: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		if page.IncompleteCoverage {
			t.Fatalf("incomplete native coverage: %v", page.CoverageWarnings)
		}
		for _, obs := range page.Observations {
			if obs.MediaItemID == "" || obs.SourceKey == "" || obs.ScanMeta == nil || !obs.ScanMeta.MetadataVerified {
				t.Fatal("incomplete normalized observation")
			}
			count++
			if obs.ScanMeta.SeriesKey != "" && obs.ScanMeta.EpisodeProviderIDs["tvdb"] != "" && obs.MediaType != "movie" {
				seasons, err := client.Seasons(ctx, obs.ScanMeta.SeriesKey, obs.ScanMeta.LibraryID)
				if err != nil {
					t.Fatal(err)
				}
				foundSeason := false
				for _, season := range seasons {
					if season.Number == obs.SeasonNumber {
						foundSeason = true
					}
				}
				if !foundSeason {
					t.Fatal("native catalog did not contain the completed episode's season")
				}
				episodes, err := client.Episodes(ctx, obs.ScanMeta.SeriesKey, obs.ScanMeta.LibraryID, obs.SeasonNumber)
				if err != nil {
					t.Fatal(err)
				}
				foundEpisode := false
				for _, episode := range episodes {
					if episode.ID == obs.ScanMeta.ExternalItemID && episode.TVDB == obs.ScanMeta.EpisodeProviderIDs["tvdb"] {
						foundEpisode = true
					}
				}
				if !foundEpisode {
					t.Fatal("native episode catalog did not retain the individual TVDB identity")
				}
			}
		}
		if !page.HasMore {
			t.Logf("Silo native read-only: libraries=%d completed_observations=%d pages=%d", len(selected), count, n+1)
			return
		}
		cursor = page.NextCursor
	}
	t.Fatal("read-only verification exceeded its page budget")
}
