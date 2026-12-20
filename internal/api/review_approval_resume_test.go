package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

func TestReviewApprovalResumesOriginalEpisodeSevenTasks(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	for _, target := range []struct{ tracker, provider, id string }{
		{"myanimelist", "mal", "62922"},
		{"anilist", "anilist", "202250"},
	} {
		key := "episode-seven-" + target.provider
		item := &model.OutboxItem{
			ID: uuid.NewString(), IdempotencyKey: key, UserID: user.ID,
			Tracker: target.tracker, MediaType: "anime", MediaItemID: "tvdb:470347",
			TargetMediaID: "unmapped", SeriesTitle: "Kashita Maryoku wa Revo Barai",
			SeasonNumber: 1, EpisodeNumber: 7, Status: "review", MaxRetries: 5,
		}
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		scope, _ := json.Marshal(map[string]any{
			"media_type": "anime", "source_media_item_id": "tvdb:470347",
			"idempotency_key": key, "source_season": 1, "manual_episode_mapping": true,
		})
		review := &model.ReviewItem{
			ID: uuid.NewString(), UserID: user.ID, SeriesTitle: item.SeriesTitle,
			SourceProvider: "tvdb", SourceID: "470347", SourceScope: string(scope),
			Season: 1, Episode: 7, TargetProvider: target.provider,
			TargetID: target.id, CandidateTargetID: target.id,
			ProposedSrcRange: "7", Status: "pending",
		}
		if err := db.CreateReview(ctx, review); err != nil {
			t.Fatal(err)
		}
	}

	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 2 {
		t.Fatalf("expected two tracker reviews, got %+v: %v", reviews, err)
	}
	body, _ := json.Marshal(map[string]any{
		"target_id": reviews[0].CandidateTargetID, "source_range": "7",
		"target_range": "7", "approve_siblings": true,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/approve", bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("approval failed: %d %s", response.Code, response.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["approved_count"] != float64(2) || result["status"] != "ok" {
		t.Fatalf("expected both catalog mappings to be approved: %+v", result)
	}
	reviews, err = db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 0 {
		t.Fatalf("approved reviews remain pending: %+v: %v", reviews, err)
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("expected two original tasks, got %+v: %v", events, err)
	}
	for _, event := range events {
		if event.Status != "pending" || event.EpisodeNumber != 7 || event.TargetMediaID == "unmapped" {
			t.Fatalf("approved task was left in Review: %+v", event)
		}
	}
}
