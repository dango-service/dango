package resolution

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestAutomaticIdentitiesRespectSourceSeasonEpisodeAndRejection(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, user := range []string{"alice", "bob"} {
		if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, PasswordHash: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	item := &model.OutboxItem{UserID: "alice", MediaItemID: "tvdb:100", SeriesTitle: "Same show", MediaType: "anime", SeasonNumber: 2, EpisodeNumber: 3}
	if err := SaveIdentityOverride(ctx, db, item, "simkl", "200"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, user      string
		season, episode int
		found           bool
	}{
		{"same source", "alice", 2, 3, true},
		{"other season", "alice", 1, 3, false},
		{"other cour", "alice", 2, 15, false},
		{"other user", "bob", 2, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auto, err := db.FindAutomaticIdentityForItem(ctx, tc.user, item.MediaItemID, item.SeriesTitle, "simkl", "anime", tc.season, tc.episode)
			if err != nil || (auto != nil) != tc.found {
				t.Fatalf("auto=%+v err=%v", auto, err)
			}
			// Automatic identities must never appear in personal user_overrides.
			ov, err := db.FindOverrideForItem(ctx, tc.user, item.MediaItemID, item.SeriesTitle, "simkl", "anime", tc.season, tc.episode)
			if err != nil || ov != nil {
				t.Fatalf("automatic identity leaked into user_overrides: %+v %v", ov, err)
			}
		})
	}
	review := &model.ReviewItem{UserID: "alice", SourceProvider: "tvdb", SourceID: "100", SeriesTitle: item.SeriesTitle, Season: 2, Episode: 3, TargetProvider: "simkl", TargetID: "200", Status: "rejected"}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		user, tracker   string
		season, episode int
		rejected        bool
	}{
		{"alice", "simkl", 2, 3, true}, {"alice", "simkl", 1, 3, false},
		{"alice", "simkl", 2, 4, false}, {"bob", "simkl", 2, 3, false}, {"alice", "mal", 2, 3, false},
	} {
		rejected, err := db.RejectedReviewTargets(ctx, tc.user, "tvdb", "100", tc.tracker, tc.season, tc.episode)
		if err != nil || rejected["200"] != tc.rejected {
			t.Fatalf("scope=%+v rejected=%v err=%v", tc, rejected, err)
		}
	}
	auto, err := db.FindAutomaticIdentityForItem(ctx, "alice", item.MediaItemID, item.SeriesTitle, "simkl", "anime", 2, 3)
	if err != nil || auto != nil {
		t.Fatalf("rejected automatic identity=%+v err=%v", auto, err)
	}
}

func TestLegacyUnscopedAnimeIdentityIsReResolved(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "alice", Username: "alice", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, scope string
		found       bool
	}{
		{"legacy automatic", `{"media_type":"anime","identity_only":true}`, false},
		{"explicit manual rule", `{"media_type":"anime"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ov := &model.OverrideRule{UserID: "alice", SourceProvider: "tvdb", SourceID: tc.name, SourceScope: tc.scope, TargetProvider: "simkl", TargetID: "200", SrcStart: 1, SrcEnd: 100, TargetRange: "1-"}
			if err := db.CreateOverride(ctx, ov); err != nil {
				t.Fatal(err)
			}
			got, err := db.FindOverrideForItem(ctx, "alice", "tvdb:"+tc.name, "Fixture", "simkl", "anime", 2, 3)
			if err != nil || (got != nil) != tc.found {
				t.Fatalf("override=%+v err=%v", got, err)
			}
		})
	}
}

func TestAutomaticIdentityCombinesOnlyAdjacentConfirmedEpisodes(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{UserID: "reader", MediaItemID: "tvdb:100", SeriesTitle: "Fixture", MediaType: "anime", SeasonNumber: 1}
	for _, ep := range []int{1, 2, 5} {
		item.EpisodeNumber = ep
		if err := SaveIdentityOverride(ctx, db, item, "trakt", "1000"); err != nil {
			t.Fatal(err)
		}
	}
	cached, err := db.GetAutomaticIdentities(ctx, item.UserID)
	if err != nil || len(cached) != 2 {
		t.Fatalf("got %d cached automatic identities: %v", len(cached), err)
	}
	if overrides, err := db.GetOverrides(ctx, item.UserID); err != nil || len(overrides) != 0 {
		t.Fatalf("expected 0 personal overrides, got %+v (%v)", overrides, err)
	}
	for _, ep := range []int{1, 2, 3, 5} {
		identity, err := db.FindAutomaticIdentityForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "trakt", "anime", 1, ep)
		if err != nil || (identity != nil) != (ep != 3) {
			t.Fatalf("episode %d: %+v %v", ep, identity, err)
		}
	}
	item.EpisodeNumber = 3
	if err := SaveIdentityOverride(ctx, db, item, "trakt", "2000"); err != nil {
		t.Fatal(err)
	}
	identity, err := db.FindAutomaticIdentityForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "trakt", "anime", 1, 3)
	if err != nil || identity == nil || identity.TargetID != "2000" {
		t.Fatalf("different destination lost: %+v %v", identity, err)
	}
}
