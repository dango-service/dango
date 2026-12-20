package database_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

func newTestDB(t *testing.T) *database.DB {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test_dango.db")

	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestRetryOutboxItemPreservesSourceForResolver(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	user := &model.User{ID: "retry-user", Username: "retry-user", PasswordHash: "fixture", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		table, id, key, source, target, status string
	}{
		{"sync_timeline", "verified", "old-plex-key", "tvdb:459942", "mal:60948", "completed"},
		{"sync_outbox", "retry", "new-plex-key", "tvdb:12018302", "", "dead"},
	} {
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO `+row.table+` (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, year, season_number, episode_number, status) VALUES (?, ?, ?, 'myanimelist', 'anime', ?, ?, ?, 2026, 1, 6, ?)`, row.id, row.key, user.ID, row.source, row.target, "Reborn as a Space Mercenary", row.status)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RetryOutboxItem(ctx, "retry"); err != nil {
		t.Fatal(err)
	}
	item, err := db.GetOutboxItemByID(ctx, "retry")
	if err != nil || item == nil || item.Status != "pending" || item.MediaItemID != "tvdb:12018302" || item.TargetMediaID != "" {
		t.Fatalf("retried item=%+v err=%v", item, err)
	}
}

func TestRetryOutboxItemUsesActiveDuplicate(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	user := &model.User{ID: "duplicate-retry-user", Username: "duplicate-retry-user", PasswordHash: "fixture", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		table, id, key, source, target, status string
	}{
		{"sync_timeline", "verified", "older-key", "tvdb:459942", "mal:60948", "completed"},
		{"sync_outbox", "active", "same-key", "tvdb:12018302", "mal:60948", "review"},
		{"sync_outbox", "dead-copy", "same-key", "tvdb:12018302", "", "dead"},
	} {
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO `+row.table+` (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, year, season_number, episode_number, status) VALUES (?, ?, ?, 'myanimelist', 'anime', ?, ?, 'Reborn as a Space Mercenary', 2026, 1, 6, ?)`, row.id, row.key, user.ID, row.source, row.target, row.status)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RetryOutboxItem(ctx, "dead-copy"); err != nil {
		t.Fatal(err)
	}
	active, err := db.GetOutboxItemByID(ctx, "active")
	if err != nil || active == nil || active.Status != "pending" || active.MediaItemID != "tvdb:12018302" {
		t.Fatalf("active item=%+v err=%v", active, err)
	}
	dead, err := db.GetOutboxItemByID(ctx, "dead-copy")
	if err != nil || dead == nil || dead.Status != "superseded" {
		t.Fatalf("archived duplicate=%+v err=%v", dead, err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, year, season_number, episode_number, status) VALUES ('dead-bulk', 'same-key', ?, 'myanimelist', 'anime', 'tvdb:12018302', '', 'Reborn as a Space Mercenary', 2026, 1, 6, 'dead')`, user.ID); err != nil {
		t.Fatal(err)
	}
	if count, err := db.RetryAllDLQItems(ctx, user.ID); err != nil || count != 1 {
		t.Fatalf("bulk retry count=%d err=%v", count, err)
	}
	bulk, err := db.GetOutboxItemByID(ctx, "dead-bulk")
	if err != nil || bulk == nil || bulk.Status != "superseded" {
		t.Fatalf("bulk archived duplicate=%+v err=%v", bulk, err)
	}
}

func TestOpenRemovesRetiredKitsuState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "retired-tracker.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	user := &model.User{ID: "retired-tracker-user", Username: "retired-tracker", PasswordHash: "fixture", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO user_tracker_auth(id, user_id, tracker, access_token) VALUES ('retired-auth', 'retired-tracker-user', 'kitsu', 'fixture')`,
		`INSERT INTO sync_outbox(id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title, episode_number) VALUES ('retired-task', 'retired-key', 'retired-tracker-user', 'kitsu', 'manga', 'kitsu:123', 'Retired Work', 1)`,
		`INSERT INTO library_entries(id, user_id, media_type, title, kitsu_id) VALUES ('retired-library', 'retired-tracker-user', 'manga', 'Retired Work', 123)`,
	} {
		if _, err := raw.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	trackers, err := db.GetTrackersByUserID(ctx, user.ID)
	if err != nil || len(trackers) != 0 {
		t.Fatalf("retired credentials still present: trackers=%v err=%v", trackers, err)
	}
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var queued, catalogID int
	if err := check.QueryRow(`SELECT COUNT(*) FROM sync_outbox WHERE tracker = 'kitsu'`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if err := check.QueryRow(`SELECT COUNT(*) FROM library_entries WHERE kitsu_id IS NOT NULL`).Scan(&catalogID); err != nil {
		t.Fatal(err)
	}
	if queued != 0 || catalogID != 0 {
		t.Fatalf("retired state remains: queued=%d catalog_ids=%d", queued, catalogID)
	}
}

func TestApprovedReviewStoresAndAppliesTargetSeason(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	user := &model.User{
		ID: "user-target-season", Username: "target-season", PasswordHash: "fixture",
		Role: "admin", Enabled: true,
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	review := &model.ReviewItem{
		ID: "review-season-two-to-one", UserID: user.ID, SeriesTitle: "Season Mapping Test",
		SourceProvider: "tvdb", SourceID: "12345",
		SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:12345","source_season":2}`,
		Season:      2, Episode: 2, TargetProvider: "trakt", ProposedSrcRange: "1-12",
		ProposedTargetRange: "13-24", TargetRange: "13-24", Status: "pending",
	}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatalf("create review: %v", err)
	}
	targetSeason := 1
	if err := db.ApproveReviewWithMapping(ctx, review.ID, "target-show", "1-12", "13-24", &targetSeason, false); err != nil {
		t.Fatalf("approve review with destination season: %v", err)
	}

	override, err := db.FindOverrideForItem(ctx, user.ID, "tvdb:12345", "Season Mapping Test", "trakt", "anime", 2, 2)
	if err != nil || override == nil {
		t.Fatalf("find approved source-season override: override=%+v err=%v", override, err)
	}
	item := &model.OutboxItem{MediaType: "anime", SeasonNumber: 2, EpisodeNumber: 2}
	database.ApplyOverride(item, override)
	if item.SeasonNumber != 1 || item.EpisodeNumber != 14 {
		t.Fatalf("expected source S02E02 to become target S01E14, got S%02dE%02d", item.SeasonNumber, item.EpisodeNumber)
	}
}

func TestDatabase_ApproveReviewRejectsZeroAndInvalidNumericTargetIDs(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	user := &model.User{ID: "usr-simkl-test", Username: "simkluser"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	reviewZero := &model.ReviewItem{
		ID: "rev-zero", UserID: user.ID, SeriesTitle: "Anime Test",
		SourceProvider: "tvdb", SourceID: "999", Season: 1, Episode: 1,
		TargetProvider: "simkl", CandidateTargetID: "0", TargetID: "0",
		ProposedSrcRange: "1", ProposedTargetRange: "1", TargetRange: "1",
		Status: "pending",
	}
	if err := db.CreateReview(ctx, reviewZero); err != nil {
		t.Fatalf("create review: %v", err)
	}

	// 1. Approving with "0" must fail
	if err := db.ApproveReview(ctx, reviewZero.ID, "1", false); err == nil {
		t.Fatalf("expected ApproveReview to fail for target ID '0', but succeeded")
	}

	// 2. Approving with negative number must fail
	if err := db.ApproveReviewWithMapping(ctx, reviewZero.ID, "-5", "1", "1", nil, false); err == nil {
		t.Fatalf("expected ApproveReviewWithMapping to fail for target ID '-5', but succeeded")
	}

	// 3. Approving with non-numeric for simkl must fail
	if err := db.ApproveReviewWithMapping(ctx, reviewZero.ID, "invalid-slug", "1", "1", nil, false); err == nil {
		t.Fatalf("expected ApproveReviewWithMapping to fail for non-numeric target ID on simkl, but succeeded")
	}

	// 4. ApproveAllReviews must skip reviewZero and approve 0 items
	count, err := db.ApproveAllReviews(ctx, user.ID)
	if err != nil {
		t.Fatalf("ApproveAllReviews failed: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 approved reviews, got %d", count)
	}

	// 5. Approving with valid positive ID must succeed
	if err := db.ApproveReviewWithMapping(ctx, reviewZero.ID, "12345", "1", "1", nil, false); err != nil {
		t.Fatalf("expected ApproveReviewWithMapping to succeed for target ID '12345', got: %v", err)
	}
}

func TestDatabase_UsersAndSessions(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// 1. Initial count
	count, err := db.CountUsers(ctx)
	if err != nil {
		t.Fatalf("failed to count users: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 users initially, got %d", count)
	}

	// 2. Create user
	user := &model.User{
		ID:           "usr-test-1",
		Username:     "testuser",
		DisplayName:  "Test Admin",
		PasswordHash: "$2a$10$hashedpwstring",
		Role:         "admin",
		Enabled:      true,
	}

	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	// 3. Count after insert
	count, err = db.CountUsers(ctx)
	if err != nil || count != 1 {
		t.Errorf("expected 1 user, got count=%d, err=%v", count, err)
	}

	// 4. Retrieve user
	fetched, err := db.GetUserByUsername(ctx, "testuser")
	if err != nil || fetched == nil {
		t.Fatalf("failed to get user: %v", err)
	}
	if fetched.ID != user.ID || fetched.Username != "testuser" || fetched.Role != "admin" {
		t.Errorf("unexpected user record: %+v", fetched)
	}

	// 5. Create and get session
	token := "session-token-xyz"
	tokenHash := auth.HashToken(token)
	sess := &model.UserSession{
		TokenHash: tokenHash,
		UserID:    user.ID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}

	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("failed to create session: %v", err)
	}

	retrievedSess, err := db.GetSession(ctx, tokenHash)
	if err != nil || retrievedSess == nil {
		t.Fatalf("failed to get session: %v", err)
	}
	if retrievedSess.UserID != user.ID {
		t.Errorf("expected session for user %s, got %s", user.ID, retrievedSess.UserID)
	}

	// 6. Delete session
	if err := db.DeleteSession(ctx, tokenHash); err != nil {
		t.Fatalf("failed to delete session: %v", err)
	}
	afterDel, err := db.GetSession(ctx, tokenHash)
	if err != nil || afterDel != nil {
		t.Errorf("expected session to be nil after deletion, got %+v", afterDel)
	}
}

func TestDatabaseMigrationFlagsLegacyDefaultPassword(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-users.db")
	legacyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.Exec(`
		CREATE TABLE users (
			id TEXT PRIMARY KEY,
			username TEXT UNIQUE NOT NULL,
			display_name TEXT NOT NULL,
			password_hash TEXT,
			role TEXT NOT NULL DEFAULT 'member',
			plex_user TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`)
	if err != nil {
		legacyDB.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	legacyHash, err := bcrypt.GenerateFromPassword([]byte("dango"), bcrypt.DefaultCost)
	if err != nil {
		legacyDB.Close()
		t.Fatalf("hash legacy password: %v", err)
	}
	if _, err := legacyDB.Exec(`INSERT INTO users (id, username, display_name, password_hash, role) VALUES (?, ?, ?, ?, ?)`, "legacy-user", "legacy_user", "Legacy User", string(legacyHash), "member"); err != nil {
		legacyDB.Close()
		t.Fatalf("insert legacy user: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	migratedDB, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("open migrated database: %v", err)
	}
	defer migratedDB.Close()

	user, err := migratedDB.GetUserByUsername(context.Background(), "legacy_user")
	if err != nil || user == nil {
		t.Fatalf("load migrated user: user=%+v err=%v", user, err)
	}
	if !user.MustChangePassword {
		t.Fatal("legacy account using shared default password must require a password change")
	}
}

func TestDatabase_SyncSettings(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// Fetch defaults when no row exists
	s, err := db.GetSyncSettings(ctx, "usr-none")
	if err != nil {
		t.Fatalf("failed to get default settings: %v", err)
	}
	if !s.AutoComplete || !s.AutoRewatch || s.AllowRollback || s.BackfillPreviousEpisodes {
		t.Errorf("unexpected defaults: %+v", s)
	}

	// Create parent user for foreign key relation
	user := &model.User{
		ID:          "usr-1",
		Username:    "settingsuser",
		DisplayName: "Settings User",
		Role:        "member",
		Enabled:     true,
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	// Upsert user settings
	s.UserID = "usr-1"
	s.AutoComplete = false
	s.AllowRollback = true
	s.BackfillPreviousEpisodes = true

	if err := db.UpsertSyncSettings(ctx, s); err != nil {
		t.Fatalf("failed to upsert settings: %v", err)
	}

	saved, err := db.GetSyncSettings(ctx, "usr-1")
	if err != nil || saved == nil {
		t.Fatalf("failed to load saved settings: %v", err)
	}
	if saved.AutoComplete || !saved.AllowRollback || !saved.BackfillPreviousEpisodes {
		t.Errorf("expected updated values, got: %+v", saved)
	}
}

func TestDatabase_LibraryEntries(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// Create user
	u := &model.User{
		ID:          "usr-lib",
		Username:    "libuser",
		DisplayName: "Library User",
		Role:        "member",
		Enabled:     true,
	}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("create user: %v", err)
	}

	year := 2023
	aniID := 154587
	malID := 52991

	// 1. Insert Anime
	anime := &model.LibraryEntry{
		UserID:        u.ID,
		MediaType:     "anime",
		Title:         "Sousou no Frieren",
		Year:          &year,
		TotalEpisodes: 28,
		Progress:      10,
		Status:        "CURRENT",
		AniListID:     &aniID,
		MALID:         &malID,
	}
	if err := db.UpsertLibraryEntry(ctx, anime); err != nil {
		t.Fatalf("upsert anime failed: %v", err)
	}

	// 2. Insert Show
	showYear := 2008
	show := &model.LibraryEntry{
		UserID:        u.ID,
		MediaType:     "show",
		Title:         "Breaking Bad",
		Year:          &showYear,
		TotalEpisodes: 62,
		Progress:      62,
		Status:        "COMPLETED",
	}
	if err := db.UpsertLibraryEntry(ctx, show); err != nil {
		t.Fatalf("upsert show failed: %v", err)
	}

	// 3. Insert Reading (Manga)
	manga := &model.LibraryEntry{
		UserID:        u.ID,
		MediaType:     "manga",
		Title:         "Chainsaw Man",
		TotalEpisodes: 150,
		Progress:      45,
		Status:        "CURRENT",
	}
	if err := db.UpsertLibraryEntry(ctx, manga); err != nil {
		t.Fatalf("upsert manga failed: %v", err)
	}

	// 4. Reaching the currently known episode count alone must not mark it complete.
	animeUpdate := &model.LibraryEntry{
		UserID:    u.ID,
		MediaType: "anime",
		Title:     "Sousou no Frieren",
		Progress:  28,
	}
	if err := db.UpsertLibraryEntry(ctx, animeUpdate); err != nil {
		t.Fatalf("upsert update anime failed: %v", err)
	}

	// Verify progress is updated while list status remains in progress.
	savedAnime, err := db.GetLibraryEntryByID(ctx, u.ID, anime.ID)
	if err != nil || savedAnime == nil {
		t.Fatalf("get anime by id failed: %v", err)
	}
	if savedAnime.Progress != 28 {
		t.Errorf("expected progress 28, got %d", savedAnime.Progress)
	}
	if savedAnime.Status != "CURRENT" {
		t.Errorf("expected current status without explicit completion confirmation, got %s", savedAnime.Status)
	}

	// 5. Test Filters
	// Filter anime without mirror: exactly 1 item
	items, total, err := db.GetLibraryEntries(ctx, database.LibraryFilter{
		UserID:              u.ID,
		MediaType:           "anime",
		MirrorSeriesInAnime: false,
	})
	if err != nil || total != 1 || len(items) != 1 {
		t.Errorf("expected 1 anime, got total=%d, items=%d, err=%v", total, len(items), err)
	}

	// Filter anime WITH mirror: 2 items (anime + show)
	items, total, err = db.GetLibraryEntries(ctx, database.LibraryFilter{
		UserID:              u.ID,
		MediaType:           "anime",
		MirrorSeriesInAnime: true,
	})
	if err != nil || total != 2 || len(items) != 2 {
		t.Errorf("expected 2 items with mirror, got total=%d, items=%d, err=%v", total, len(items), err)
	}

	// Filter reading: 1 item
	items, total, err = db.GetLibraryEntries(ctx, database.LibraryFilter{
		UserID:    u.ID,
		MediaType: "reading",
	})
	if err != nil || total != 1 || items[0].Title != "Chainsaw Man" {
		t.Errorf("expected Chainsaw Man, got total=%d, items=%+v, err=%v", total, items, err)
	}

	// Search filter
	items, total, err = db.GetLibraryEntries(ctx, database.LibraryFilter{
		UserID: u.ID,
		Search: "Frieren",
	})
	if err != nil || total != 1 || items[0].Title != "Sousou no Frieren" {
		t.Errorf("expected Frieren search match, got total=%d", total)
	}

	// Stats check
	stats, err := db.GetLibraryStats(ctx, u.ID)
	if err != nil || stats == nil {
		t.Fatalf("get stats failed: %v", err)
	}
	if stats.TotalAnime != 1 || stats.TotalShows != 1 || stats.TotalReading != 1 || stats.TotalItems != 3 {
		t.Errorf("unexpected stats: %+v", stats)
	}

	// Delete item
	if err := db.DeleteLibraryEntry(ctx, u.ID, manga.ID); err != nil {
		t.Fatalf("delete manga failed: %v", err)
	}
	items, total, err = db.GetLibraryEntries(ctx, database.LibraryFilter{
		UserID:    u.ID,
		MediaType: "reading",
	})
	if err != nil || total != 0 {
		t.Errorf("expected 0 reading items after delete, got %d", total)
	}
}

func TestDatabase_SystemSettings(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// Non-existent key should return empty string and no error
	val, err := db.GetSetting(ctx, "non_existent")
	if err != nil {
		t.Fatalf("expected nil error for missing key, got %v", err)
	}
	if val != "" {
		t.Errorf("expected empty string, got %q", val)
	}

	// Insert setting
	if err := db.SetSetting(ctx, "sync_routing_usr1", `{"Anime":["anilist","kitsu"]}`); err != nil {
		t.Fatalf("failed to set setting: %v", err)
	}

	val, err = db.GetSetting(ctx, "sync_routing_usr1")
	if err != nil {
		t.Fatalf("failed to get setting: %v", err)
	}
	if val != `{"Anime":["anilist","kitsu"]}` {
		t.Errorf("unexpected setting value: %q", val)
	}

	// Update setting
	if err := db.SetSetting(ctx, "sync_routing_usr1", `{"Anime":["anilist","kitsu","mal"]}`); err != nil {
		t.Fatalf("failed to update setting: %v", err)
	}

	val, err = db.GetSetting(ctx, "sync_routing_usr1")
	if err != nil {
		t.Fatalf("failed to get updated setting: %v", err)
	}
	if val != `{"Anime":["anilist","kitsu","mal"]}` {
		t.Errorf("unexpected updated setting value: %q", val)
	}
}
