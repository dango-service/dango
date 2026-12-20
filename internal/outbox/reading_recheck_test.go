package outbox_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestNewReadingSnapshotRetiresOnlyOlderReviewInSameCycleAndTracker(t *testing.T) {
	ctx := context.Background()
	_, raw, user := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	work := strings.Repeat("a", 64)
	key := func(epoch, chapter string) string { return "reading-v2:" + epoch + ":" + work + ":" + chapter }
	for _, row := range []struct{ id, tracker, epoch string }{{"old", "myanimelist", "initial"}, {"other-tracker", "anilist", "initial"}, {"other-cycle", "myanimelist", "reread"}} {
		item := &model.OutboxItem{ID: row.id, UserID: user, Tracker: row.tracker, MediaType: "novel", MediaItemID: "mal:1", SeriesTitle: "Book", EpisodeNumber: 10, Status: "review", IdempotencyKey: key(row.epoch, "10")}
		if err := repo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		scope := fmt.Sprintf(`{"media_type":"novel","idempotency_key":%q}`, item.IdempotencyKey)
		_, err := raw.ExecContext(ctx, `INSERT INTO user_reviews(id,user_id,series_title,source_provider,source_id,source_scope,season,episode,target_provider,target_id,status) VALUES(?,?,'Book','mal','1',?,1,10,?,'','pending')`, "review-"+row.id, user, scope, row.tracker)
		if err != nil {
			t.Fatal(err)
		}
	}
	newItem := &model.OutboxItem{ID: "new", UserID: user, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:1", SeriesTitle: "Book", EpisodeNumber: 11, IdempotencyKey: key("initial", "11")}
	if err := repo.Enqueue(ctx, newItem); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, task, review string }{{"old", "superseded", "resolved"}, {"other-tracker", "review", "pending"}, {"other-cycle", "review", "pending"}} {
		var task, review string
		if err := raw.QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id=?`, row.id).Scan(&task); err != nil {
			t.Fatal(err)
		}
		if err := raw.QueryRowContext(ctx, `SELECT status FROM user_reviews WHERE id=?`, "review-"+row.id).Scan(&review); err != nil {
			t.Fatal(err)
		}
		if task != row.task || review != row.review {
			t.Errorf("%s task=%s review=%s", row.id, task, review)
		}
	}
	redelivery := &model.OutboxItem{ID: "redelivery", UserID: user, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:1", SeriesTitle: "Book", EpisodeNumber: 10, IdempotencyKey: key("initial", "10")}
	if queued, err := repo.EnqueueWithResult(ctx, redelivery); err != nil || queued {
		t.Fatalf("older snapshot was reactivated: queued=%v err=%v", queued, err)
	}
}

func TestSupersededReadingRechecksOnlyUnappliedSnapshots(t *testing.T) {
	for _, guard := range []string{"none", "applied", "occurrence", "newer", "undone"} {
		t.Run(guard, func(t *testing.T) {
			ctx := context.Background()
			_, raw, user := setupTestDB(t)
			repo := outbox.NewRepository(raw)
			old := &model.OutboxItem{ID: "old", IdempotencyKey: "same", UserID: user, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Lord of the Mysteries", EpisodeNumber: 170, Status: "superseded"}
			if err := repo.Enqueue(ctx, old); err != nil {
				t.Fatal(err)
			}
			applied := 0
			if guard == "applied" {
				applied = 1
			}
			if _, err := raw.ExecContext(ctx, `INSERT INTO sync_playback_plans(event_id,user_id,tracker,target_id,plan_json,applied) VALUES('old',?,'myanimelist','manga:mal:162032','{"skip":true}',?)`, user, applied); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, `INSERT INTO sync_event_states(event_id,before_state,after_state) VALUES('old','{}','{}')`); err != nil {
				t.Fatal(err)
			}
			switch guard {
			case "occurrence":
				if _, err := raw.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id,source_key,historical) VALUES('old','reader:dated',0)`); err != nil {
					t.Fatal(err)
				}
			case "newer":
				newer := *old
				newer.ID = "newer"
				newer.IdempotencyKey = "next"
				newer.EpisodeNumber = 171
				newer.Status = "pending"
				if err := repo.Enqueue(ctx, &newer); err != nil {
					t.Fatal(err)
				}
			case "undone":
				if _, err := raw.ExecContext(ctx, `INSERT INTO sync_undo_suppressions(user_id,tracker,idempotency_key,event_id) VALUES(?,'myanimelist','same','old')`, user); err != nil {
					t.Fatal(err)
				}
			}
			fresh := *old
			fresh.ID = "fresh"
			fresh.Status = "pending"
			volume := 8
			fresh.VolumeNumber = &volume
			if guard == "none" {
				if err := repo.MarkSupersededWithReason(ctx, old.ID, outbox.ErrSuperseded); err != nil {
					t.Fatal(err)
				}
			}
			queued, err := repo.EnqueueWithResult(ctx, &fresh)
			if err != nil {
				t.Fatal(err)
			}
			if queued != (guard == "none") {
				t.Fatalf("unexpected recheck queued=%t guard=%s", queued, guard)
			}
			var status string
			var plans int
			if err := raw.QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id='old'`).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_playback_plans WHERE event_id='old'`).Scan(&plans); err != nil {
				t.Fatal(err)
			}
			if guard == "none" {
				if status != "pending" || plans != 0 || fresh.ID != "old" {
					t.Fatalf("stale plan was not reset: status=%s plans=%d id=%s", status, plans, fresh.ID)
				}
				var states int
				if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_event_states WHERE event_id='old'`).Scan(&states); err != nil {
					t.Fatal(err)
				}
				if states != 0 {
					t.Fatal("stale observed states survived recheck")
				}
				var archived int
				if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_timeline WHERE id='old'`).Scan(&archived); err != nil {
					t.Fatal(err)
				}
				if archived != 0 {
					t.Fatal("recheck left a duplicate terminal timeline event")
				}
			} else if status != "superseded" || plans != 1 {
				t.Fatalf("protected event changed: %s/%d", status, plans)
			}
		})
	}
}

