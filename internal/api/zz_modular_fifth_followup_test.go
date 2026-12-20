package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func fifthMissingCoordinates(t *testing.T, dated bool) (*Server, *database.DB, *model.User, string, model.ReviewItem, *model.PlaybackObservation) {
	t.Helper()
	s, db, user, session := setupTestServer(t)
	t.Cleanup(func() { db.Close() })
	secondRoundConnection(t, s, db, user, "fifth-conn")
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	obs := &model.PlaybackObservation{SourceKey: "fifth-source-occurrence", MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Fifth source fixture", SeasonNumber: 2, Historical: true}
	if dated {
		obs.WatchedAt = &at
	}
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: obs})
	rec := secondRoundScan(s, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("scan HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	reviews, err := db.GetReviews(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reviews) != 1 {
		t.Fatalf("reviews=%d", len(reviews))
	}
	return s, db, user, session, reviews[0], obs
}

func fifthApprove(t *testing.T, s *Server, db *database.DB, session string, review model.ReviewItem) *model.OutboxItem {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+review.ID+"/approve", session, strings.NewReader(`{"target_id":"40","source_range":"5","target_range":"17","target_season":1}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("approve HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	var id string
	if err := db.SQLDB().QueryRow("SELECT id FROM sync_outbox LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	item, err := db.GetOutboxItemByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if item == nil {
		t.Fatal("missing queued item")
	}
	return item
}

func TestAuditModularFifthApprovalMustKeepSourceAndResolveAcceptedTarget(t *testing.T) {
	s, db, user, session, review, _ := fifthMissingCoordinates(t, true)
	item := fifthApprove(t, s, db, session, review)
	rule, err := db.FindOverrideForItem(context.Background(), user.ID, "tvdb:100", "Fifth source fixture", "trakt", "anime", 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("accepted=S2E5->S1E17 queued=S%dE%d queued_media=%s review_source_provider=%s review_source_id=%s override_found=%t", item.SeasonNumber, item.EpisodeNumber, item.MediaItemID, review.SourceProvider, review.SourceID, rule != nil)
	if item.SeasonNumber != 2 || item.EpisodeNumber != 5 {
		t.Error("source queue coordinates were replaced by a mixture of target season and source episode")
	}
	if rule == nil {
		t.Error("accepted correspondence is not discoverable by the actual source-identity lookup")
	}
	if rule != nil {
		probe := *item
		database.ApplyOverride(&probe, rule)
		if probe.SeasonNumber != 1 || probe.EpisodeNumber != 17 {
			t.Errorf("accepted target resolved as S%dE%d instead of S1E17", probe.SeasonNumber, probe.EpisodeNumber)
		}
	}
}

func TestAuditModularFifthApprovalMustPreserveObservationIdentityAndUnknownDate(t *testing.T) {
	for _, dated := range []bool{true, false} {
		t.Run(map[bool]string{true: "known", false: "unknown"}[dated], func(t *testing.T) {
			s, db, _, session, review, source := fifthMissingCoordinates(t, dated)
			item := fifthApprove(t, s, db, session, review)
			restored, err := db.GetPlaybackObservation(context.Background(), item.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("dated=%t source_key=%s source_date=%v restored=%+v", dated, source.SourceKey, source.WatchedAt, restored)
			if restored == nil {
				t.Error("unknown-date observation must remain an explicit persisted occurrence after approval")
				return
			}
			if restored.SourceKey != source.SourceKey {
				t.Error("source occurrence identity was replaced with the media catalog identity")
			}
			if dated && (restored.WatchedAt == nil || !restored.WatchedAt.Equal(*source.WatchedAt)) {
				t.Error("known watched date lost")
			}
			if !dated && restored.WatchedAt != nil {
				t.Error("unknown watched date fabricated")
			}
		})
	}
}

func TestAuditModularFifthRepeatedIncompleteScanMustReuseReview(t *testing.T) {
	s, db, user, session, _, _ := fifthMissingCoordinates(t, true)
	second := secondRoundScan(s, session)
	if second.Code != http.StatusOK {
		t.Fatalf("HTTP=%d body=%s", second.Code, second.Body.String())
	}
	reviews, err := db.GetReviews(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("same_observation_twice persisted_reviews=%d second_response=%s", len(reviews), second.Body.String())
	if len(reviews) != 1 {
		t.Error("repeated scan duplicated a pending review for the same scoped occurrence")
	}
}
