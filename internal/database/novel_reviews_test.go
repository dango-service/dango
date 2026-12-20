package database_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestReadingRecoveryDoesNotReviveProgressCoveredByNewerSnapshot(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	work := strings.Repeat("a", 64)
	key := func(epoch, suffix string) string { return "reading-v2:" + epoch + ":" + work + ":" + suffix }
	for _, row := range []struct {
		id, key, status string
		chapter         int
	}{
		{"old", key("initial", "old"), "review", 10},
		{"new", key("initial", "new"), "completed", 11},
		{"reread", key("cycle-two", "new"), "review", 1},
	} {
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,season_number,episode_number,status) VALUES(?,?,'reader','myanimelist','novel','mal:1','Book',1,?,?)`, row.id, row.key, row.chapter, row.status)
		if err != nil {
			t.Fatal(err)
		}
	}
	scope := fmt.Sprintf(`{"media_type":"novel","idempotency_key":%q}`, key("initial", "old"))
	review := &model.ReviewItem{UserID: "reader", SeriesTitle: "Book", SourceProvider: "mal", SourceID: "1", SourceScope: scope, TargetProvider: "myanimelist"}
	if resumed, err := db.ResumeReadingReviews(ctx, review, "mal:1", "mal:1"); err != nil || !resumed {
		t.Fatalf("resumed=%v err=%v", resumed, err)
	}
	for _, tc := range []struct{ id, status string }{{"old", "superseded"}, {"new", "completed"}, {"reread", "review"}} {
		item, err := db.GetOutboxItemByID(ctx, tc.id)
		if err != nil || item == nil || item.Status != tc.status {
			t.Fatalf("%s: %+v %v", tc.id, item, err)
		}
	}
}

func TestReadingReviewKeepsCyclesSeparateAndTracksLatestScope(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "cycles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	work := strings.Repeat("a", 64)
	for _, v := range []struct {
		epoch   string
		chapter int
	}{{"initial", 5}, {"initial", 6}, {"reread", 1}} {
		key := fmt.Sprintf("reading-v2:%s:%s:%d", v.epoch, work, v.chapter)
		review := &model.ReviewItem{UserID: "reader", SeriesTitle: "Book", SourceProvider: "mal", SourceID: "1", SourceScope: fmt.Sprintf(`{"media_type":"novel","idempotency_key":%q}`, key), Season: 1, Episode: v.chapter, TargetProvider: "mal", ProposedSrcRange: "1-", TargetRange: "1-"}
		if err := db.CreateReview(ctx, review); err != nil {
			t.Fatal(err)
		}
	}
	reviews, err := db.GetReviews(ctx, "reader")
	if err != nil || len(reviews) != 2 {
		t.Fatalf("reviews=%+v err=%v", reviews, err)
	}
	for _, review := range reviews {
		if strings.Contains(review.SourceScope, ":initial:") && (review.Episode != 6 || !strings.Contains(review.SourceScope, ":6")) {
			t.Fatalf("stale scope: %+v", review)
		}
		if strings.Contains(review.SourceScope, ":reread:") && review.Episode != 1 {
			t.Fatalf("reread merged: %+v", review)
		}
	}
}

func TestReadingRecoveryRespectsArchivedNewerProgress(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "archived.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	work := strings.Repeat("a", 64)
	oldKey := "reading-v2:initial:" + work + ":old"
	newKey := "reading-v2:initial:" + work + ":new"
	_, err = db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,season_number,episode_number,status) VALUES('old',?,'reader','myanimelist','novel','mal:1','Book',1,10,'review')`, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.SQLDB().ExecContext(ctx, `INSERT INTO sync_timeline(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,season_number,episode_number,status) VALUES('new',?,'reader','myanimelist','novel','mal:1','Book',1,11,'completed')`, newKey)
	if err != nil {
		t.Fatal(err)
	}
	review := &model.ReviewItem{UserID: "reader", SeriesTitle: "Book", SourceProvider: "mal", SourceID: "1", SourceScope: fmt.Sprintf(`{"media_type":"novel","idempotency_key":%q}`, oldKey), TargetProvider: "myanimelist"}
	if resumed, err := db.ResumeReadingReviews(ctx, review, "mal:1", "mal:1"); err != nil || !resumed {
		t.Fatalf("resumed=%v err=%v", resumed, err)
	}
	item, err := db.GetOutboxItemByID(ctx, "old")
	if err != nil || item == nil || item.Status != "superseded" {
		t.Fatalf("old=%+v err=%v", item, err)
	}
}

