package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestStageAExactMatchReconcileFailureMatrixAndIdempotentRetry(t *testing.T) {
	scenarios := []struct {
		name      string
		setupSQL  func(reviewID, taskID string) string
		trigger   string
		dropSQL   string
	}{
		{
			name: "reject_task_observation_update",
			setupSQL: func(_, taskID string) string {
				return "UPDATE sync_playback_observations SET watched_at = NULL WHERE event_id = '" + taskID + "'"
			},
			trigger: `CREATE TRIGGER deny_task_obs_update BEFORE UPDATE OF watched_at ON sync_playback_observations WHEN NEW.event_id != NEW.source_key BEGIN SELECT RAISE(ABORT, 'deny task obs update'); END`,
			dropSQL: `DROP TRIGGER deny_task_obs_update`,
		},
		{
			name: "reject_task_observation_insert",
			setupSQL: func(_, taskID string) string {
				return "DELETE FROM sync_playback_observations WHERE event_id = '" + taskID + "'"
			},
			trigger: `CREATE TRIGGER deny_task_obs_insert BEFORE INSERT ON sync_playback_observations BEGIN SELECT RAISE(ABORT, 'deny task obs insert'); END`,
			dropSQL: `DROP TRIGGER deny_task_obs_insert`,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			s, db, _, session, review, source := fifthMissingCoordinates(t, true)
			item := fifthApprove(t, s, db, session, review)
			if sc.name == "reject_task_observation_update" {
				sc.trigger = `CREATE TRIGGER deny_task_obs_update BEFORE UPDATE OF watched_at ON sync_playback_observations WHEN NEW.event_id = '` + item.ID + `' BEGIN SELECT RAISE(ABORT, 'deny task obs update'); END`
			} else {
				sc.trigger = `CREATE TRIGGER deny_task_obs_insert BEFORE INSERT ON sync_playback_observations WHEN NEW.event_id = '` + item.ID + `' BEGIN SELECT RAISE(ABORT, 'deny task obs insert'); END`
			}
			if _, err := db.SQLDB().Exec(sc.setupSQL(review.ID, item.ID)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQLDB().Exec(sc.trigger); err != nil {
				t.Fatal(err)
			}

			failed := secondRoundScan(s, session)
			if failed.Code != http.StatusInternalServerError {
				t.Fatalf("expected HTTP 500 on rejected write, got %d body=%s", failed.Code, failed.Body.String())
			}

			if _, err := db.SQLDB().Exec(sc.dropSQL); err != nil {
				t.Fatal(err)
			}
			retry := secondRoundScan(s, session)
			if retry.Code != http.StatusOK {
				t.Fatalf("retry HTTP=%d body=%s", retry.Code, retry.Body.String())
			}
			obs, err := db.GetPlaybackObservation(context.Background(), item.ID)
			if err != nil || obs == nil || obs.WatchedAt == nil || !obs.WatchedAt.Equal(*source.WatchedAt) || obs.Historical != source.Historical {
				t.Fatalf("retry did not restore valid observation: %+v err=%v", obs, err)
			}

			// Idempotent repeat scan after repair must create 0 new reviews/tasks.
			repeat := secondRoundScan(s, session)
			if repeat.Code != http.StatusOK || !strings.Contains(repeat.Body.String(), `"reviews_created":0`) {
				t.Fatalf("idempotent repeat scan failed: %d body=%s", repeat.Code, repeat.Body.String())
			}
		})
	}
}
