package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

func TestConfirmedLibraryEntryNeverMergesConflictingSeasonZeroMapping(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	db, err := database.Open(filepath.Join(tmp, "dango.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	user := &model.User{ID: "u-youjo", Username: "demo", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	// Minimal AniBridge v3 mapping where TVDB 315500 S0 points to the Movie (AniList 100878 / MAL 37055 / TMDB 553839).
	mapDir := filepath.Join(tmp, "mappings")
	if err := os.MkdirAll(mapDir, 0o755); err != nil {
		t.Fatalf("mkdir mappings: %v", err)
	}
	payload := `{
		"tvdb_show:315500:s0": {
			"anilist:100878": {"1": "1"},
			"mal:37055": {"1": "1"},
			"tmdb_movie:553839": {"1": "1"}
		}
	}`
	if err := os.WriteFile(filepath.Join(mapDir, "anime_mapping.json"), []byte(payload), 0o600); err != nil {
		t.Fatalf("write mapping: %v", err)
	}
	svc := mappings.NewService(tmp, nil)
	if svc == nil || !svc.IsLoaded() {
		t.Fatalf("expected mappings service to load")
	}

	md := &MultiDispatcher{db: db, mappingsSvc: svc}

	// 1. AniList confirms Youjo Shenki 2 (213961) for TVDB 315500 S00E19 -> Ep 2.
	// It MUST NOT inherit MAL 37055 or TMDB 553839 from the Movie mapping.
	itemAL := &model.OutboxItem{
		ID:            "ev-al-shenki2",
		UserID:        user.ID,
		Tracker:       "anilist",
		MediaType:     "anime",
		MediaItemID:   "tvdb:315500",
		TargetMediaID: "anilist:213961",
		SeriesTitle:   "Youjo Senki",
		SeasonNumber:  0,
		EpisodeNumber: 2,
	}
	md.syncConfirmedLibraryEntry(ctx, itemAL, contracts.SyncResult{RemoteID: "anilist:213961"})

	// 2. MAL confirms Youjo Shenki 2 (64577) for TVDB 315500 S00E19 -> Ep 2.
	// It MUST NOT inherit AniList 100878 or TMDB 553839 from the Movie mapping.
	itemMAL := &model.OutboxItem{
		ID:            "ev-mal-shenki2",
		UserID:        user.ID,
		Tracker:       "myanimelist",
		MediaType:     "anime",
		MediaItemID:   "tvdb:315500",
		TargetMediaID: "mal:64577",
		SeriesTitle:   "Youjo Senki",
		SeasonNumber:  0,
		EpisodeNumber: 2,
	}
	md.syncConfirmedLibraryEntry(ctx, itemMAL, contracts.SyncResult{RemoteID: "mal:64577"})

	entries, _, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "anime", Limit: 20})
	if err != nil {
		t.Fatalf("get library entries: %v", err)
	}
	for _, e := range entries {
		if e.AniListID != nil && *e.AniListID == 100878 {
			t.Fatalf("conflicting movie AniList ID 100878 leaked into library entry: %+v", e)
		}
		if e.MALID != nil && *e.MALID == 37055 {
			t.Fatalf("conflicting movie MAL ID 37055 leaked into library entry: %+v", e)
		}
		if e.TMDBID != nil && *e.TMDBID == "553839" {
			t.Fatalf("conflicting movie TMDB ID 553839 leaked into library entry: %+v", e)
		}
	}
}
