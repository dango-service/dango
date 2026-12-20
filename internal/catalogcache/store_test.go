package catalogcache

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
)

func TestCatalogCacheLifecycleAndMigration(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "catalog_cache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	isAdult := false
	now := time.Now().UTC()
	if err := store.Upsert(context.Background(), Entry{
		CacheKey: "anilist:anime:154587",
		Record: contracts.CatalogRecord{
			Provider:      "anilist",
			ID:            "154587",
			MediaType:     "anime",
			Title:         "Frieren",
			VideoFormat:   "TV",
			ReleaseStatus: "FINISHED",
			TotalEpisodes: 28,
			IsAdult:       &isAdult,
			AniListID:     154587,
			MALID:         52991,
			CoverURLs:     []string{"https://example.invalid/frieren.jpg"},
		},
		RelatedIDs: map[string]string{"mal": "52991"},
		CheckedAt:  now.Add(-48 * time.Hour),
	}); err != nil {
		t.Fatalf("Upsert finished: %v", err)
	}

	got, fresh, err := store.GetFresh(context.Background(), "anilist:anime:154587", now)
	if err != nil || !fresh || got == nil {
		t.Fatalf("expected finished entry to remain fresh for 30d: got=%+v fresh=%v err=%v", got, fresh, err)
	}
	if got.Record.TotalEpisodes != 28 || got.RelatedIDs["mal"] != "52991" || got.Record.IsAdult == nil || *got.Record.IsAdult {
		t.Fatalf("unexpected cached finished entry: %+v", got)
	}

	// Active/releasing entry expires after 6h while still keeping stable metadata in Get.
	if err := store.Upsert(context.Background(), Entry{
		CacheKey: "anilist:anime:999",
		Record: contracts.CatalogRecord{
			Provider:      "anilist",
			ID:            "999",
			MediaType:     "anime",
			ReleaseStatus: "RELEASING",
			TotalEpisodes: 12,
			IsAdult:       &isAdult,
		},
		CheckedAt: now.Add(-7 * time.Hour),
	}); err != nil {
		t.Fatalf("Upsert active: %v", err)
	}
	_, fresh, err = store.GetFresh(context.Background(), "anilist:anime:999", now)
	if err != nil || fresh {
		t.Fatalf("expected releasing entry older than 6h to be stale: fresh=%v err=%v", fresh, err)
	}

	// Legacy poster migration
	legacyDB, err := sql.Open("sqlite", filepath.Join(dir, "legacy.db"))
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer legacyDB.Close()
	if _, err := legacyDB.Exec(`CREATE TABLE poster_images (cache_key TEXT PRIMARY KEY, content_type TEXT NOT NULL, image_data BLOB NOT NULL, last_used_at INTEGER NOT NULL);
		INSERT INTO poster_images VALUES('tvdb_1.jpg', 'image/jpeg', X'FFD8FFE0', 123456);`); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
	copied, err := store.MigrateLegacyPosters(context.Background(), legacyDB)
	if err != nil || copied != 1 {
		t.Fatalf("MigrateLegacyPosters = (%d, %v), want (1, nil)", copied, err)
	}
	data, ct, err := store.GetPosterImage(context.Background(), "tvdb_1.jpg")
	if err != nil || ct != "image/jpeg" || len(data) != 4 {
		t.Fatalf("GetPosterImage migrated = (%d, %q, %v)", len(data), ct, err)
	}
}

func TestCatalogCacheRetainsDSNPragmasAcrossIdleEviction(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "pragmas.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Issue separate queries so SetMaxIdleConns(0) opens fresh connections each time.
	var busyTimeout, cacheSize, syncMode int
	var journalMode string
	if err := store.db.QueryRow(`PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if err := store.db.QueryRow(`PRAGMA cache_size;`).Scan(&cacheSize); err != nil {
		t.Fatalf("PRAGMA cache_size: %v", err)
	}
	if err := store.db.QueryRow(`PRAGMA synchronous;`).Scan(&syncMode); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if err := store.db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if busyTimeout != 5000 || cacheSize != -4000 || syncMode != 1 || journalMode != "wal" {
		t.Fatalf("unexpected DSN pragmas under SetMaxIdleConns(0): busy_timeout=%d cache_size=%d synchronous=%d journal_mode=%q",
			busyTimeout, cacheSize, syncMode, journalMode)
	}
}
