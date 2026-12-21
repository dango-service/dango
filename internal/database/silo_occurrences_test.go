package database

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func TestSiloOccurrenceQueuedDedupsNearDuplicatePlays(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	user := &model.User{ID: "u-silo", Username: "silo", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	firstAt := time.Date(2026, 12, 19, 12, 2, 31, 0, time.UTC)
	dupAt := firstAt.Add(2*time.Minute + 28*time.Second)
	laterAt := firstAt.Add(2 * time.Hour)

	first := &model.OutboxItem{
		ID:             "ev-silo-1",
		IdempotencyKey: "silo:cia:s1e2:1",
		UserID:         user.ID,
		Tracker:        "trakt",
		MediaType:      "show",
		MediaItemID:    "tvdb:462856",
		SeriesTitle:    "CIA",
		SeasonNumber:   1,
		EpisodeNumber:  2,
		Status:         "pending",
		MaxRetries:     5,
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO sync_outbox (id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title, season_number, episode_number, status, max_retries) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		first.ID, first.IdempotencyKey, first.UserID, first.Tracker, first.MediaType, first.MediaItemID, first.SeriesTitle, first.SeasonNumber, first.EpisodeNumber, first.Status, first.MaxRetries); err != nil {
		t.Fatalf("insert first outbox item: %v", err)
	}
	if err := db.SavePlaybackObservation(ctx, first.ID, &model.PlaybackObservation{
		SourceKey: "silo:ep-2",
		WatchedAt: &firstAt,
	}); err != nil {
		t.Fatalf("save observation: %v", err)
	}

	// 2m28s later for same episode and source_key -> duplicate
	dupItem := *first
	dupItem.ID = "ev-silo-2"
	seen, err := db.SiloOccurrenceQueued(ctx, &dupItem, model.PlaybackObservation{SourceKey: "silo:ep-2", WatchedAt: &dupAt})
	if err != nil || !seen {
		t.Fatalf("expected near-duplicate Silo play to be deduplicated, got seen=%v err=%v", seen, err)
	}

	// 2 hours later -> genuine rewatch, allowed
	seen, err = db.SiloOccurrenceQueued(ctx, &dupItem, model.PlaybackObservation{SourceKey: "silo:ep-2", WatchedAt: &laterAt})
	if err != nil || seen {
		t.Fatalf("expected rewatch 2h later to be allowed, got seen=%v err=%v", seen, err)
	}

	// Different episode within 2m -> allowed
	otherEp := dupItem
	otherEp.EpisodeNumber = 3
	seen, err = db.SiloOccurrenceQueued(ctx, &otherEp, model.PlaybackObservation{SourceKey: "silo:ep-3", WatchedAt: &dupAt})
	if err != nil || seen {
		t.Fatalf("expected different episode to be allowed, got seen=%v err=%v", seen, err)
	}
}
