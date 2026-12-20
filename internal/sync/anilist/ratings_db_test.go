package anilist

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestMissingRatingEntryPendingWriteLookup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancelLookup  bool
		pendingWrite  bool
		wantPermanent bool
	}{
		{name: "lookup_error", cancelLookup: true},
		{name: "pending_entry_write", pendingWrite: true},
		{name: "missing_entry", wantPermanent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "rating_lookup.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.CreateUser(ctx, &model.User{ID: "rating-user", Username: "rating-user", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			item := &model.OutboxItem{
				ID: "rating", IdempotencyKey: "library-rating:lookup",
				UserID: "rating-user", Tracker: "anilist", MediaType: "rate_anime",
				MediaItemID: "tvdb:100", TargetMediaID: "anilist:123",
			}
			if tc.pendingWrite {
				progress := &model.OutboxItem{
					ID: "progress", IdempotencyKey: "progress:lookup",
					UserID: item.UserID, Tracker: item.Tracker, MediaType: "anime",
					MediaItemID: item.MediaItemID, TargetMediaID: item.TargetMediaID,
					SeasonNumber: 1, EpisodeNumber: 1,
				}
				if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, progress); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cancelLookup {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			}
			err = (&Dispatcher{db: db}).missingRatingEntryError(ctx, item, &model.RatingChange{Score: 7})
			if err == nil {
				t.Fatal("missing entry must return an actionable error")
			}
			if errors.Is(err, outbox.ErrPermanent) != tc.wantPermanent {
				t.Fatalf("permanent=%v, want %v: %v", errors.Is(err, outbox.ErrPermanent), tc.wantPermanent, err)
			}
			if errors.Is(err, outbox.ErrSuperseded) {
				t.Fatalf("unapplied positive rating must not be superseded: %v", err)
			}
			if tc.cancelLookup && !errors.Is(err, context.Canceled) {
				t.Fatalf("lookup error must retain its cause: %v", err)
			}
		})
	}
}
