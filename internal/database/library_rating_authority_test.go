package database_test

import (
	"context"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func ratingAuthorityFixture(t *testing.T) (*database.DB, *model.LibraryEntry) {
	t.Helper()
	db := newTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "ratings-user", Username: "ratings-user"}); err != nil {
		t.Fatal(err)
	}
	entry := &model.LibraryEntry{ID: "rated-entry", UserID: "ratings-user", MediaType: "anime", Title: "Owned rating", Status: "PAUSED", Progress: 6}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	return db, entry
}

func saveAuthorityTask(t *testing.T, db *database.DB, entry *model.LibraryEntry, id, group, tracker, source string, score float64, before *float64, beforeSource, afterSource string) {
	t.Helper()
	ctx := context.Background()
	if err := db.SaveRatingChange(ctx, id, score, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryRatingEdit(ctx, id, group, entry.ID, before); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingSource(ctx, id, beforeSource, afterSource); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,episode_number,status) VALUES(?,?,?,?,'rate_anime','anilist:123','Owned rating',0,'pending')`, id, source+":"+id, entry.UserID, tracker); err != nil {
		t.Fatal(err)
	}
}

func TestRatingUndoRestoresScoreAndItsPreviousAuthority(t *testing.T) {
	for _, previous := range []string{"plex", "jellyfin", ""} {
		t.Run(previous, func(t *testing.T) {
			db, entry := ratingAuthorityFixture(t)
			ctx := context.Background()
			var before *float64
			if previous != "" {
				value := 8.0
				before = &value
				if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, value, previous); err != nil {
					t.Fatal(err)
				}
			}
			for _, id := range []string{"manual-al", "manual-mal"} {
				saveAuthorityTask(t, db, entry, id, "manual-group", id, "library-rating", 10, before, previous, "dango")
			}
			if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 10); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"manual-al", "manual-mal"} {
				if err := db.CanRestoreLibraryRating(ctx, id, entry.UserID); err != nil {
					t.Fatal(err)
				}
				if err := db.MarkEventUndone(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.RestoreLibraryRating(ctx, "manual-al", entry.UserID); err != nil {
				t.Fatal(err)
			}
			// A different tracker from the group must accept the restored pair.
			if err := db.CanRestoreLibraryRating(ctx, "manual-mal", entry.UserID); err != nil {
				t.Fatalf("second group member rejected restored ownership: %v", err)
			}
			if err := db.RestoreLibraryRating(ctx, "manual-mal", entry.UserID); err != nil {
				t.Fatal(err)
			}
			stored, err := db.GetLibraryEntryByID(ctx, entry.UserID, entry.ID)
			owner, ownerErr := db.LibraryRatingSource(ctx, entry.UserID, entry.ID)
			if err != nil || ownerErr != nil || owner != previous || stored.Progress != 6 || stored.Status != "PAUSED" {
				t.Fatalf("undo lost source or playback: entry=%+v owner=%q err=%v/%v", stored, owner, err, ownerErr)
			}
			if before == nil && stored.Score != nil || before != nil && (stored.Score == nil || *stored.Score != *before) {
				t.Fatalf("wrong restored score: %+v", stored.Score)
			}
		})
	}
}

func TestImportedRatingUndoCannotEraseManualAuthorityWithSameValue(t *testing.T) {
	for _, score := range []float64{0, 8} {
		db, entry := ratingAuthorityFixture(t)
		ctx := context.Background()
		saveAuthorityTask(t, db, entry, "import", "import-group", "anilist", "plex-rating", score, nil, "", "plex")
		if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, score, "plex"); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, score); err != nil {
			t.Fatal(err)
		}
		if err := db.CanRestoreLibraryRating(ctx, "import", entry.UserID); err == nil {
			t.Fatal("a manual score with the same value must still own the rating")
		}
		if err := db.RestoreLibraryRating(ctx, "import", entry.UserID); err == nil {
			t.Fatal("restoring an imported rating erased later manual authority")
		}
		if owner, err := db.LibraryRatingSource(ctx, entry.UserID, entry.ID); err != nil || owner != "dango" {
			t.Fatalf("manual ownership was lost: %q %v", owner, err)
		}
		if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 4, "plex"); err != nil {
			t.Fatal(err)
		}
		stored, err := db.GetLibraryEntryByID(ctx, entry.UserID, entry.ID)
		if err != nil || score == 0 && stored.Score != nil || score != 0 && (stored.Score == nil || *stored.Score != score) {
			t.Fatalf("source changed explicit manual rating/clear: %+v %v", stored, err)
		}
	}
}

func TestRatingReconciliationKeepsOtherTrackerIntentAndResendsRestoredValue(t *testing.T) {
	db, entry := ratingAuthorityFixture(t)
	ctx := context.Background()
	if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 10); err != nil {
		t.Fatal(err)
	}
	saveAuthorityTask(t, db, entry, "al-ten", "first", "anilist", "dango-playback-rating", 10, nil, "dango", "dango")
	saveAuthorityTask(t, db, entry, "mal-ten", "later-tracker", "myanimelist", "dango-playback-rating", 10, nil, "dango", "dango")
	for _, id := range []string{"al-ten", "mal-ten"} {
		if current, err := db.IsRatingChangeCurrent(ctx, id); err != nil || !current {
			t.Fatalf("same-value task for another tracker superseded %s: %t %v", id, current, err)
		}
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET status='completed'`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 8); err != nil {
		t.Fatal(err)
	}
	ten := 10.0
	saveAuthorityTask(t, db, entry, "al-eight", "edit-eight", "anilist", "library-rating", 8, &ten, "dango", "dango")
	if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 10); err != nil {
		t.Fatal(err)
	}
	if has, err := db.HasLibraryRating(ctx, entry.UserID, entry.ID, "anilist", 10); err != nil || has {
		t.Fatalf("old 10 suppressed a new 10 after an intermediate 8: %t %v", has, err)
	}
	eight := 8.0
	saveAuthorityTask(t, db, entry, "al-ten-again", "edit-ten-again", "anilist", "library-rating", 10, &eight, "dango", "dango")
	if has, err := db.HasLibraryRating(ctx, entry.UserID, entry.ID, "anilist", 10); err != nil || !has {
		t.Fatalf("new 10 was not deduplicated: %t %v", has, err)
	}
}
