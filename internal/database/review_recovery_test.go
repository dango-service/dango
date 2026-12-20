package database_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestOpenRepairsPreviouslyApprovedReviewEvents(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "approved-review.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	user := &model.User{ID: "review-user", Username: "review-user", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tracker, targetID string
		followup                bool
	}{
		{"missing-followup", "myanimelist", "62922", false},
		{"existing-followup", "anilist", "202250", true},
	} {
		key := "original-" + tc.name
		scope := fmt.Sprintf(`{"idempotency_key":%q}`, key)
		review := &model.ReviewItem{
			ID: "review-" + tc.name, UserID: user.ID, SeriesTitle: "Episode 7",
			SourceProvider: "tvdb", SourceID: "470347", SourceScope: scope,
			Season: 1, Episode: 7, TargetProvider: tc.tracker,
			TargetID: tc.targetID, CandidateTargetID: tc.targetID,
			Status: "approved",
		}
		if err := db.CreateReview(ctx, review); err != nil {
			t.Fatal(err)
		}
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox
			(id, idempotency_key, user_id, tracker, media_type, media_item_id,
			series_title, episode_number, status)
			VALUES (?, ?, ?, ?, 'anime', 'tvdb:470347', 'Episode 7', 7, 'review')`,
			key, key, user.ID, tc.tracker)
		if err != nil {
			t.Fatal(err)
		}
		if tc.followup {
			_, err = db.SQLDB().ExecContext(ctx, `INSERT INTO sync_timeline
				(id, idempotency_key, user_id, tracker, media_type, media_item_id,
				 series_title, episode_number, status)
				VALUES (?, ?, ?, ?, 'anime', 'tvdb:470347', 'Episode 7', 7, 'completed')`,
				"followup-"+tc.name, key+":review:"+review.ID, user.ID, tc.tracker)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct{ id, status, target string }{
		{"original-missing-followup", "pending", "mal:62922"},
		{"original-existing-followup", "superseded", ""},
	} {
		var status, target string
		if err := db.SQLDB().QueryRowContext(ctx,
			`SELECT status, target_media_id FROM sync_outbox WHERE id = ?`, tc.id).Scan(&status, &target); err != nil {
			t.Fatal(err)
		}
		if status != tc.status || target != tc.target {
			t.Errorf("%s: status=%s target=%s, want %s %s", tc.id, status, target, tc.status, tc.target)
		}
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("expected resumed original and completed follow-up, got %+v", events)
	}
}

func TestDeletedTimelineHistorySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "deleted-history.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	user := &model.User{ID: "history-user", Username: "history-user", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	_, err = db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox
		(id, idempotency_key, user_id, tracker, media_type, media_item_id,
		 series_title, episode_number, status)
		VALUES ('deleted-event', 'deleted-event', ?, 'anilist', 'anime', 'tvdb:470347',
		 'Episode 7', 7, 'review')`, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteOutboxItem(ctx, "deleted-event"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ID != "deleted-event" || events[0].Status != "deleted" {
		t.Fatalf("deleted event missing from durable timeline: %+v", events)
	}
	var count int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE id = 'deleted-event'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleted event remains dispatchable: count=%d err=%v", count, err)
	}
}
