package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
)

func TestAuditClosureDatePropagationMustRespectProcessingAndFrozenWork(t *testing.T) {
	for _, state := range []string{"processing", "pending_with_snapshot", "completed"} {
		t.Run(state, func(t *testing.T) {
			s, db, _, session, review, source := fifthMissingCoordinates(t, false)
			ctx := context.Background()
			item := fifthApprove(t, s, db, session, review)
			switch state {
			case "processing":
				if _, err := db.SQLDB().Exec("UPDATE sync_outbox SET status = 'processing' WHERE id = ?", item.ID); err != nil {
					t.Fatal(err)
				}
			case "pending_with_snapshot":
				if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: database.TrackerState{Exists: true, Progress: 4}, After: database.TrackerState{Exists: true, Progress: 5}}); err != nil {
					t.Fatal(err)
				}
			case "completed":
				if err := s.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
					t.Fatal(err)
				}
			}
			next := *source
			at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
			next.WatchedAt = &at
			thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &next})
			rec := secondRoundScan(s, session)
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
			}
			obs, err := db.GetPlaybackObservation(ctx, item.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := db.GetOutboxItemByID(ctx, item.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("case=%s task_status=%s task_date=%v", state, stored.Status, obs.WatchedAt)
			if obs.WatchedAt != nil {
				t.Error("source enrichment mutated evidence belonging to processing, completed or snapshot-frozen work")
			}
			if state == "pending_with_snapshot" {
				snap, err := db.GetUndoSnapshot(ctx, item.ID)
				if err != nil {
					t.Fatal(err)
				}
				if snap.Before.Progress != 4 || snap.After.Progress != 5 || snap.TargetMediaID != item.TargetMediaID {
					t.Error("immutable snapshot changed")
				}
			}
		})
	}
}

func TestAuditClosureExactMatchMustPropagatePendingTaskRepairFailure(t *testing.T) {
	s, db, _, session, review, source := fifthMissingCoordinates(t, true)
	item := fifthApprove(t, s, db, session, review)
	if _, err := db.SQLDB().Exec("UPDATE sync_playback_observations SET watched_at = NULL WHERE event_id = ?", item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER reject_pending_repair BEFORE UPDATE OF watched_at ON sync_playback_observations WHEN NEW.event_id != '` + review.ID + `' BEGIN SELECT RAISE(ABORT, 'audit pending repair denied'); END`); err != nil {
		t.Fatal(err)
	}
	rec := secondRoundScan(s, session)
	obs, err := db.GetPlaybackObservation(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("exact_review_match_HTTP=%d pending_task_date=%v body=%s", rec.Code, obs.WatchedAt, rec.Body.String())
	if rec.Code == http.StatusOK {
		t.Error("exact-match branch swallowed the rejected repair of a pending task and reported completion")
	}
	if _, err := db.SQLDB().Exec("DROP TRIGGER reject_pending_repair"); err != nil {
		t.Fatal(err)
	}
	retry := secondRoundScan(s, session)
	obs, err = db.GetPlaybackObservation(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retry.Code != http.StatusOK || obs == nil || obs.WatchedAt == nil || !obs.WatchedAt.Equal(*source.WatchedAt) {
		t.Errorf("repair did not recover after failure removal: HTTP=%d observation=%+v", retry.Code, obs)
	}
}

func TestAuditClosureExactMatchMustRepairMissingPendingObservation(t *testing.T) {
	s, db, _, session, review, source := fifthMissingCoordinates(t, true)
	item := fifthApprove(t, s, db, session, review)
	if _, err := db.SQLDB().Exec("DELETE FROM sync_playback_observations WHERE event_id = ?", item.ID); err != nil {
		t.Fatal(err)
	}
	rec := secondRoundScan(s, session)
	obs, err := db.GetPlaybackObservation(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("exact_review_match_HTTP=%d restored_pending_observation=%+v", rec.Code, obs)
	if rec.Code != http.StatusOK || obs == nil || obs.WatchedAt == nil || !obs.WatchedAt.Equal(*source.WatchedAt) || obs.SourceKey != source.SourceKey || obs.Historical != source.Historical {
		t.Error("exact-match repair did not reconstruct pending evidence with the original source key, date and historical flag")
	}
}