func TestLegacyIgnoredEditionDoesNotBlockNewReading(t *testing.T) {
	ctx := context.Background()
	_, raw, user := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	item := &model.OutboxItem{ID: "fresh", UserID: user, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "anilist:216988", SeriesTitle: "Fixture", EpisodeNumber: 1, ReadingInput: &model.ReadingInput{Source: "anilist:216988", Chapter: 1}}
	if err := repo.PrepareReadingSnapshot(ctx, item); err != nil {
		t.Fatal(err)
	}
	work := model.ReadingWorkKey(item.IdempotencyKey)
	if _, err := raw.Exec(`CREATE TABLE reading_ignores(id TEXT PRIMARY KEY,user_id TEXT,work_key TEXT,tracker TEXT,title TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO reading_ignores(id,user_id,work_key,tracker,title) VALUES('legacy',?,?,?,?)`, user, work, "*", "Fixture"); err != nil {
		t.Fatal(err)
	}
	queued, err := repo.EnqueueWithResult(ctx, item)
	if err != nil || !queued {
		t.Fatalf("legacy ignore blocked reading: queued=%v err=%v", queued, err)
	}
}

func TestReadingRecheckPreservesOccurrenceAndUserSuppression(t *testing.T) {
	ctx := context.Background()
	_, raw, user := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	item := &model.OutboxItem{UserID: user, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", EpisodeNumber: 170, ReadingInput: &model.ReadingInput{Source: "mal:162032", ReadAt: &at}}
	key := func() string {
		t.Helper()
		if err := repo.PrepareReadingSnapshot(ctx, item); err != nil {
			t.Fatal(err)
		}
		return item.IdempotencyKey
	}
	higher := func(id string, chapter int) {
		t.Helper()
		next := *item
		next.ID, next.IdempotencyKey, next.EpisodeNumber, next.Status, next.ReadingInput = id, id, chapter, "pending", nil
		if err := repo.Enqueue(ctx, &next); err != nil {
			t.Fatal(err)
		}
		if err := repo.MarkCompleted(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	dated := key()
	higher("chapter-180", 180)
	if key() != dated {
		t.Fatal("later progress changed a dated occurrence key")
	}
	item.ReadingInput.ReadAt = nil
	undated := key()
	if _, err := raw.ExecContext(ctx, `INSERT INTO sync_undo_suppressions(user_id,tracker,idempotency_key,event_id) VALUES(?,?,?,?)`, user, item.Tracker, undated, "undone-recheck"); err != nil {
		t.Fatal(err)
	}
	higher("chapter-200", 200)
	if key() != undated {
		t.Fatal("later progress bypassed Undo of a reconciled snapshot")
	}
}

func TestReadingSnapshotsCoalesceChronologicallyToLatest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chapters []int
		wantKeep int
	}{
		{name: "forward progress 5 then 6 keeps 6", chapters: []int{5, 6}, wantKeep: 6},
		{name: "rollback correction 6 then 5 keeps 5", chapters: []int{6, 5}, wantKeep: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, raw, user := setupTestDB(t)
			repo := outbox.NewRepository(raw)
			base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

			items := make([]*model.OutboxItem, 0, len(tc.chapters))
			for i, ch := range tc.chapters {
				readAt := base.Add(time.Duration(i) * time.Second)
				item := &model.OutboxItem{
					ID:            fmt.Sprintf("ev-%d-%d", i, ch),
					UserID:        user,
					Tracker:       "anilist",
					MediaType:     "manga",
					MediaItemID:   "anilist:210331",
					SeriesTitle:   "Coalesce Test",
					EpisodeNumber: ch,
					Status:        "pending",
					ReadingInput:  &model.ReadingInput{Source: "anilist:210331", Chapter: ch, Scheme: "absolute", ReadAt: &readAt},
				}
				if err := repo.PrepareReadingSnapshot(ctx, item); err != nil {
					t.Fatal(err)
				}
				if err := repo.Enqueue(ctx, item); err != nil {
					t.Fatal(err)
				}
				items = append(items, item)
			}

			firstObsolete, err := repo.HasHigherProgress(ctx, items[0])
			if err != nil {
				t.Fatal(err)
			}
			if !firstObsolete {
				t.Fatalf("expected earlier reading snapshot ch=%d to be superseded by later ch=%d", tc.chapters[0], tc.chapters[1])
			}
			lastObsolete, err := repo.HasHigherProgress(ctx, items[1])
			if err != nil {
				t.Fatal(err)
			}
			if lastObsolete {
				t.Fatalf("expected latest reading snapshot ch=%d to remain active", tc.wantKeep)
			}
		})
	}
}
