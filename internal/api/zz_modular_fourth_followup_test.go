package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func fourthIncompleteScan(t *testing.T, rejectReview bool) (*httptest.ResponseRecorder, []model.ReviewItem, *httptest.ResponseRecorder, string) {
	t.Helper()
	s, db, user, session := setupTestServer(t)
	t.Cleanup(func() { db.Close() })
	secondRoundConnection(t, s, db, user, "fourth-conn")
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &model.PlaybackObservation{SourceKey: "missing-coordinates", MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Missing coordinates fixture", SeasonNumber: 2, WatchedAt: &at, Historical: true}})
	if rejectReview {
		if _, err := db.SQLDB().Exec(`CREATE TRIGGER reject_review BEFORE INSERT ON user_reviews BEGIN SELECT RAISE(ABORT, 'audit review write denied'); END`); err != nil {
			t.Fatal(err)
		}
	}
	scan := secondRoundScan(s, session)
	reviews, err := db.GetReviews(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	approve := httptest.NewRecorder()
	var queuedTracker string
	if !rejectReview && len(reviews) == 1 {
		s.ServeHTTP(approve, authenticatedRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/approve", session, strings.NewReader(`{"target_id":"40","source_range":"1","target_range":"1","target_season":1}`)))
		if err := db.SQLDB().QueryRow("SELECT COALESCE((SELECT tracker FROM sync_outbox LIMIT 1), '<no queued task>')").Scan(&queuedTracker); err != nil {
			t.Fatal(err)
		}
	}
	return scan, reviews, approve, queuedTracker
}

func TestAuditModularFourthIncompleteReviewMustHaveUsableDestination(t *testing.T) {
	scan, reviews, approve, queuedTracker := fourthIncompleteScan(t, false)
	t.Logf("scan_HTTP=%d body=%s reviews=%+v", scan.Code, scan.Body.String(), reviews)
	if len(reviews) != 1 {
		t.Fatalf("reviews=%d", len(reviews))
	}
	t.Logf("candidate_tracker=%q approve_HTTP=%d body=%s queued_tracker=%q", reviews[0].TargetProvider, approve.Code, approve.Body.String(), queuedTracker)
	if reviews[0].TargetProvider == "" {
		t.Error("review has no tracker and cannot describe the pending tracker operation")
	}
	if approve.Code == http.StatusOK && queuedTracker == "" {
		t.Error("approval reported success while enqueueing work without a tracker")
	}
}

func TestAuditModularFourthReviewPersistenceFailureMustNotClaimCreated(t *testing.T) {
	scan, reviews, _, _ := fourthIncompleteScan(t, true)
	t.Logf("scan_HTTP=%d persisted_reviews=%d body=%s", scan.Code, len(reviews), scan.Body.String())
	if scan.Code == http.StatusOK && strings.Contains(scan.Body.String(), `"reviews_created":1`) {
		t.Error("a failed candidate insert must not count as a created review or a completed scan")
	}
}
