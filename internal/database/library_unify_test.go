package database_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestResolveSameRequestPeerIDsAndSafeMerge(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "unify.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	user := &model.User{ID: "u-unify", Username: "reader", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	// Sibling completed events from the exact same reading request.
	if _, err := db.SQLDB().ExecContext(ctx, `
		INSERT INTO sync_outbox(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status)
		VALUES
			('ev-ani', 'reading-v2:req-1', 'u-unify', 'anilist', 'manhwa', 'anilist:1001', 'anilist:1001', 'I Married the Dragon I Killed', 1, 23, 'completed'),
			('ev-mal', 'reading-v2:req-1', 'u-unify', 'myanimelist', 'manhwa', 'mal:2002', 'mal:2002', 'I Married the Dragon I Killed', 1, 23, 'completed'),
			('ev-novel', 'reading-v2:req-1', 'u-unify', 'simkl', 'novel', 'mal:9999', 'mal:9999', 'Different Format', 1, 23, 'completed'),
			('ev-s0', 'reading-v2:req-1', 'u-unify', 'trakt', 'manhwa', 'mal:8888', 'mal:8888', 'Special', 0, 23, 'completed')
	`); err != nil {
		t.Fatal(err)
	}

	aniID, malID, err := db.ResolveSameRequestPeerIDs(ctx, user.ID, "reading-v2:req-1", "manhwa", 1, 23)
	if err != nil || aniID != 1001 || malID != 2002 {
		t.Fatalf("got ani=%d mal=%d err=%v, want 1001/2002", aniID, malID, err)
	}

	// Conflicting sibling MAL IDs (e.g. from sync_timeline) must refuse to pick a pair.
	if _, err := db.SQLDB().ExecContext(ctx, `
		INSERT INTO sync_timeline(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status)
		VALUES ('ev-mal-conflict', 'reading-v2:req-1', 'u-unify', 'myanimelist', 'manhwa', 'mal:3003', 'mal:3003', 'Conflict', 1, 23, 'completed')
	`); err != nil {
		t.Fatal(err)
	}
	aniID, malID, err = db.ResolveSameRequestPeerIDs(ctx, user.ID, "reading-v2:req-1", "manhwa", 1, 23)
	if err != nil || aniID != 0 || malID != 0 {
		t.Fatalf("expected conflict rejection (0,0), got %d/%d err=%v", aniID, malID, err)
	}

	// Two split partial reading entries (Ch. 23 on AniList, Ch. 22 on MAL).
	aniVal, malVal := 1001, 2002
	first := &model.LibraryEntry{UserID: user.ID, MediaType: "manhwa", Title: "I Married the Dragon I Killed", Progress: 23, Status: "CURRENT", AniListID: &aniVal}
	second := &model.LibraryEntry{UserID: user.ID, MediaType: "manhwa", Title: "I Married the Dragon I Killed", Progress: 22, Status: "CURRENT", MALID: &malVal}
	if err := db.UpsertLibraryEntry(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertLibraryEntry(ctx, second); err != nil {
		t.Fatal(err)
	}
	// Watchlist work points to the loser row; merge must re-point it before delete.
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO watchlist_works(id, user_id, media_type, library_entry_id) VALUES('wl-1', 'u-unify', 'manhwa', ?)`, second.ID); err != nil {
		t.Fatal(err)
	}

	// Upsert confirming both IDs merges both rows cleanly keeping Ch. 23.
	confirmed := &model.LibraryEntry{UserID: user.ID, MediaType: "manhwa", Title: "I Married the Dragon I Killed", Progress: 23, Status: "CURRENT", AniListID: &aniVal, MALID: &malVal}
	if err := db.UpsertLibraryEntry(ctx, confirmed); err != nil {
		t.Fatal(err)
	}

	entries, total, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "reading", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(entries) != 1 {
		t.Fatalf("expected 1 unified reading entry, got total=%d entries=%+v", total, entries)
	}
	if entries[0].Progress != 23 || entries[0].AniListID == nil || *entries[0].AniListID != 1001 || entries[0].MALID == nil || *entries[0].MALID != 2002 {
		t.Fatalf("unexpected merged entry: %+v", entries[0])
	}
	var wlEntry string
	var suppressed bool
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT library_entry_id, suppressed FROM watchlist_works WHERE id = 'wl-1'`).Scan(&wlEntry, &suppressed); err != nil {
		t.Fatal(err)
	}
	if wlEntry != entries[0].ID || suppressed {
		t.Fatalf("watchlist reference not preserved: entry=%s suppressed=%v", wlEntry, suppressed)
	}
}

