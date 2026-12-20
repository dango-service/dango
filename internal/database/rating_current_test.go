package database_test

import (
	"context"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestRatingChangesKeepLatestLibraryEditAndItsTrackerGroup(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	save := func(event, group, library string, score float64) {
		t.Helper()
		if err := db.SaveRatingChange(ctx, event, score, false); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveLibraryRatingEdit(ctx, event, group, library, nil); err != nil {
			t.Fatal(err)
		}
	}
	current := func(event string, want bool) {
		t.Helper()
		got, err := db.IsRatingChangeCurrent(ctx, event)
		if err != nil || got != want {
			t.Fatalf("event %s current=%v want %v err=%v", event, got, want, err)
		}
	}
	save("eight-anilist", "edit-eight", "library", 8)
	save("eight-mal", "edit-eight", "library", 8)
	current("eight-anilist", true)
	current("eight-mal", true)
	save("different-title", "another-edit", "other-library", 10)
	current("eight-anilist", true)
	save("six-anilist", "edit-six", "library", 6)
	save("six-mal", "edit-six", "library", 6)
	current("eight-anilist", false)
	current("eight-mal", false)
	current("six-anilist", true)
	current("six-mal", true)
	// Clearing a score is also a new intention; older scores cannot be replayed.
	save("clear", "edit-clear", "library", 0)
	current("six-anilist", false)
	current("clear", true)
}

func TestRatingChangesWithoutLibraryUseDurableUserAndCatalogIdentity(t *testing.T) {
	for _, archiveStatus := range []string{"completed", "undone", "dead"} {
		t.Run(archiveStatus, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			for _, id := range []string{"user", "other-user"} {
				if err := db.CreateUser(ctx, &model.User{ID: id, Username: id, Enabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			save := func(event, user, tracker, kind, source, table, status string) {
				t.Helper()
				if err := db.SaveRatingChange(ctx, event, 6, false); err != nil {
					t.Fatal(err)
				}
				_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO `+table+` (id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,episode_number,status) VALUES(?,?,?,?,?,?,'Title',0,?)`, event, event, user, tracker, kind, source, status)
				if err != nil {
					t.Fatal(err)
				}
			}
			check := func(want bool) {
				t.Helper()
				got, err := db.IsRatingChangeCurrent(ctx, "old")
				if err != nil || got != want {
					t.Fatalf("old current=%v want %v err=%v", got, want, err)
				}
			}
			save("old", "user", "anilist", "rate_anime", "anilist:123", "sync_outbox", "pending")
			save("other-user", "other-user", "anilist", "rate_anime", "anilist:123", "sync_outbox", "pending")
			save("other-tracker", "user", "myanimelist", "rate_anime", "anilist:123", "sync_outbox", "pending")
			save("other-type", "user", "anilist", "rate_manga", "anilist:123", "sync_outbox", "pending")
			save("other-title", "user", "anilist", "rate_anime", "anilist:456", "sync_outbox", "pending")
			check(true)
			save("new", "user", "anilist", "rate_anime", "anilist:123", "sync_timeline", archiveStatus)
			check(false)
			// Pruning the worker queue cannot make an archived replacement disappear.
			_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_timeline SELECT * FROM sync_outbox WHERE id='old'`)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQLDB().ExecContext(ctx, `DELETE FROM sync_outbox WHERE id='old'`); err != nil {
				t.Fatal(err)
			}
			check(false)
		})
	}
}

func TestRatingCurrencyFailsClosedWhenItsDataIsMissing(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if current, err := db.IsRatingChangeCurrent(ctx, "missing"); err == nil || current {
		t.Fatalf("missing sidecar current=%v err=%v", current, err)
	}
	if err := db.SaveRatingChange(ctx, "orphan", 8, false); err != nil {
		t.Fatal(err)
	}
	if current, err := db.IsRatingChangeCurrent(ctx, "orphan"); err == nil || current {
		t.Fatalf("missing event identity current=%v err=%v", current, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if current, err := db.IsRatingChangeCurrent(canceled, "orphan"); err == nil || current {
		t.Fatalf("canceled check current=%v err=%v", current, err)
	}
}
