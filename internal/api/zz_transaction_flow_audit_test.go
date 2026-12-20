package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAuditTemporalTransactionRollsBackSecondWriteAndRetries(t *testing.T) {
	s, db, _, session, review, source := fifthMissingCoordinates(t, false)
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER reject_temporal_observation BEFORE UPDATE OF watched_at ON sync_playback_observations BEGIN SELECT RAISE(ABORT, 'audit second write denied'); END`); err != nil {
		t.Fatal(err)
	}
	next := *source
	at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
	next.WatchedAt = &at
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &next})
	failed := secondRoundScan(s, session)
	var scope string
	if err := db.SQLDB().QueryRow("SELECT source_scope FROM user_reviews WHERE id = ?", review.ID).Scan(&scope); err != nil {
		t.Fatal(err)
	}
	observation, err := db.GetPlaybackObservation(context.Background(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second_write_HTTP=%d scope_rolled_back=%t obs_date=%v", failed.Code, !strings.Contains(scope, at.Format(time.RFC3339Nano)), observation.WatchedAt)
	if failed.Code == http.StatusOK || strings.Contains(scope, at.Format(time.RFC3339Nano)) || observation.WatchedAt != nil {
		t.Fatal("second-write failure did not atomically roll back enrichment")
	}
	if _, err := db.SQLDB().Exec("DROP TRIGGER reject_temporal_observation"); err != nil {
		t.Fatal(err)
	}
	retried := secondRoundScan(s, session)
	if retried.Code != http.StatusOK {
		t.Fatalf("retry HTTP=%d body=%s", retried.Code, retried.Body.String())
	}
	stored, err := db.GetReviewByID(context.Background(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	observation, err = db.GetPlaybackObservation(context.Background(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "pending" || !strings.Contains(stored.SourceScope, at.Format(time.RFC3339Nano)) || observation.WatchedAt == nil || !observation.WatchedAt.Equal(at) {
		t.Fatalf("retry did not restore a coherent review: %+v %+v", stored, observation)
	}
}

func TestAuditTemporalTransactionRepairsEitherHalfWithoutChangingDecision(t *testing.T) {
	for _, half := range []string{"scope_only", "observation_only"} {
		t.Run(half, func(t *testing.T) {
			s, db, user, session, review, source := fifthMissingCoordinates(t, false)
			ctx := context.Background()
			rejected := httptest.NewRecorder()
			s.ServeHTTP(rejected, authenticatedRequest(http.MethodPost, "/api/v1/review/"+review.ID+"/reject", session, nil))
			if rejected.Code != http.StatusOK {
				t.Fatal(rejected.Body.String())
			}
			at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
			next := *source
			next.WatchedAt = &at
			if half == "scope_only" {
				var scope map[string]any
				if err := json.Unmarshal([]byte(review.SourceScope), &scope); err != nil {
					t.Fatal(err)
				}
				scope["watched_at"] = at.Format(time.RFC3339Nano)
				scope["idempotency_key"] = canonicalScanIdempotencyKey(user.ID, "fifth-conn", "second-source", source.SourceKey, "trakt", &at)
				data, err := json.Marshal(scope)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.SQLDB().Exec("UPDATE user_reviews SET source_scope = ? WHERE id = ?", string(data), review.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := db.SQLDB().Exec("UPDATE sync_playback_observations SET watched_at = ? WHERE event_id = ?", at.Format(time.RFC3339Nano), review.ID); err != nil {
					t.Fatal(err)
				}
			}
			thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &next})
			res := secondRoundScan(s, session)
			if res.Code != http.StatusOK {
				t.Fatalf("HTTP=%d body=%s", res.Code, res.Body.String())
			}
			stored, err := db.GetReviewByID(ctx, review.ID)
			if err != nil {
				t.Fatal(err)
			}
			obs, err := db.GetPlaybackObservation(ctx, review.ID)
			if err != nil {
				t.Fatal(err)
			}
			var count int
			if err := db.SQLDB().QueryRow("SELECT count(*) FROM user_reviews").Scan(&count); err != nil {
				t.Fatal(err)
			}
			t.Logf("partial=%s status=%s reviews=%d obs_date=%v", half, stored.Status, count, obs.WatchedAt)
			if stored.Status != "rejected" || count != 1 || obs.WatchedAt == nil || !obs.WatchedAt.Equal(at) || !strings.Contains(stored.SourceScope, at.Format(time.RFC3339Nano)) {
				t.Error("partial repair lost decision or left inconsistent date evidence")
			}
		})
	}
}

func TestAuditTemporalEnrichmentMustReachAlreadyQueuedPendingTask(t *testing.T) {
	s, db, _, session, review, source := fifthMissingCoordinates(t, false)
	ctx := context.Background()
	item := fifthApprove(t, s, db, session, review)
	next := *source
	at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
	next.WatchedAt = &at
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &next})
	res := secondRoundScan(s, session)
	if res.Code != http.StatusOK {
		t.Fatalf("scan HTTP=%d body=%s", res.Code, res.Body.String())
	}
	reviewObs, err := db.GetPlaybackObservation(ctx, review.ID)
	if err != nil {
		t.Fatal(err)
	}
	taskObs, err := db.GetPlaybackObservation(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := db.GetOutboxItemByID(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("task_status=%s snapshot_exists=%t review_date=%v task_date=%v", stored.Status, snapshot != nil, reviewObs.WatchedAt, taskObs.WatchedAt)
	if taskObs.WatchedAt == nil || !taskObs.WatchedAt.Equal(at) {
		t.Error("known source date was repaired on the approved review but not propagated to its unprocessed task")
	}
}

func TestAuditTemporalTransactionRepairMustPreserveHistoricalWhenObservationMissing(t *testing.T) {
	s, db, user, session, review, source := fifthMissingCoordinates(t, false)
	at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
	var scope map[string]any
	if err := json.Unmarshal([]byte(review.SourceScope), &scope); err != nil {
		t.Fatal(err)
	}
	scope["watched_at"] = at.Format(time.RFC3339Nano)
	scope["idempotency_key"] = canonicalScanIdempotencyKey(user.ID, "fifth-conn", "second-source", source.SourceKey, "trakt", &at)
	data, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec("UPDATE user_reviews SET source_scope = ? WHERE id = ?", string(data), review.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec("DELETE FROM sync_playback_observations WHERE event_id = ?", review.ID); err != nil {
		t.Fatal(err)
	}
	next := *source
	next.WatchedAt = &at
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &next})
	res := secondRoundScan(s, session)
	if res.Code != http.StatusOK {
		t.Fatalf("repair HTTP=%d body=%s", res.Code, res.Body.String())
	}
	obs, err := db.GetPlaybackObservation(context.Background(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if obs == nil {
		t.Fatal("observation not reconstructed")
	}
	t.Logf("source_historical=%t scope_historical=%v repaired_historical=%t repaired_date=%v", source.Historical, scope["historical"], obs.Historical, obs.WatchedAt)
	if obs.Historical != source.Historical {
		t.Error("repair recreated a historical observation as a live occurrence")
	}
}
