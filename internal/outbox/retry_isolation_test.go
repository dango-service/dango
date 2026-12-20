package outbox_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestRetryOneDLQMustKeepDistinctEvents(t *testing.T) {
	for _, scenario := range []string{"different_watched_dates", "different_catalog_same_title", "other_work_control", "exact_duplicate_control"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			db, raw, user := setupTestDB(t)
			repo := outbox.NewRepository(raw)
			at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
			for i, id := range []string{"selected", "other"} {
				item := &model.OutboxItem{ID: id, IdempotencyKey: "key-" + id, UserID: user, Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:100", TargetMediaID: "trakt:40", SeriesTitle: "Shared title", SeasonNumber: 1, EpisodeNumber: 1}
				date := at
				source := "native-play"
				if i == 1 {
					switch scenario {
					case "different_watched_dates":
						date = at.Add(24 * time.Hour)
						source = "another-play"
					case "different_catalog_same_title":
						item.MediaItemID = "tvdb:200"
						item.TargetMediaID = "trakt:41"
						source = "other-catalog-play"
					case "other_work_control":
						item.MediaItemID = "tvdb:300"
						item.TargetMediaID = "trakt:42"
						item.SeriesTitle = "Other title"
						source = "other-work-play"
					}
				}
				if err := db.SavePlaybackObservation(ctx, id, &model.PlaybackObservation{SourceKey: source, WatchedAt: &date, Historical: true}); err != nil {
					t.Fatal(err)
				}
				if err := repo.Enqueue(ctx, item); err != nil {
					t.Fatal(err)
				}
				if err := repo.MarkDead(ctx, id, errors.New("simulated provider failure")); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.RetryDLQ(ctx, "selected"); err != nil {
				t.Fatal(err)
			}
			var selected string
			if err := raw.QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id='selected'`).Scan(&selected); err != nil || selected != "pending" {
				t.Fatalf("selected status=%s err=%v", selected, err)
			}
			var retained string
			err := raw.QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id='other'`).Scan(&retained)
			if err != nil {
				t.Fatal(err)
			}
			var timeline int
			if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_timeline WHERE id='other'`).Scan(&timeline); err != nil {
				t.Fatal(err)
			}
			t.Logf("selected=%s other_exists=%v other_status=%q other_timeline_rows=%d", selected, err == nil, retained, timeline)
			if err != nil || retained != "dead" || timeline != 1 {
				t.Fatal("retrying the selected event changed another failed event or its timeline record")
			}
		})
	}
}
