package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func TestPlaybackQueueOrdersObservedChronologyBeforeEpisodeNumbers(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
		t.Run(tracker, func(t *testing.T) {
			f := newDuplicateFixture(t)
			ctx := context.Background()
			for _, play := range []struct {
				id string
				ep int
				at time.Time
			}{{"new-rewatch", 1, f.at.Add(time.Hour)}, {"old-completion", 12, f.at}} {
				f.insert(t, play.id, &model.PlaybackObservation{SourceKey: play.id, WatchedAt: &play.at, Historical: true}, func(item *model.OutboxItem) {
					item.Tracker = tracker
					item.EpisodeNumber = play.ep
				})
			}
			for _, want := range []string{"old-completion", "new-rewatch"} {
				ready, err := f.repo.FetchPending(ctx, 1)
				if err != nil || len(ready) != 1 || ready[0].ID != want {
					t.Fatalf("next occurrence = %+v, err=%v; want %s", ready, err, want)
				}
				claimed, err := f.repo.MarkProcessing(ctx, &ready[0])
				if err != nil || !claimed {
					t.Fatalf("claim %s = %t %v", want, claimed, err)
				}
				if err := f.repo.MarkCompleted(ctx, want); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestUndatedHistoricalQueueOrdersSeasonEpisodeAcrossReverseInsertionAndTies(t *testing.T) {
	f := newDuplicateFixture(t)
	ctx := context.Background()
	for _, coordinate := range [][2]int{{2, 1}, {1, 11}, {1, 10}, {1, 9}} {
		id := fmt.Sprintf("s%de%d", coordinate[0], coordinate[1])
		f.insert(t, id, &model.PlaybackObservation{SourceKey: "snapshot:" + id, Historical: true}, func(item *model.OutboxItem) {
			item.Tracker, item.MediaType = "trakt", "show"
			item.SeasonNumber, item.EpisodeNumber = coordinate[0], coordinate[1]
			item.CreatedAt = f.at
		})
	}
	for _, want := range []string{"s1e9", "s1e10", "s1e11", "s2e1"} {
		ready, err := f.repo.FetchPending(ctx, 1)
		if err != nil || len(ready) != 1 || ready[0].ID != want {
			t.Fatalf("next undated episode = %+v, err=%v; want %s", ready, err, want)
		}
		if err := f.repo.MarkCompleted(ctx, want); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlaybackRetryBlocksLaterFetchedWorkWithoutBlockingOtherDestinations(t *testing.T) {
	for _, identity := range []string{"source", "target"} {
		t.Run(identity, func(t *testing.T) {
			f := newDuplicateFixture(t)
			ctx := context.Background()
			for i, id := range []string{"earlier", "later", "independent"} {
				at := f.at.Add(time.Duration(i) * time.Hour)
				f.insert(t, id, &model.PlaybackObservation{SourceKey: id, WatchedAt: &at}, func(item *model.OutboxItem) {
					item.EpisodeNumber = i + 1
					if id == "later" && identity == "source" {
						item.TargetMediaID = "anilist:resolved-id"
					}
					if id == "later" && identity == "target" {
						item.MediaItemID = "jellyfin:different-source-id"
					}
					if id == "independent" {
						item.MediaItemID, item.TargetMediaID = "tvdb:other", "anilist:other"
					}
				})
			}
			batch, err := f.repo.FetchPending(ctx, 10)
			if err != nil || len(batch) != 3 || batch[0].ID != "earlier" || batch[1].ID != "later" {
				t.Fatalf("initial batch = %+v %v", batch, err)
			}
			if claimed, err := f.repo.MarkProcessing(ctx, &batch[0]); err != nil || !claimed {
				t.Fatalf("claim earliest: %t %v", claimed, err)
			}
			if claimed, err := f.repo.MarkProcessing(ctx, &batch[1]); err != nil || claimed {
				t.Fatalf("later item overtook active predecessor: %t %v", claimed, err)
			}
			if err := f.repo.MarkFailed(ctx, "earlier", errors.New("retry later"), time.Hour); err != nil {
				t.Fatal(err)
			}
			if claimed, err := f.repo.MarkProcessing(ctx, &batch[1]); err != nil || claimed {
				t.Fatalf("already-fetched item overtook retry: %t %v", claimed, err)
			}
			ready, err := f.repo.FetchPending(ctx, 1)
			if err != nil || len(ready) != 1 || ready[0].ID != "independent" {
				t.Fatalf("retry must block its own destination only: %+v %v", ready, err)
			}
			if claimed, err := f.repo.MarkProcessing(ctx, &ready[0]); err != nil || !claimed {
				t.Fatalf("independent destination blocked: %t %v", claimed, err)
			}
		})
	}
}

func TestRatingWaitsForSameWorkPlaybackAndOtherUserRemainsIndependent(t *testing.T) {
	f := newDuplicateFixture(t)
	ctx := context.Background()
	otherUser := &model.User{ID: "other-user", Username: "other-user", Role: "member", Enabled: true}
	if err := f.db.CreateUser(ctx, otherUser); err != nil {
		t.Fatal(err)
	}
	f.insert(t, "rating", nil, func(item *model.OutboxItem) {
		item.MediaType = "rate_anime"
		item.CreatedAt = f.at.Add(-time.Hour)
	})
	f.insert(t, "playback", &model.PlaybackObservation{SourceKey: "playback", WatchedAt: &f.at}, nil)
	f.insert(t, "other-user-play", &model.PlaybackObservation{SourceKey: "other", WatchedAt: &f.at}, func(item *model.OutboxItem) {
		item.UserID = otherUser.ID
	})
	ready, err := f.repo.FetchPending(ctx, 10)
	if err != nil || len(ready) != 2 {
		t.Fatalf("rating must wait while both users' playback remains ready: %+v %v", ready, err)
	}
	var playback model.OutboxItem
	for _, item := range ready {
		if item.ID == "rating" {
			t.Fatal("rating overtook playback")
		}
		if item.ID == "playback" {
			playback = item
		}
	}
	if claimed, err := f.repo.MarkProcessing(ctx, &playback); err != nil || !claimed {
		t.Fatalf("claim playback: %t %v", claimed, err)
	}
	ready, err = f.repo.FetchPending(ctx, 10)
	if err != nil || len(ready) != 1 || ready[0].ID != "other-user-play" {
		t.Fatalf("one user's processing must not block another: %+v %v", ready, err)
	}
	if err := f.repo.MarkCompleted(ctx, "playback"); err != nil {
		t.Fatal(err)
	}
	ready, err = f.repo.FetchPending(ctx, 1)
	if err != nil || len(ready) != 1 || ready[0].ID != "rating" {
		t.Fatalf("rating not released after playback: %+v %v", ready, err)
	}
}
