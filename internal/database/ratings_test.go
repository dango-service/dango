package database_test

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestOpenMigratesExistingLibraryToSupportScores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "before-ratings.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	oldSchema := strings.Replace(database.SchemaSQL, "    score             REAL CHECK (score >= 0 AND score <= 10),\n", "", 1)
	if oldSchema == database.SchemaSQL {
		t.Fatal("fixture did not remove the library score column")
	}
	if _, err := legacy.Exec(oldSchema); err != nil {
		legacy.Close()
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('existing-user', 'existing-user', 'Existing User', 'fixture', 'member')`); err != nil {
		legacy.Close()
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO library_entries (id, user_id, media_type, title, status, progress) VALUES ('existing-title', 'existing-user', 'anime', 'Keep this title', 'PAUSED', 6)`); err != nil {
		legacy.Close()
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	stored, err := db.GetLibraryEntryByID(ctx, "existing-user", "existing-title")
	if err != nil || stored == nil || stored.Score != nil || stored.Progress != 6 || stored.Status != "PAUSED" {
		t.Fatalf("migration changed existing library entry: %+v, %v", stored, err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, "existing-user", "existing-title", 8.5); err != nil {
		t.Fatal(err)
	}
	stored, err = db.GetLibraryEntryByID(ctx, "existing-user", "existing-title")
	if err != nil || stored == nil || stored.Score == nil || *stored.Score != 8.5 {
		t.Fatalf("migrated library cannot store a rating: %+v, %v", stored, err)
	}
}

func TestLibraryScoreSurvivesPlaybackUpsertsAndQueries(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	user := &model.User{ID: "rating-user", Username: "rating-user", Enabled: true, Role: "member"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	score, aniID := 8.5, 42
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Persistent rating", Status: "CURRENT", Progress: 3, Score: &score, AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	// Playback metadata does not carry a personal score and must not clear it.
	playback := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Persistent rating", Status: "CURRENT", Progress: 4, AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, playback); err != nil {
		t.Fatal(err)
	}
	byID, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil || byID == nil || byID.Score == nil || *byID.Score != score || byID.Progress != 4 {
		t.Fatalf("playback erased score: %+v, %v", byID, err)
	}
	byIDOnly, err := db.GetLibraryEntryByIDOnly(ctx, entry.ID)
	if err != nil || byIDOnly == nil || byIDOnly.Score == nil || *byIDOnly.Score != score {
		t.Fatalf("single-item query lost score: %+v, %v", byIDOnly, err)
	}
	items, total, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "anime", Limit: 10})
	if err != nil || total != 1 || len(items) != 1 || items[0].Score == nil || *items[0].Score != score {
		t.Fatalf("list query lost score: %+v, total=%d, %v", items, total, err)
	}
}

func TestUpdateLibraryScorePreservesPlaybackAndEnforcesOwnership(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	user := &model.User{ID: "rating-user", Username: "rating-user", Enabled: true, Role: "member"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	seen := time.Date(2024, 2, 1, 11, 0, 0, 0, time.UTC)
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Do not restart", Status: "DROPPED", Progress: 4, LastWatchedAt: &seen}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 7.5); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, "wrong-user", entry.ID, 0); err == nil {
		t.Fatal("cross-user score edit should fail")
	}
	stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil || stored == nil || stored.Score == nil || *stored.Score != 7.5 || stored.Status != "DROPPED" || stored.Progress != 4 || stored.LastWatchedAt == nil || !stored.LastWatchedAt.Equal(seen) {
		t.Fatalf("score update changed other fields: %+v, %v", stored, err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 0); err != nil {
		t.Fatal(err)
	}
	stored, err = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil || stored == nil || stored.Score != nil {
		t.Fatalf("clear should persist no rating: %+v, %v", stored, err)
	}
}

func TestRatingChangePreservesExplicitClearAndAutomaticRule(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	for _, fixture := range []struct {
		id               string
		score            float64
		requireCompleted bool
	}{{"manual-clear", 0, false}, {"automatic-rating", 8.5, true}} {
		if err := db.SaveRatingChange(ctx, fixture.id, fixture.score, fixture.requireCompleted); err != nil {
			t.Fatal(err)
		}
		change, err := db.GetRatingChange(ctx, fixture.id)
		if err != nil || change == nil || change.Score != fixture.score || change.RequireCompleted != fixture.requireCompleted {
			t.Fatalf("rating sidecar changed intent: %+v, %v", change, err)
		}
	}
	if change, err := db.GetRatingChange(ctx, "unknown"); err != nil || change != nil {
		t.Fatalf("missing rating should not invent a clear: %+v, %v", change, err)
	}
	before := 9.0
	if err := db.SaveLibraryRatingEdit(ctx, "manual-clear", "rating-group", "library-id", &before); err != nil {
		t.Fatal(err)
	}
	var libraryID, groupID string
	var beforeScore float64
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT library_entry_id, correction_group_id, before_score FROM sync_rating_changes WHERE event_id = 'manual-clear'`).Scan(&libraryID, &groupID, &beforeScore); err != nil {
		t.Fatal(err)
	}
	if libraryID != "library-id" || groupID != "rating-group" || beforeScore != before {
		t.Fatalf("undo metadata lost previous score: library=%s group=%s score=%v", libraryID, groupID, beforeScore)
	}
}

func TestRatingValidationRejectsInvalidScores(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	for _, score := range []float64{-0.1, 10.1, 8.55, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := db.SaveRatingChange(ctx, "invalid-rating", score, false); err == nil {
			t.Fatalf("accepted invalid score %v", score)
		}
	}
	var count int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_rating_changes`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("invalid scores created rows: %d, %v", count, err)
	}
}
