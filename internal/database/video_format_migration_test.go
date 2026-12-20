package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestVideoRecoveryKeepsOnlyCurrentProgressAndPreservesObservedPlays(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "recover.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "u"}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id, status, date string
		ep               int
	}{{"old", "review", "2026-01-01", 2}, {"observed", "review", "2026-01-01", 2}, {"new", "completed", "2026-01-03", 3}} {
		_, err := db.db.Exec(`INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,episode_number,status,created_at) VALUES(?,?,'u','anilist','anime','tvdb:42','anilist:1','Work',?,?,?)`, row.id, row.id, row.ep, row.status, row.date)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.Exec(`INSERT INTO sync_playback_observations(event_id,source_key) VALUES('observed','distinct-play')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "observed"} {
		if handled, err := db.ResumeApprovedReview(ctx, "u", "anilist", id, "anilist:1"); err != nil || !handled {
			t.Fatalf("resume: %v %v", handled, err)
		}
	}
	for id, want := range map[string]string{"old": "superseded", "observed": "pending", "new": "completed"} {
		item, err := db.GetOutboxItemByID(ctx, id)
		if err != nil || item.Status != want {
			t.Fatalf("%s: %+v %v", id, item, err)
		}
	}
}

func TestReviewedMovieConversionRollsBackAmbiguousHistory(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "movie.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "u"}); err != nil {
		t.Fatal(err)
	}
	_, err = db.db.Exec(`INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,episode_number,status) VALUES('evt','key','u','trakt','anime','tmdb:123','Film',1,'review')`)
	if err != nil {
		t.Fatal(err)
	}
	review := &model.ReviewItem{ID: "rev", UserID: "u", SeriesTitle: "Film", SourceProvider: "tmdb", SourceID: "123", SourceScope: `{"media_type":"anime","idempotency_key":"key"}`, Season: 1, Episode: 1, TargetProvider: "trakt", ProposedSrcRange: "1"}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	_, err = db.db.Exec(`INSERT INTO sync_history_batches(event_id,episodes) VALUES('evt','[{"season":1,"number":1},{"season":1,"number":2}]')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ApproveReviewWithFormat(ctx, "rev", "99", "1", "1", nil, false, "", "movie"); err != ErrVideoReviewConflict {
		t.Fatal(err)
	}
	r, err := db.GetReviewByID(ctx, "rev")
	if err != nil || r.Status != "pending" {
		t.Fatalf("review=%+v %v", r, err)
	}
	_, err = db.db.Exec(`UPDATE sync_history_batches SET episodes='[{"season":1,"number":1,"source_key":"play","watched_at":"2026-01-01T10:00:00Z"}]' WHERE event_id='evt'`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ApproveReviewWithFormat(ctx, "rev", "99", "1", "1", nil, false, "", "movie"); err != nil {
		t.Fatal(err)
	}
	format, err := db.GetVideoFormat(ctx, "evt")
	if err != nil || format != "movie" {
		t.Fatal(format, err)
	}
	obs, err := db.GetPlaybackObservation(ctx, "evt")
	if err != nil || obs == nil || obs.SourceKey != "play" || !obs.Historical {
		t.Fatalf("observation=%+v %v", obs, err)
	}
}

func TestVideoFormatMigrationPreservesLegacyEventsAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "u", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	_, err = db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,season_number,episode_number,status) VALUES ('old','old','u','trakt','anime','tmdb:123','Film',1,1,'review')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `DROP TABLE sync_video_formats`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		db, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		format, err := db.GetVideoFormat(ctx, "old")
		if err != nil || format != "" {
			t.Fatalf("legacy format was guessed: %q %v", format, err)
		}
		item, err := db.GetOutboxItemByID(ctx, "old")
		if err != nil || item == nil || item.MediaType != "anime" || item.Status != "review" {
			t.Fatalf("legacy event changed: %+v %v", item, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
