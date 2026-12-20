package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestDeadDuplicateDoesNotMaskOriginalWaitingForReview(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	item := &model.OutboxItem{ID: "waiting", IdempotencyKey: "same-occurrence", UserID: user.ID, Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Review duplicate", SeasonNumber: 1, EpisodeNumber: 4, Status: "review"}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox (id,idempotency_key,user_id,tracker,media_type,media_item_id,series_title,episode_number,status)
		VALUES ('dead-copy','same-occurrence',?,'anilist','anime','tvdb:100','Review duplicate',4,'dead')`, user.ID); err != nil {
		t.Fatal(err)
	}
	review := &model.ReviewItem{ID: "duplicate-review", UserID: user.ID, SeriesTitle: item.SeriesTitle, SourceProvider: "tvdb", SourceID: "100",
		SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:100","idempotency_key":"same-occurrence"}`, Season: 1, Episode: 4,
		TargetProvider: "anilist", CandidateTargetID: "1", ProposedSrcRange: "4", ProposedTargetRange: "4", TargetRange: "4"}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/review/approve-all", session, nil))
	if rr.Code != 200 {
		t.Fatalf("HTTP=%d %s", rr.Code, rr.Body.String())
	}
	stored, err := db.GetOutboxItemByID(ctx, item.ID)
	if err != nil || stored == nil || stored.Status != "pending" || stored.TargetMediaID != "anilist:1" {
		t.Fatalf("original was not resumed: %+v %v", stored, err)
	}
	var count int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE status='pending'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending=%d %v", count, err)
	}
}
