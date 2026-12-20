package database_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestReadingCatalogMissExpiresAfterOneDay(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "lookup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{UserID: "reader", MediaType: "manga", MediaItemID: "anilist:216988", SeriesTitle: "Fixture"}
	if err := db.SaveNovelCatalogLookup(ctx, item, "mal", ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		age     time.Duration
		missing bool
	}{{23 * time.Hour, true}, {25 * time.Hour, false}} {
		if _, err := db.SQLDB().Exec(`UPDATE novel_catalog_lookups SET checked_at=?`, time.Now().UTC().Add(-tc.age)); err != nil {
			t.Fatal(err)
		}
		_, missing, err := db.GetNovelCatalogLookup(ctx, item, "myanimelist")
		if err != nil || missing != tc.missing {
			t.Fatalf("age %v: missing=%v err=%v", tc.age, missing, err)
		}
	}
	if err := db.SaveNovelCatalogLookup(ctx, item, "mal", "456"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`UPDATE novel_catalog_lookups SET checked_at=?`, time.Now().UTC().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	id, missing, err := db.GetNovelCatalogLookup(ctx, item, "mal")
	if err != nil || missing || id != "456" {
		t.Fatalf("saved match: %q %v %v", id, missing, err)
	}
}
