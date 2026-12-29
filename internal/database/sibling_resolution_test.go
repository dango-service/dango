package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestGetSiblingResolution(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	user := &model.User{ID: "u1", Username: "alice", Role: "admin", PasswordHash: "x"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	insert := func(id, tracker, status, targetID, reqID, vf string) {
		t.Helper()
		_, err := db.SQLDB().ExecContext(ctx, `
			INSERT INTO sync_outbox (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status)
			VALUES (?, ?, ?, ?, 'anime', 'tvdb:407520', ?, 'The Eminence in Shadow', 2, 1, ?)`,
			id, "k-"+id, user.ID, tracker, targetID, status)
		if err != nil {
			t.Fatalf("insert outbox %s: %v", id, err)
		}
		if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_event_requests(event_id, request_id) VALUES (?, ?)`, id, reqID); err != nil {
			t.Fatalf("insert request %s: %v", id, err)
		}
		if vf != "" {
			if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_video_formats(event_id, video_format) VALUES (?, ?)`, id, vf); err != nil {
				t.Fatalf("insert format %s: %v", id, err)
			}
		}
	}

	insert("ev-trakt", "trakt", "pending", "", "req-1", "")
	insert("ev-mal", "myanimelist", "done", "mal:54595", "req-1", "series")
	insert("ev-simkl", "simkl", "pending", "simkl:2010539", "req-1", "")
	insert("ev-other", "anilist", "done", "anilist:999", "req-2", "movie")

	res, err := db.GetSiblingResolution(ctx, "ev-trakt")
	if err != nil {
		t.Fatalf("GetSiblingResolution: %v", err)
	}
	if res == nil {
		t.Fatalf("expected non-nil resolution")
	}
	if res.VideoFormat != "series" {
		t.Fatalf("expected video_format=series, got %q", res.VideoFormat)
	}
	if !res.InFlight {
		t.Fatalf("expected InFlight=true while simkl sibling is pending")
	}
	if len(res.TargetMediaIDs) != 2 {
		t.Fatalf("expected 2 sibling target IDs, got %v", res.TargetMediaIDs)
	}
}
