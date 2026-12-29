package outbox

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestEnqueuePersistsSharedSyncRequestIDAcrossTrackers(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "request_group.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	user := &model.User{ID: "u-req", Username: "reader", PasswordHash: "fixture"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	repo := NewRepository(db.SQLDB())
	reqCtx := model.WithSyncRequestID(ctx, "req-ch-241")

	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO reading_sync_boundaries(user_id,tracker,target_media_id,event_id,confirmed_at) VALUES(?,?,?,?,?)`,
		user.ID, "myanimelist", "mal:147692", "boundary-1", "2026-12-28T02:05:25Z"); err != nil {
		t.Fatal(err)
	}
	const work = "4edb178a6cca1f46ff20fd226df6191bcfefe9eafb0b96e485dfb4c605adb0f5"

	mal := &model.OutboxItem{
		ID:             "ev-mal",
		IdempotencyKey: "reading-v2:boundary-1:" + work + ":mal-hash",
		UserID:         user.ID,
		Tracker:        "myanimelist",
		MediaType:      "manga",
		MediaItemID:    "mal:147692",
		TargetMediaID:  "mal:147692",
		SeriesTitle:    "I Shall Master This Family",
		SeasonNumber:   1,
		EpisodeNumber:  241,
	}
	ani := &model.OutboxItem{
		ID:             "ev-ani",
		IdempotencyKey: "reading-v2:initial:" + work + ":ani-hash",
		UserID:         user.ID,
		Tracker:        "anilist",
		MediaType:      "manga",
		MediaItemID:    "anilist:130429",
		TargetMediaID:  "anilist:130429",
		SeriesTitle:    "I Shall Master This Family",
		SeasonNumber:   1,
		EpisodeNumber:  241,
	}

	for _, item := range []*model.OutboxItem{mal, ani} {
		queued, err := repo.EnqueueWithResult(reqCtx, item)
		if err != nil || !queued {
			t.Fatalf("enqueue %s: queued=%v err=%v", item.Tracker, queued, err)
		}
	}

	for _, id := range []string{mal.ID, ani.ID} {
		got, err := db.GetEventRequestID(ctx, id)
		if err != nil {
			t.Fatalf("get request id for %s: %v", id, err)
		}
		if got != "req-ch-241" {
			t.Fatalf("event %s request_id=%q, want %q", id, got, "req-ch-241")
		}
	}
}
