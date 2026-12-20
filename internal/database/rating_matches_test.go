package database_test

import (
	"context"
	"testing"

	"github.com/dango-service/dango/internal/outbox"
)

func TestAlreadyMatchingRatingDoesNotRepeatOnEveryFullScan(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(map[bool]string{false: "obsolete", true: "already_matching"}[confirmed], func(t *testing.T) {
			db, entry := ratingAuthorityFixture(t)
			ctx := context.Background()
			if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 9.5); err != nil {
				t.Fatal(err)
			}
			saveAuthorityTask(t, db, entry, "first", "group", "myanimelist", "dango-playback-rating", 9.5, nil, "dango", "dango")
			if confirmed {
				if err := db.RecordRatingMatch(ctx, "first"); err != nil {
					t.Fatal(err)
				}
			}
			if err := outbox.NewRepository(db.SQLDB()).MarkSuperseded(ctx, "first"); err != nil {
				t.Fatal(err)
			}
			has, err := db.HasLibraryRating(ctx, entry.UserID, entry.ID, "myanimelist", 9.5)
			if err != nil || has != confirmed {
				t.Fatalf("has=%t confirmed=%t err=%v", has, confirmed, err)
			}
			// A later contradictory intent means an older receipt is no longer
			// evidence that this score reached the destination for the new intent.
			saveAuthorityTask(t, db, entry, "later-eight", "other-group", "myanimelist", "library-rating", 8, nil, "dango", "dango")
			has, err = db.HasLibraryRating(ctx, entry.UserID, entry.ID, "myanimelist", 9.5)
			if err != nil || has {
				t.Fatalf("an older matching receipt survived a later different rating: %t %v", has, err)
			}
		})
	}
}
