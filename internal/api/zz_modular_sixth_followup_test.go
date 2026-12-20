package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAuditModularSixthRescanMustRespectDecisionForSameOccurrence(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			s, db, user, session, review, _ := fifthMissingCoordinates(t, true)
			if decision == "approve" {
				fifthApprove(t, s, db, session, review)
			} else {
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+review.ID+"/reject", session, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("reject HTTP=%d body=%s", rec.Code, rec.Body.String())
				}
			}
			repeat := secondRoundScan(s, session)
			if repeat.Code != http.StatusOK {
				t.Fatalf("scan HTTP=%d body=%s", repeat.Code, repeat.Body.String())
			}
			var pending, total int
			if err := db.SQLDB().QueryRow("SELECT count(*) FROM user_reviews WHERE user_id = ? AND status='pending'", user.ID).Scan(&pending); err != nil {
				t.Fatal(err)
			}
			if err := db.SQLDB().QueryRow("SELECT count(*) FROM user_reviews WHERE user_id = ?", user.ID).Scan(&total); err != nil {
				t.Fatal(err)
			}
			t.Logf("decision=%s same_occurrence_after_decision pending=%d total=%d body=%s", decision, pending, total, repeat.Body.String())
			if pending != 0 {
				t.Error("the exact already-decided occurrence was returned to the pending review queue")
			}
		})
	}
}

func TestAuditModularSixthDeduplicatingReviewMustRetainDistinctOccurrence(t *testing.T) {
	s, db, user, session, firstReview, firstSource := fifthMissingCoordinates(t, true)
	second := *firstSource
	second.SourceKey = "sixth-second-occurrence"
	at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
	second.WatchedAt = &at
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &second})
	rec := secondRoundScan(s, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("scan HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	reviews, err := db.GetReviews(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	var persisted int
	if err := db.SQLDB().QueryRow("SELECT count(*) FROM sync_playback_observations WHERE source_key = ?", second.SourceKey).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	retainedInScope := false
	for _, review := range reviews {
		if strings.Contains(review.SourceScope, second.SourceKey) {
			retainedInScope = true
		}
	}
	old, err := db.GetPlaybackObservation(context.Background(), firstReview.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pending_review_rows=%d second_occurrence_rows=%d second_in_scope=%t retained_first=%+v body=%s", len(reviews), persisted, retainedInScope, old, rec.Body.String())
	if persisted == 0 && !retainedInScope {
		t.Error("a distinct dated source occurrence was silently discarded when its review was merged with the first")
	}
	if old == nil || old.SourceKey != firstSource.SourceKey {
		t.Error("first occurrence was not preserved either")
	}
}
