package silo

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
)

// Optional read-only verification; never opens trackers or persists entries.
func TestSiloWatchlistLiveReadOnly(t *testing.T) {
	if os.Getenv("DANGO_SILO_TEST_WATCHLIST") != "1" {
		t.Skip("read-only personal-list verification not enabled")
	}
	base, key, profile := os.Getenv("DANGO_SILO_TEST_URL"), os.Getenv("DANGO_SILO_TEST_KEY"), os.Getenv("DANGO_SILO_TEST_PROFILE")
	if base == "" || key == "" || profile == "" {
		t.Fatal("read-only personal-list verification requires explicit connection environment")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	conn, err := NewModule(nil).OpenConnection(ctx, contracts.ConnectionBinding{UserID: "read-only", ConnectionID: "read-only", ProfileID: profile, ServerURL: base, Token: key})
	if err != nil {
		t.Fatal(err)
	}
	reader := conn.(contracts.WatchlistReader)
	cursor := ""
	available, external, skipped := 0, 0, 0
	for n := 0; n < 50; n++ {
		page, err := reader.ReadWatchlist(ctx, contracts.WatchlistRequest{Cursor: cursor, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if page.IncompleteCoverage {
			t.Fatal("personal list coverage is incomplete")
		}
		skipped += page.SkippedEntries
		for _, entry := range page.Entries {
			if entry.SourceEntryID == "" || entry.Title == "" {
				t.Fatal("personal list has incomplete normalized identity")
			}
			switch entry.CatalogScope {
			case contracts.WatchlistCatalogAvailable:
				available++
				if entry.AddedAt != nil {
					t.Fatal("catalog date became membership evidence")
				}
			case contracts.WatchlistCatalogExternal:
				external++
				if entry.AddedAt == nil || entry.SourceItemID != "" {
					t.Fatal("external identity/date was fabricated")
				}
			}
		}
		if !page.HasMore {
			t.Logf("Silo watchlist read-only: available=%d external=%d skipped=%d pages=%d", available, external, skipped, n+1)
			return
		}
		cursor = page.NextCursor
	}
	t.Fatal("personal-list verification exceeded page budget")
}
