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

func TestReadingFiltersLowScoreAndLargeYearGapAndHonorsSkipMissing(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	user := &model.User{ID: "reader", Username: "reader", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	item := &model.OutboxItem{
		ID:            "ev-220970",
		UserID:        user.ID,
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "anilist:220970",
		SeriesTitle:   "Heungmakgaga Hwanggeum Jikjangida",
		Year:          2026,
		SeasonNumber:  1,
		EpisodeNumber: 12,
	}

	// 1. With NovelSkipMissingReview=false: a 2024 candidate with 32% match MUST NOT appear as a Candidate match.
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{
		NovelCatalogLookup:      true,
		NovelSkipMissingReview:  false,
		SearchFallbackThreshold: 85,
	}); err != nil {
		t.Fatalf("save rules: %v", err)
	}

	candidates := []Candidate{
		{ID: "168224", Title: "The Villains' Little Heiress", Year: 2024, Type: "manhwa"},
	}
	if _, err := ResolveWithAliases(ctx, db, item, "mal", item.SeriesTitle, nil, candidates); !errors.Is(err, ErrNeedsReview) {
		t.Fatalf("expected ErrNeedsReview when skip disabled, got: %v", err)
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil {
		t.Fatalf("list reviews: %v", err)
	}
	if len(reviews) != 1 {
		t.Fatalf("expected 1 unmatched review, got %d", len(reviews))
	}
	if reviews[0].CandidateTargetID != "" || reviews[0].TargetID == "168224" {
		t.Fatalf("expected bogus 2024/32%% candidate 168224 to be discarded, got %+v", reviews[0])
	}

	// 2. With NovelSkipMissingReview=true: bogus candidate is filtered and returns ErrCatalogMissing (no new review).
	itemSkip := *item
	itemSkip.ID = "ev-220970-skip"
	itemSkip.MediaItemID = "anilist:220971"
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{
		NovelCatalogLookup:      true,
		NovelSkipMissingReview:  true,
		SearchFallbackThreshold: 85,
	}); err != nil {
		t.Fatalf("save rules skip: %v", err)
	}
	if _, err := ResolveWithAliases(ctx, db, &itemSkip, "mal", itemSkip.SeriesTitle, nil, candidates); !errors.Is(err, outbox.ErrCatalogMissing) {
		t.Fatalf("expected ErrCatalogMissing with NovelSkipMissingReview=true, got: %v", err)
	}
	reviewsAfter, err := db.GetReviews(ctx, user.ID)
	if err != nil {
		t.Fatalf("list reviews after: %v", err)
	}
	if len(reviewsAfter) != 1 {
		t.Fatalf("expected no additional review row when NovelSkipMissingReview=true, got %d", len(reviewsAfter))
	}

	// 3. Even a viable 2026 candidate (1 year gap allowed, high similarity) skips review when NovelSkipMissingReview=true and unconfirmed.
	itemViable := *item
	itemViable.ID = "ev-220972-skip"
	itemViable.MediaItemID = "anilist:220972"
	itemViable.SeriesTitle = "The Mastermind's Family Is a Dream Job"
	viable := []Candidate{
		{ID: "200001", Title: "The Mastermind's Family Is a Dream Job", Year: 2025, Type: "manhwa"},
	}
	if _, err := ResolveWithAliases(ctx, db, &itemViable, "mal", itemViable.SeriesTitle, nil, viable); !errors.Is(err, outbox.ErrCatalogMissing) {
		t.Fatalf("expected ErrCatalogMissing for unconfirmed reading candidate when skip enabled, got: %v", err)
	}
}
