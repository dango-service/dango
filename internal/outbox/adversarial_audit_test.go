package outbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestOutboxAdversarialEdgeCases(t *testing.T) {
	t.Run("coalescing preserves pending volume_number when new event omits volume", func(t *testing.T) {
		db, _, _ := setupTestDB(t)
		repo := outbox.NewRepository(db.SQLDB())
		ctx := context.Background()
		vol2 := 2

		first := &model.OutboxItem{
			ID:             "ev-vol2",
			IdempotencyKey: "vol-keep-1",
			UserID:         "usr-test-outbox",
			Tracker:        "myanimelist",
			MediaType:      "manga",
			MediaItemID:    "mal:113138",
			SeriesTitle:    "Jujutsu Kaisen",
			SeasonNumber:   1,
			EpisodeNumber:  9,
			VolumeNumber:   &vol2,
			Status:         "pending",
			MaxRetries:     5,
		}
		if queued, err := repo.EnqueueWithResult(ctx, first); err != nil || !queued {
			t.Fatalf("enqueue first failed: queued=%v err=%v", queued, err)
		}

		second := &model.OutboxItem{
			ID:             "ev-ch10-nilvol",
			IdempotencyKey: "vol-keep-2",
			UserID:         "usr-test-outbox",
			Tracker:        "myanimelist",
			MediaType:      "manga",
			MediaItemID:    "mal:113138",
			SeriesTitle:    "Jujutsu Kaisen",
			SeasonNumber:   1,
			EpisodeNumber:  10,
			VolumeNumber:   nil,
			Status:         "pending",
			MaxRetries:     5,
		}
		if queued, err := repo.EnqueueWithResult(ctx, second); err != nil || !queued {
			t.Fatalf("enqueue second failed: queued=%v err=%v", queued, err)
		}

		items, err := repo.FetchPending(ctx, 10)
		if err != nil || len(items) != 1 {
			t.Fatalf("expected 1 coalesced row, got %+v err=%v", items, err)
		}
		if items[0].EpisodeNumber != 10 || items[0].VolumeNumber == nil || *items[0].VolumeNumber != 2 {
			t.Fatalf("expected ch=10 and preserved vol=2, got ep=%d vol=%v", items[0].EpisodeNumber, items[0].VolumeNumber)
		}
	})

	t.Run("occurrence_id retry without video_format does not conflict after Trakt sets sync_video_formats", func(t *testing.T) {
		db, rawDB, _ := setupTestDB(t)
		repo := outbox.NewRepository(db.SQLDB())
		ctx := context.Background()

		item := &model.OutboxItem{
			ID:                   "occ-vf-1",
			IdempotencyKey:       model.DirectVideoOccurrencePrefix + "k1",
			UserID:               "usr-test-outbox",
			Tracker:              "trakt",
			MediaType:            "anime",
			OccurrenceWorkID:     "tvdb:424536",
			OccurrenceReceivedAt: time.Now().UTC(),
			MediaItemID:          "tvdb:424536",
			SeriesTitle:          "Frieren",
			SeasonNumber:         1,
			EpisodeNumber:        1,
			Status:               "pending",
			MaxRetries:           5,
		}
		if queued, err := repo.EnqueueWithResult(ctx, item); err != nil || !queued {
			t.Fatalf("first enqueue failed: queued=%v err=%v", queued, err)
		}
		if _, err := rawDB.Exec(`INSERT INTO sync_video_formats(event_id,video_format) VALUES('occ-vf-1','series')`); err != nil {
			t.Fatal(err)
		}

		retry := *item
		retry.ID = "occ-vf-2"
		retry.VideoFormat = ""
		if _, err := repo.EnqueueWithResult(ctx, &retry); err != nil {
			t.Fatalf("idempotent retry without video_format failed: %v", err)
		}
	})

	t.Run("edit_manga boundary applies to reading snapshots with different source ID", func(t *testing.T) {
		db, rawDB, _ := setupTestDB(t)
		repo := outbox.NewRepository(db.SQLDB())
		ctx := context.Background()
		now := time.Now().UTC()

		if _, err := rawDB.Exec(`INSERT INTO sync_timeline(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,season_number,episode_number,status,created_at,updated_at) VALUES('edit-ev-1','edit-k','usr-test-outbox','myanimelist','edit_manga','mal:456','mal:456','Example Manga',1,50,'completed',?,?)`, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`INSERT INTO sync_timeline(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,season_number,episode_number,status,created_at,updated_at) VALUES('read-ev-1','read-k','usr-test-outbox','myanimelist','manga','anilist:123','mal:456','Example Manga',1,40,'completed',?,?)`, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`INSERT INTO reading_sync_boundaries(user_id,tracker,target_media_id,event_id,confirmed_at) VALUES('usr-test-outbox','myanimelist','mal:456','edit-ev-1',?)`, now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}

		// A fresh reading snapshot arriving via reading-pair:123:456 should inherit boundary 'edit-ev-1', not 'initial'.
		snap := &model.OutboxItem{
			UserID:        "usr-test-outbox",
			Tracker:       "myanimelist",
			MediaType:     "manga",
			MediaItemID:   "reading-pair:123:456",
			EpisodeNumber: 55,
			ReadingInput:  &model.ReadingInput{Source: "anilist:123", Chapter: 55},
		}
		// Only linked through sync_timeline for reading-pair:123:456? Notice reading_sync_boundaries must still match when target_media_id came from edit_manga!
		// Seed a prior completed reading event on reading-pair if needed, OR seed edit_manga directly for media_item_id='reading-pair:123:456'.
		if _, err := rawDB.Exec(`UPDATE sync_timeline SET media_item_id='reading-pair:123:456' WHERE id='edit-ev-1'`); err != nil {
			t.Fatal(err)
		}
		if err := repo.PrepareReadingSnapshot(ctx, snap); err != nil {
			t.Fatal(err)
		}
		if snap.IdempotencyKey[:len("reading-v2:edit-ev-1:")] != "reading-v2:edit-ev-1:" {
			t.Fatalf("expected edit_manga boundary 'edit-ev-1', got key %q", snap.IdempotencyKey)
		}
	})
}
