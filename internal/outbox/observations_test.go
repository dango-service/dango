package outbox_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestDistinctPlaybackOccurrencesAreNotProgressDuplicates(t *testing.T) {
	ctx := context.Background()
	_, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	makeTask := func(id, key string, episode int, observed bool) *model.OutboxItem {
		if observed {
			if _, err := raw.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id,source_key,watched_at,historical) VALUES(?,?,?,0)`, id, key, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
		}
		return &model.OutboxItem{ID: id, IdempotencyKey: key, UserID: userID, Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "anilist:10", SeriesTitle: "Anime", SeasonNumber: 1, EpisodeNumber: episode}
	}
	first := makeTask("first", "plex:play:1", 12, true)
	if queued, err := repo.EnqueueWithResult(ctx, first); err != nil || !queued {
		t.Fatalf("first observation %t %v", queued, err)
	}
	if err := repo.MarkCompleted(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second := makeTask("second", "plex:play:2", 1, true)
	if queued, err := repo.EnqueueWithResult(ctx, second); err != nil || !queued {
		t.Fatalf("new rewatch suppressed by previous completed progress: queued=%t err=%v", queued, err)
	}
	if covered, err := repo.HasHigherProgress(ctx, second); err != nil || covered {
		t.Fatalf("worker would suppress a new observation: %t %v", covered, err)
	}
	third := makeTask("third", "jellyfin:play:3", 2, true)
	if queued, err := repo.EnqueueWithResult(ctx, third); err != nil || !queued {
		t.Fatalf("new observation coalesced with old occurrence: queued=%t err=%v", queued, err)
	}
	pending, err := repo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 2 || pending[0].ID == pending[1].ID {
		t.Fatalf("independent playback observations must retain separate snapshot IDs: %+v %v", pending, err)
	}
	legacy := makeTask("legacy", "no-source-date", 3, false)
	if queued, err := repo.EnqueueWithResult(ctx, legacy); err != nil || queued {
		t.Fatalf("legacy monotonic guard lost: %t %v", queued, err)
	}
}

func TestPlaybackDuplicateQueueResultsAndSidecarCleanup(t *testing.T) {
	for _, status := range []string{"pending", "completed", "archived", "undone"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			db, raw, userID := setupTestDB(t)
			repo := outbox.NewRepository(raw)
			makeTask := func(id string) *model.OutboxItem {
				if _, err := raw.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id,source_key,watched_at,historical) VALUES(?,?,?,0)`, id, "source:stable-play", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
					t.Fatal(err)
				}
				return &model.OutboxItem{ID: id, IdempotencyKey: "same-play", UserID: userID, Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:100", TargetMediaID: "trakt:10", SeriesTitle: "Show", SeasonNumber: 1, EpisodeNumber: 6}
			}
			first := makeTask("first")
			if queued, err := repo.EnqueueWithResult(ctx, first); err != nil || !queued {
				t.Fatalf("enqueue %t %v", queued, err)
			}
			if status != "pending" {
				if err := repo.MarkCompleted(ctx, first.ID); err != nil {
					t.Fatal(err)
				}
			}
			if status == "archived" {
				if _, err := repo.PruneByStatus(ctx, userID, "completed", time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			if status == "undone" {
				if err := db.MarkEventUndone(ctx, first.ID); err != nil {
					t.Fatal(err)
				}
			}
			duplicate := makeTask("duplicate")
			if queued, err := repo.EnqueueWithResult(ctx, duplicate); err != nil || queued {
				t.Fatalf("duplicate must not be reported as newly queued: %t %v", queued, err)
			}
			var observations int
			if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_playback_observations`).Scan(&observations); err != nil || observations != 1 {
				t.Fatalf("duplicate sidecar leaked or original deleted: count=%d err=%v", observations, err)
			}
			if err := repo.Enqueue(ctx, makeTask("wrapper-duplicate")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLegacyCoalescingCannotModifyObservedOccurrence(t *testing.T) {
	ctx := context.Background()
	_, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	if _, err := raw.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id,source_key,historical) VALUES('observed','plex:play',0)`); err != nil {
		t.Fatal(err)
	}
	for i, ep := range []int{5, 6} {
		id, key := "observed", "dated"
		if i == 1 {
			id, key = "legacy", "undated"
		}
		item := &model.OutboxItem{ID: id, IdempotencyKey: key, UserID: userID, Tracker: "myanimelist", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "mal:10", SeriesTitle: "Anime", SeasonNumber: 1, EpisodeNumber: ep}
		if queued, err := repo.EnqueueWithResult(ctx, item); err != nil || !queued {
			t.Fatalf("enqueue %s %t %v", key, queued, err)
		}
	}
	var progress int
	if err := raw.QueryRowContext(ctx, `SELECT episode_number FROM sync_outbox WHERE id='observed'`).Scan(&progress); err != nil || progress != 5 {
		t.Fatalf("undated source rewrote the observed occurrence: %d %v", progress, err)
	}
}

func TestLegacyEnqueueWithResultStillReportsActualCoalescing(t *testing.T) {
	ctx := context.Background()
	_, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	for i, ep := range []int{5, 6} {
		item := &model.OutboxItem{ID: fmt.Sprint(i), IdempotencyKey: fmt.Sprint(ep), UserID: userID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:10", TargetMediaID: "mal:10", SeriesTitle: "Manga", EpisodeNumber: ep}
		if queued, err := repo.EnqueueWithResult(ctx, item); err != nil || !queued {
			t.Fatalf("actual coalescing must report durable work: %t %v", queued, err)
		}
	}
	pending, err := repo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].EpisodeNumber != 6 {
		t.Fatalf("legacy coalescing changed: %+v %v", pending, err)
	}
}
