package database_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestOpenRequeuesOnlyLegacyMissingMALManga(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	user := &model.User{ID: "reader", Username: "reader", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, mediaType, message string }{
		{"missing-manga", "manga", `mal dispatcher: resolve manga: no manga found matching title "El Slime Estrella del Streaming"`},
		{"other-failure", "anime", "an unrelated permanent failure"},
	} {
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox
			(id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title,
			 episode_number, status, retry_count, last_error)
			VALUES (?, ?, ?, 'myanimelist', ?, 'anilist:216732', 'Test', 10, 'dead', 5, ?)`,
			tc.id, tc.id, user.ID, tc.mediaType, tc.message)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.SQLDB().ExecContext(ctx, `INSERT INTO sync_timeline
			(id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title,
			 episode_number, status, retry_count, last_error)
			VALUES (?, ?, ?, 'myanimelist', ?, 'anilist:216732', 'Test', 10, 'dead', 5, ?)`,
			tc.id, tc.id, user.ID, tc.mediaType, tc.message)
		if err != nil {
			t.Fatal(err)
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
	var status string
	var retries int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT status, retry_count FROM sync_outbox WHERE id = 'missing-manga'`).Scan(&status, &retries); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || retries != 0 {
		t.Fatalf("legacy manga: status=%s retries=%d", status, retries)
	}
	var count int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_timeline WHERE id = 'missing-manga'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("legacy dead snapshot remains: %d, %v", count, err)
	}
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id = 'other-failure'`).Scan(&status); err != nil || status != "dead" {
		t.Fatalf("unrelated failure changed: %s, %v", status, err)
	}
}
