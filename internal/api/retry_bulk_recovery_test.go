package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestRetryMustNotReplaceCatalogOnTitleCollision(t *testing.T) {
	for _, test := range []struct{ name, source, target, wantTarget string }{
		{"different_source_unresolved_target", "tvdb:200", "", ""},
		{"different_source_known_target_control", "tvdb:200", "trakt:41", "trakt:41"},
		{"same_source_identity_control", "tvdb:100", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			if test.source == "tvdb:200" {
				if err := db.CreateOverride(ctx, &model.OverrideRule{UserID: user.ID, SourceProvider: "tvdb", SourceID: "200",
					SourceScope: `{"media_type":"anime","source_season":1}`, TargetProvider: "trakt", TargetID: "41", SrcStart: 1, SrcEnd: 12, TargetRange: "1-12"}); err != nil {
					t.Fatal(err)
				}
			}
			for _, row := range []struct{ table, id, source, target, status string }{
				{"sync_timeline", "prior", "tvdb:100", "trakt:40", "completed"},
				{"sync_outbox", "selected", test.source, test.target, "dead"},
			} {
				_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO `+row.table+` (id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,year,season_number,episode_number,status)
					VALUES (?,?,?,'trakt','anime',?,?,'Shared title',2026,1,6,?)`, row.id, "key-"+row.id, user.ID, row.source, row.target, row.status)
				if err != nil {
					t.Fatal(err)
				}
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/dlq/selected/retry", session, nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("HTTP=%d %s", rr.Code, rr.Body.String())
			}
			item, err := db.GetOutboxItemByID(ctx, "selected")
			if err != nil || item == nil {
				t.Fatalf("item=%+v err=%v", item, err)
			}
			t.Logf("HTTP=%d source=%s -> %s target=%q -> %q status=%s", rr.Code, test.source, item.MediaItemID, test.target, item.TargetMediaID, item.Status)
			if item.MediaItemID != test.source || item.TargetMediaID != test.wantTarget {
				t.Fatal("retry replaced catalog identity solely because another completed work shares title/year/coordinates")
			}
		})
	}
}

func TestBulkApprovalMustExposePersistenceAndQueueFailures(t *testing.T) {
	for _, stage := range []string{"no_failure_control", "mark_review", "insert_override", "enqueue_task"} {
		t.Run(stage, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			review := &model.ReviewItem{ID: "candidate", UserID: user.ID, SeriesTitle: "Audit anime", SourceProvider: "tvdb", SourceID: "100",
				SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:100","idempotency_key":"audit-approval"}`, Season: 1, Episode: 1,
				TargetProvider: "anilist", TargetID: "1", CandidateTargetID: "1", ProposedSrcRange: "1", ProposedTargetRange: "1", TargetRange: "1"}
			if err := db.CreateReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			triggers := map[string]string{
				"mark_review":     `CREATE TRIGGER audit_denied BEFORE UPDATE ON user_reviews WHEN NEW.status='approved' BEGIN SELECT RAISE(ABORT,'audit approval denied'); END`,
				"insert_override": `CREATE TRIGGER audit_denied BEFORE INSERT ON user_overrides BEGIN SELECT RAISE(ABORT,'audit override denied'); END`,
				"enqueue_task":    `CREATE TRIGGER audit_denied BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'audit queue denied'); END`,
			}
			if trigger := triggers[stage]; trigger != "" {
				if _, err := db.SQLDB().ExecContext(ctx, trigger); err != nil {
					t.Fatal(err)
				}
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/review/approve-all", session, nil))
			var body struct {
				Status string   `json:"status"`
				Count  int      `json:"count"`
				Errors []string `json:"requeue_errors"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			stored, err := db.GetReviewByID(ctx, review.ID)
			if err != nil {
				t.Fatal(err)
			}
			var queued int
			if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox`).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			t.Logf("HTTP=%d response=%s stored_status=%s queued=%d", rr.Code, rr.Body.String(), stored.Status, queued)
			if stage == "no_failure_control" {
				if rr.Code != 200 || body.Count != 1 || stored.Status != "approved" || queued != 1 {
					t.Fatal("healthy bulk approval failed")
				}
				return
			}
			if stage == "enqueue_task" {
				if _, err := db.SQLDB().ExecContext(ctx, `DROP TRIGGER audit_denied`); err != nil {
					t.Fatal(err)
				}
				retry := httptest.NewRecorder()
				s.ServeHTTP(retry, authenticatedRequest(http.MethodPost, "/api/v1/review/approve-all", session, nil))
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox`).Scan(&queued); err != nil {
					t.Fatal(err)
				}
				if queued != 1 {
					t.Fatalf("recovered approval queued=%d, want 1", queued)
				}
				t.Logf("second_approve_all_HTTP=%d response=%s queued_after_recovery=%d", retry.Code, retry.Body.String(), queued)
			}
			if rr.Code < 400 && body.Status == "ok" {
				t.Fatal("bulk approval reports success despite a database failure or missing queued work")
			}
		})
	}
}
