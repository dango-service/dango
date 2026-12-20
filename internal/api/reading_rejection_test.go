package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

func TestRejectReadingReviewRetiresLegacyEventsWithoutCrossingFormatsOrTrackers(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for _, tc := range []struct {
		id, kind, tracker, source string
		chapter                   int
	}{
		{"old", "manga", "myanimelist", "mal:162032", 163},
		{"selected", "manga", "myanimelist", "mal:162032", 164},
		{"coalesced", "manga", "mal", "mal:162032", 165},
		{"novel", "novel", "myanimelist", "mal:162032", 170},
		{"anilist", "manga", "anilist", "mal:162032", 164},
		{"other-source", "manga", "myanimelist", "mal:1", 164},
	} {
		if err := s.outboxRepo.Enqueue(ctx, &model.OutboxItem{ID: tc.id, IdempotencyKey: tc.id, UserID: user.ID, Tracker: tc.tracker, MediaType: tc.kind, MediaItemID: tc.source, SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: tc.chapter, Status: "review"}); err != nil {
			t.Fatal(err)
		}
		scope := fmt.Sprintf(`{"media_type":%q}`, tc.kind)
		tracker := tc.tracker
		if tracker == "myanimelist" {
			tracker = "mal"
		}
		if tc.id == "selected" {
			scope = `{"media_type":"manga","idempotency_key":"selected"}`
		}
		sourceID := "162032"
		if tc.id == "other-source" {
			sourceID = "1"
		}
		// Direct insertion preserves legacy duplicates that modern CreateReview coalesces.
		if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO user_reviews(id,user_id,series_title,source_provider,source_id,source_scope,season,episode,target_provider,target_id,status) VALUES(?,?,'Lord of Mysteries','mal',?,?,1,?,?,'','pending')`, tc.id, user.ID, sourceID, scope, tc.chapter, tracker); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"selected", "selected"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/review/"+id+"/reject", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("reject failed: %d %s", res.Code, res.Body.String())
		}
	}
	// Retrying an old rejection must not consume a later reading decision.
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO user_reviews(id,user_id,series_title,source_provider,source_id,source_scope,episode,target_provider,target_id,status) VALUES('later',?,'Lord of Mysteries','mal','162032','{"media_type":"manga"}',200,'mal','','pending')`, user.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.Enqueue(ctx, &model.OutboxItem{ID: "later", IdempotencyKey: "later", UserID: user.ID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:162032", SeriesTitle: "Lord of Mysteries", EpisodeNumber: 200, Status: "review"}); err != nil {
		t.Fatal(err)
	}
	if err := db.RejectReview(ctx, "selected"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "selected", "coalesced", "novel", "anilist", "other-source", "later"} {
		wantEvent, wantReview := "review", "pending"
		if id == "old" || id == "selected" || id == "coalesced" {
			wantEvent, wantReview = "review_rejected", "rejected"
		}
		var eventStatus, reviewStatus string
		if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id=?`, id).Scan(&eventStatus); err != nil {
			t.Fatal(err)
		}
		if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM user_reviews WHERE id=?`, id).Scan(&reviewStatus); err != nil {
			t.Fatal(err)
		}
		if eventStatus != wantEvent || reviewStatus != wantReview {
			t.Errorf("%s: event=%s review=%s, want %s/%s", id, eventStatus, reviewStatus, wantEvent, wantReview)
		}
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, review := range reviews {
		if review.ID == "old" || review.ID == "selected" || review.ID == "coalesced" {
			t.Fatalf("rejected legacy review reappeared: %+v", review)
		}
	}
}
