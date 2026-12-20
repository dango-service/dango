package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestReviewResumptionSurvivesRestartAndBackgroundRetry(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	ctx := context.Background()
	review := &model.ReviewItem{ID: "durable-review", UserID: user.ID, SeriesTitle: "Historical approval", SourceProvider: "tvdb", SourceID: "100",
		SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:100","idempotency_key":"durable-occurrence","historical":true}`,
		Season:      2, Episode: 5, TargetProvider: "anilist", CandidateTargetID: "1", ProposedSrcRange: "5", ProposedTargetRange: "5", TargetRange: "5"}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2020, 1, 2, 3, 4, 5, 123456789, time.UTC)
	if err := db.SavePlaybackObservation(ctx, review.ID, &model.PlaybackObservation{SourceKey: "durable-source-key", WatchedAt: &at, Historical: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `CREATE TRIGGER deny_queue BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'queue unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/review/approve-all", session, nil))
	if rr.Code != 200 {
		t.Fatalf("HTTP=%d %s", rr.Code, rr.Body.String())
	}
	jobs, err := db.PendingReviewResumptions(ctx, user.ID, true)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("resumption was lost: %+v %v", jobs, err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `DROP TRIGGER deny_queue`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := database.Open(s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	// Make the delayed job due; retry scheduling itself must survive restart.
	if _, err := reopened.SQLDB().ExecContext(ctx, `UPDATE sync_review_resumptions SET next_attempt_at=''`); err != nil {
		t.Fatal(err)
	}
	restarted := NewServer(s.cfg, reopened)
	workerCtx, cancel := context.WithCancel(ctx)
	restarted.StartBackgroundTasks(workerCtx)
	defer func() { cancel(); restarted.StopBackgroundTasks() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var count int
		if err := reopened.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background worker did not recover the approved operation")
		}
		time.Sleep(50 * time.Millisecond)
	}
	var id string
	if err := reopened.SQLDB().QueryRowContext(ctx, `SELECT id FROM sync_outbox`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	obs, err := reopened.GetPlaybackObservation(ctx, id)
	if err != nil || obs == nil || obs.SourceKey != "durable-source-key" || !obs.Historical || obs.WatchedAt == nil || !obs.WatchedAt.Equal(at) {
		t.Fatalf("observation changed: %+v %v", obs, err)
	}
	if _, failures := restarted.resumePendingReviewDecisions(ctx, user.ID, true); len(failures) > 0 {
		t.Fatal(failures)
	}
	var count int
	if err := reopened.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retry duplicated work: %d %v", count, err)
	}
}

func TestReviewResumptionAcknowledgementFailureDoesNotReplayArchivedOriginal(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	item := &model.OutboxItem{ID: "original", IdempotencyKey: "original-occurrence", UserID: user.ID, Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Audit anime", SeasonNumber: 1, EpisodeNumber: 4, Status: "review"}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	review := &model.ReviewItem{ID: "ack-review", UserID: user.ID, SeriesTitle: item.SeriesTitle, SourceProvider: "tvdb", SourceID: "100",
		SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:100","idempotency_key":"original-occurrence"}`, Season: 1, Episode: 4,
		TargetProvider: "anilist", TargetID: "1", CandidateTargetID: "1", ProposedSrcRange: "4", ProposedTargetRange: "4", TargetRange: "4"}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `CREATE TRIGGER deny_ack BEFORE DELETE ON sync_review_resumptions BEGIN SELECT RAISE(ABORT,'ack unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/review/approve-all", session, nil))
	if rr.Code != 200 {
		t.Fatalf("HTTP=%d %s", rr.Code, rr.Body.String())
	}
	if err := s.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `DROP TRIGGER deny_ack`); err != nil {
		t.Fatal(err)
	}
	if _, failures := s.resumePendingReviewDecisions(ctx, user.ID, true); len(failures) > 0 {
		t.Fatal(failures)
	}
	var pending, jobs int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE status='pending'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_review_resumptions`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || jobs != 0 {
		t.Fatalf("replayed completed occurrence or failed to acknowledge: pending=%d jobs=%d", pending, jobs)
	}
}

func TestBulkApprovalContinuesAfterOneCandidateFails(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for _, id := range []string{"good", "bad"} {
		review := &model.ReviewItem{ID: id, UserID: user.ID, SeriesTitle: id, SourceProvider: "tvdb", SourceID: id,
			SourceScope: `{"media_type":"anime"}`, Season: 1, Episode: 1, TargetProvider: "anilist", CandidateTargetID: "1", ProposedSrcRange: "1", ProposedTargetRange: "1", TargetRange: "1"}
		if err := db.CreateReview(ctx, review); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SQLDB().ExecContext(ctx, `CREATE TRIGGER deny_one BEFORE UPDATE ON user_reviews WHEN NEW.id='bad' AND NEW.status='approved' BEGIN SELECT RAISE(ABORT,'bad approval denied'); END`); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/review/approve-all", session, nil))
	if rr.Code != 200 {
		t.Fatalf("HTTP=%d %s", rr.Code, rr.Body.String())
	}
	good, err := db.GetReviewByID(ctx, "good")
	if err != nil {
		t.Fatal(err)
	}
	bad, err := db.GetReviewByID(ctx, "bad")
	if err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE status='pending'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if good.Status != "approved" || bad.Status != "pending" || pending != 1 {
		t.Fatalf("good=%s bad=%s queued=%d", good.Status, bad.Status, pending)
	}
}

func TestReviewApprovalRollsBackIfDurableResumptionCannotBeSaved(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	review := &model.ReviewItem{ID: "atomic", UserID: user.ID, SeriesTitle: "Atomic approval", SourceProvider: "tvdb", SourceID: "100", SourceScope: `{"media_type":"anime"}`,
		Season: 1, Episode: 1, TargetProvider: "anilist", CandidateTargetID: "1", ProposedSrcRange: "1", ProposedTargetRange: "1", TargetRange: "1"}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `CREATE TRIGGER deny_resumption BEFORE INSERT ON sync_review_resumptions BEGIN SELECT RAISE(ABORT,'resumption unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	count, err := s.db.ApproveAllReviews(ctx, user.ID)
	if err == nil || count != 0 {
		t.Fatalf("count=%d err=%v", count, err)
	}
	stored, err := db.GetReviewByID(ctx, review.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := db.GetOverrides(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "pending" || len(rules) != 0 {
		t.Fatalf("partial decision committed: review=%+v overrides=%+v", stored, rules)
	}
}
