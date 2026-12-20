package outbox_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestNovelProgressCannotCoalesceWithOrBeSuppressedByComicProgress(t *testing.T) {
	for _, source := range []string{"Lord of Mysteries", "mal:162032"} {
		for _, oldProgress := range []int{163, 200} {
			t.Run(fmt.Sprintf("%s_%d", source, oldProgress), func(t *testing.T) {
				ctx := context.Background()
				_, raw, userID := setupTestDB(t)
				repo := outbox.NewRepository(raw)
				comic := &model.OutboxItem{ID: "comic", IdempotencyKey: "old-comic", UserID: userID, Tracker: "anilist", MediaType: "manga", MediaItemID: source, TargetMediaID: "anilist:188249", SeriesTitle: "Lord of Mysteries", EpisodeNumber: oldProgress}
				novel := &model.OutboxItem{ID: "novel", IdempotencyKey: "new-novel", UserID: userID, Tracker: "anilist", MediaType: "novel", MediaItemID: source, SeriesTitle: "Lord of Mysteries", EpisodeNumber: 164}
				if err := repo.Enqueue(ctx, comic); err != nil {
					t.Fatal(err)
				}
				if queued, err := repo.EnqueueWithResult(ctx, novel); err != nil || !queued {
					t.Fatalf("novel suppressed by comic: %t %v", queued, err)
				}
				pending, err := repo.FetchPending(ctx, 10)
				if err != nil || len(pending) != 2 {
					t.Fatalf("novel merged into stale comic: %+v %v", pending, err)
				}
				for _, item := range pending {
					if item.ID == "novel" && (item.MediaType != "novel" || item.TargetMediaID != "" || item.EpisodeNumber != 164) {
						t.Fatalf("novel inherited comic metadata: %+v", item)
					}
				}
				if higher, err := repo.HasHigherProgress(ctx, novel); err != nil || higher {
					t.Fatalf("comic progress suppresses novel: %t %v", higher, err)
				}
			})
		}
	}
}

func TestEnqueueDetailedReportsAnExistingReviewInsteadOfNewWork(t *testing.T) {
	ctx := context.Background()
	_, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	item := &model.OutboxItem{ID: "held", IdempotencyKey: "same-chapter", UserID: userID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Lord of Mysteries", EpisodeNumber: 170, Status: "review"}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	copy := *item
	copy.ID = "repeated"
	copy.Status = "pending"
	result, err := repo.EnqueueDetailed(ctx, &copy)
	if err != nil || result.Queued || result.State != "already_review" || result.EventID != "held" || result.Progress != 170 {
		t.Fatalf("review was reported as queued: %+v %v", result, err)
	}
}

func TestEnqueueDetailedIdentifiesNewerProgress(t *testing.T) {
	ctx := context.Background()
	_, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	item := &model.OutboxItem{ID: "newer", IdempotencyKey: "newer", UserID: userID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Lord of Mysteries", EpisodeNumber: 171}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	item.ID = "older"
	item.IdempotencyKey = "older"
	item.EpisodeNumber = 170
	result, err := repo.EnqueueDetailed(ctx, item)
	if err != nil || result.Queued || result.State != "covered_by_pending" || result.EventID != "newer" || result.Progress != 171 {
		t.Fatalf("newer task was not identified: %+v %v", result, err)
	}
}