func TestApprovedReadingReviewResumesHighestChapterOnly(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "novel-reviews.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	for _, chapter := range []int{27, 28, 29} {
		key := fmt.Sprintf("chapter-%d", chapter)
		if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox
			(id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title,
			 season_number, episode_number, status)
			VALUES (?, ?, 'reader', 'myanimelist', 'manhwa', 'anilist:218581', 'Manhwa without MAL', 1, ?, 'review')`, key, key, chapter); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateReview(ctx, &model.ReviewItem{UserID: "reader", SeriesTitle: "Manhwa without MAL", SourceProvider: "anilist", SourceID: "218581", SourceScope: fmt.Sprintf(`{"media_type":"manhwa","idempotency_key":%q}`, key), Season: 1, Episode: chapter, TargetProvider: "mal", ProposedSrcRange: "1-", TargetRange: "1-"}); err != nil {
			t.Fatal(err)
		}
	}
	// Existing installations can already have one pending review per chapter.
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO user_reviews
		(id, user_id, series_title, source_provider, source_id, source_scope, season, episode,
		 target_provider, target_id, status)
		VALUES ('old-chapter-review', 'reader', 'Manhwa without MAL', 'anilist', '218581',
		 '{"media_type":"manga"}', 1, 28, 'mal', '', 'pending')`); err != nil {
		t.Fatal(err)
	}
	reviews, err := db.GetReviews(ctx, "reader")
	if err != nil || len(reviews) != 1 || reviews[0].Episode != 29 {
		t.Fatalf("reviews=%+v err=%v", reviews, err)
	}
	resumed, err := db.ResumeReadingReviews(ctx, &reviews[0], "anilist:218581", "mal:12345")
	if err != nil || !resumed {
		t.Fatalf("resumed=%t err=%v", resumed, err)
	}
	for _, tc := range []struct{ id, want string }{{"chapter-27", "superseded"}, {"chapter-28", "superseded"}, {"chapter-29", "pending"}} {
		item, err := db.GetOutboxItemByID(ctx, tc.id)
		if err != nil || item == nil || item.Status != tc.want {
			t.Errorf("%s item=%+v err=%v", tc.id, item, err)
		}
	}
	var siblingStatus string
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM user_reviews WHERE id = 'old-chapter-review'`).Scan(&siblingStatus); err != nil || siblingStatus != "resolved" {
		t.Errorf("old review status=%q err=%v", siblingStatus, err)
	}
}

func TestNovelReviewCannotMergeWithOrResumeComicReview(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "reading-formats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"manga", "novel"} {
		if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,season_number,episode_number,status) VALUES(?,?,'reader','myanimelist',?,'mal:162032','Lord of Mysteries',1,164,'review')`, kind, kind, kind); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateReview(ctx, &model.ReviewItem{UserID: "reader", SeriesTitle: "Lord of Mysteries", SourceProvider: "mal", SourceID: "162032", SourceScope: fmt.Sprintf(`{"media_type":%q}`, kind), Season: 1, Episode: 164, TargetProvider: "mal", ProposedSrcRange: "1-", TargetRange: "1-"}); err != nil {
			t.Fatal(err)
		}
	}
	reviews, err := db.GetReviews(ctx, "reader")
	if err != nil || len(reviews) != 2 {
		t.Fatalf("reading formats merged: %+v %v", reviews, err)
	}
	var novel *model.ReviewItem
	for i := range reviews {
		if reviews[i].SourceScope == `{"media_type":"novel"}` {
			novel = &reviews[i]
		}
	}
	if novel == nil {
		t.Fatal("novel review is missing")
	}
	if resumed, err := db.ResumeReadingReviews(ctx, novel, "mal:162032", "mal:162032"); err != nil || !resumed {
		t.Fatalf("novel not resumed: %t %v", resumed, err)
	}
	comic, err := db.GetOutboxItemByID(ctx, "manga")
	if err != nil || comic.Status != "review" {
		t.Fatalf("comic task was resumed: %+v %v", comic, err)
	}
	remaining, err := db.GetReviews(ctx, "reader")
	if err != nil || len(remaining) != 1 || remaining[0].SourceScope != `{"media_type":"manga"}` {
		t.Fatalf("comic review was resolved by novel approval: %+v %v", remaining, err)
	}
}
