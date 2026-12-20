package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func TestPublicRetryKeepsDistinctEvents(t *testing.T) {
	for _, endpoint := range []string{"events", "dlq"} {
		for _, scenario := range []string{"different_dates", "different_catalog"} {
			t.Run(endpoint+"/"+scenario, func(t *testing.T) {
				s, db, user, session := setupTestServer(t)
				defer db.Close()
				ctx := context.Background()
				at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
				for i, id := range []string{"selected", "other"} {
					item := &model.OutboxItem{ID: id, IdempotencyKey: "key-" + id, UserID: user.ID, Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:100", TargetMediaID: "trakt:40", SeriesTitle: "Shared title", SeasonNumber: 1, EpisodeNumber: 1}
					date := at
					if i == 1 {
						if scenario == "different_dates" {
							date = at.Add(24 * time.Hour)
						} else {
							item.MediaItemID = "tvdb:200"
							item.TargetMediaID = "trakt:41"
						}
					}
					if err := db.SavePlaybackObservation(ctx, id, &model.PlaybackObservation{SourceKey: "source-" + id, WatchedAt: &date, Historical: true}); err != nil {
						t.Fatal(err)
					}
					if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
						t.Fatal(err)
					}
					if err := s.outboxRepo.MarkDead(ctx, id, errors.New("simulated failure")); err != nil {
						t.Fatal(err)
					}
				}
				rr := httptest.NewRecorder()
				s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/"+endpoint+"/selected/retry", session, nil))
				if rr.Code != http.StatusOK {
					t.Fatalf("HTTP=%d %s", rr.Code, rr.Body.String())
				}
				var selected, other string
				var timeline int
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id='selected'`).Scan(&selected); err != nil {
					t.Fatal(err)
				}
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id='other'`).Scan(&other); err != nil {
					t.Fatal(err)
				}
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_timeline WHERE id='other'`).Scan(&timeline); err != nil {
					t.Fatal(err)
				}
				t.Logf("HTTP=%d selected=%s other=%s other_timeline_rows=%d", rr.Code, selected, other, timeline)
				if selected != "pending" || other != "dead" || timeline != 1 {
					t.Fatal("public retry changed the distinct event")
				}
			})
		}
	}
}
