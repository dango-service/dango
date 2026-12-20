package resolution

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestReadingCatalogMissIsCachedAndReviewedOncePerWork(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "novels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	first := &model.OutboxItem{UserID: "reader", Tracker: "myanimelist", MediaType: "manhwa", MediaItemID: "anilist:218581", SeriesTitle: "Manhwa without MAL", SeasonNumber: 1, EpisodeNumber: 27, IdempotencyKey: "chapter-27"}
	if err := NovelCatalogMissing(ctx, db, first, "mal", first.SeriesTitle, true); !errors.Is(err, ErrNeedsReview) {
		t.Fatalf("first miss: %v", err)
	}
	next := *first
	next.EpisodeNumber, next.IdempotencyKey = 28, "chapter-28"
	if _, search, err := NovelCatalogSearch(ctx, db, &next, "mal"); search || !errors.Is(err, ErrNeedsReview) {
		t.Fatalf("cached miss search=%t err=%v", search, err)
	}
	reviews, err := db.GetReviews(ctx, "reader")
	if err != nil || len(reviews) != 1 || reviews[0].Episode != 28 {
		t.Fatalf("reviews=%+v err=%v", reviews, err)
	}
	rules, err := db.GetSyncRules(ctx, "reader")
	if err != nil {
		t.Fatal(err)
	}
	rules.NovelSkipMissingReview = true
	if err := db.SaveSyncRules(ctx, "reader", rules); err != nil {
		t.Fatal(err)
	}
	last := *first
	last.EpisodeNumber, last.IdempotencyKey = 29, "chapter-29"
	if _, search, err := NovelCatalogSearch(ctx, db, &last, "mal"); search || !errors.Is(err, outbox.ErrCatalogMissing) {
		t.Fatalf("skipped miss search=%t err=%v", search, err)
	}
	reviews, err = db.GetReviews(ctx, "reader")
	if err != nil || len(reviews) != 1 {
		t.Fatalf("unexpected review duplicates=%+v err=%v", reviews, err)
	}
	if err := db.SaveNovelCatalogLookup(ctx, first, "mal", "12345"); err != nil {
		t.Fatal(err)
	}
	if id, search, err := NovelCatalogSearch(ctx, db, &last, "mal"); err != nil || search || id != "12345" {
		t.Fatalf("remembered novel ID=%q search=%t err=%v", id, search, err)
	}
}