func TestLibraryMergeProtectsDistinctScoresAndLocalParts(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "protect.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	user := &model.User{ID: "u-prot", Username: "prot", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	// 1. Distinct explicit scores MUST NOT merge.
	ani1, mal1 := 5001, 6001
	s8, s6 := 8.0, 6.0
	a := &model.LibraryEntry{UserID: user.ID, MediaType: "manga", Title: "Scored Work", Progress: 10, Status: "CURRENT", AniListID: &ani1, Score: &s8}
	b := &model.LibraryEntry{UserID: user.ID, MediaType: "manga", Title: "Scored Work", Progress: 12, Status: "CURRENT", MALID: &mal1, Score: &s6}
	if err := db.UpsertLibraryEntry(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertLibraryEntry(ctx, b); err != nil {
		t.Fatal(err)
	}
	both := &model.LibraryEntry{UserID: user.ID, MediaType: "manga", Title: "Scored Work", Progress: 12, Status: "CURRENT", AniListID: &ani1, MALID: &mal1}
	if err := db.UpsertLibraryEntry(ctx, both); err != nil {
		t.Fatal(err)
	}
	_, total, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "reading", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("expected 2 entries preserved when scores differ, got %d", total)
	}

	// 2. rating_local_parts MUST NOT merge (even without conflicting scores).
	ani2, mal2 := 7001, 8001
	part, err := db.CreateLocalRatingPart(ctx, user.ID, "Youjo Senki Special", "anime", &s8)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE library_entries SET anilist_id = ? WHERE id = ?`, ani2, part.ID); err != nil {
		t.Fatal(err)
	}
	other := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Youjo Senki Special 2", Progress: 1, Status: "CURRENT", MALID: &mal2}
	if err := db.UpsertLibraryEntry(ctx, other); err != nil {
		t.Fatal(err)
	}
	joinAnime := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Youjo Senki Special", Progress: 1, Status: "CURRENT", AniListID: &ani2, MALID: &mal2}
	if err := db.UpsertLibraryEntry(ctx, joinAnime); err != nil {
		t.Fatal(err)
	}
	_, animeTotal, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "anime", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if animeTotal != 2 {
		t.Fatalf("expected local rating part to stay separate, got %d", animeTotal)
	}

	// 3. Reverse reading link lookup returns 0 when ambiguous.
	if err := db.ConfirmReadingIDPair(ctx, user.ID, "manga", 111, 999); err != nil {
		t.Fatal(err)
	}
	aniRev, err := db.ReadingAniListID(ctx, user.ID, "manga", 999)
	if err != nil || aniRev != 111 {
		t.Fatalf("expected 111, got %d err=%v", aniRev, err)
	}
	if err := db.ConfirmReadingIDPair(ctx, user.ID, "manga", 222, 999); err != nil {
		t.Fatal(err)
	}
	aniRev, err = db.ReadingAniListID(ctx, user.ID, "manga", 999)
	if err != nil || aniRev != 0 {
		t.Fatalf("expected ambiguous reverse lookup 0, got %d err=%v", aniRev, err)
	}
}

func TestLibraryMergeSkipsLeadingLocalRatingPart(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "leading_part.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	user := &model.User{ID: "u-lead", Username: "lead", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	aniID, malID := 9101, 9202
	partScore := 9.0
	part, err := db.CreateLocalRatingPart(ctx, user.ID, "Protected Local Part", "anime", &partScore)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE library_entries SET anilist_id = ?, progress = 50 WHERE id = ?`, aniID, part.ID); err != nil {
		t.Fatal(err)
	}

	normalA := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Normal Work A", Progress: 5, Status: "CURRENT", AniListID: &aniID}
	normalB := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Normal Work B", Progress: 8, Status: "CURRENT", MALID: &malID}
	if err := db.UpsertLibraryEntry(ctx, normalA); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertLibraryEntry(ctx, normalB); err != nil {
		t.Fatal(err)
	}

	join := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Normal Work Joined", Progress: 9, Status: "CURRENT", AniListID: &aniID, MALID: &malID}
	if err := db.UpsertLibraryEntry(ctx, join); err != nil {
		t.Fatal(err)
	}

	partAfter, err := db.GetLibraryEntryByID(ctx, user.ID, part.ID)
	if err != nil || partAfter == nil {
		t.Fatalf("expected protected local part to still exist: %v", err)
	}
	if partAfter.Title != "Protected Local Part" || partAfter.Progress != 50 || partAfter.MALID != nil {
		t.Fatalf("protected local part was mutated: %+v", partAfter)
	}

	entries, total, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "anime", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(entries) != 2 {
		t.Fatalf("expected 1 protected part + 1 merged normal row, got total=%d entries=%+v", total, entries)
	}
}
