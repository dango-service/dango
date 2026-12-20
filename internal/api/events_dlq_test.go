package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

func TestEventsAndDLQHandlers(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()

	t.Run("GET /api/v1/events empty and with events", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var emptyList []map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &emptyList)
		if len(emptyList) != 0 {
			t.Fatalf("expected empty events list, got %d", len(emptyList))
		}

		// Insert an outbox event
		item := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: "plex-test-ep-1",
			UserID:         user.ID,
			Tracker:        "anilist",
			MediaType:      "anime",
			MediaItemID:    "154587",
			TargetMediaID:  "anilist:154587",
			SeriesTitle:    "Sousou no Frieren",
			SeasonNumber:   1,
			EpisodeNumber:  28,
			Status:         "completed",
			RetryCount:     0,
			MaxRetries:     5,
		}
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatalf("enqueue outbox item: %v", err)
		}
		_ = server.outboxRepo.MarkCompleted(ctx, item.ID)
		if err := db.SaveProgressChange(ctx, item.ID, 27); err != nil {
			t.Fatal(err)
		}

		req = httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var list []map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &list)
		if len(list) != 1 {
			t.Fatalf("expected 1 event, got %d", len(list))
		}
		ev := list[0]
		if ev["series_title"] != "Sousou no Frieren" {
			t.Errorf("expected series_title 'Sousou no Frieren', got %v", ev["series_title"])
		}
		if ev["target_media_id"] != "anilist:154587" {
			t.Errorf("expected namespaced target_media_id 'anilist:154587', got %v", ev["target_media_id"])
		}
		if ev["outcome"] != "SYNCED" {
			t.Errorf("expected outcome 'SYNCED', got %v", ev["outcome"])
		}
		if ev["previous_progress"] != float64(27) {
			t.Errorf("expected previous tracker progress 27, got %v", ev["previous_progress"])
		}

		// Detail GET /api/v1/events/{id}
		req = httptest.NewRequest(http.MethodGet, "/api/v1/events/"+item.ID, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on event detail, got %d: %s", rr.Code, rr.Body.String())
		}

		// Retry POST /api/v1/events/{id}/retry
		req = httptest.NewRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/retry", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 when retrying a completed write, got %d: %s", rr.Code, rr.Body.String())
		}
		reloaded, err := db.GetOutboxItemByID(ctx, item.ID)
		if err != nil || reloaded == nil || reloaded.Status != "completed" {
			t.Errorf("expected confirmed event to remain completed, got %v", reloaded)
		}

		// Delete DELETE /api/v1/events/{id}
		req = httptest.NewRequest(http.MethodDelete, "/api/v1/events/"+item.ID, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on delete, got %d", rr.Code)
		}
		deleted, _ := db.GetOutboxItemByID(ctx, item.ID)
		if deleted == nil || deleted.Status != "deleted" {
			t.Errorf("expected a Deleted timeline record, got %+v", deleted)
		}
		var queued int
		if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE id = ?`, item.ID).Scan(&queued); err != nil || queued != 0 {
			t.Errorf("deleted event remains in worker queue: count=%d err=%v", queued, err)
		}
	})

	t.Run("DLQ list, retry, retry-all, delete", func(t *testing.T) {
		// Enqueue 2 dead items
		dead1 := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: "dlq-key-1",
			UserID:         user.ID,
			Tracker:        "myanimelist",
			MediaType:      "anime",
			MediaItemID:    "One Piece",
			SeriesTitle:    "One Piece",
			SeasonNumber:   1,
			EpisodeNumber:  1084,
			Status:         "pending",
			MaxRetries:     1,
		}
		_ = server.outboxRepo.Enqueue(ctx, dead1)
		_ = server.outboxRepo.MarkFailed(ctx, dead1.ID, fmt.Errorf("429 Too Many Requests"), time.Minute)

		dead2 := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: "dlq-key-2",
			UserID:         user.ID,
			Tracker:        "trakt",
			MediaType:      "show",
			MediaItemID:    "Severance",
			SeriesTitle:    "Severance",
			SeasonNumber:   1,
			EpisodeNumber:  9,
			Status:         "pending",
			MaxRetries:     1,
		}
		_ = server.outboxRepo.Enqueue(ctx, dead2)
		_ = server.outboxRepo.MarkFailed(ctx, dead2.ID, fmt.Errorf("500 Server Error"), time.Minute)

		// GET /api/v1/dlq
		req := httptest.NewRequest(http.MethodGet, "/api/v1/dlq", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var dlqItems []map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &dlqItems)
		if len(dlqItems) != 2 {
			t.Fatalf("expected 2 dlq items, got %d", len(dlqItems))
		}

		// Single retry POST /api/v1/dlq/{id}/retry
		req = httptest.NewRequest(http.MethodPost, "/api/v1/dlq/"+dead1.ID+"/retry", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on dlq retry, got %d", rr.Code)
		}

		// Mark dead1 dead again to test retry-all
		_ = server.outboxRepo.MarkFailed(ctx, dead1.ID, fmt.Errorf("re-dead"), time.Minute)

		// Retry-all POST /api/v1/dlq/retry-all
		req = httptest.NewRequest(http.MethodPost, "/api/v1/dlq/retry-all", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on retry-all, got %d: %s", rr.Code, rr.Body.String())
		}
		var retryAllResp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &retryAllResp)
		if retryAllResp["retried_count"] == 0 {
			t.Errorf("expected > 0 retried_count, got %v", retryAllResp)
		}

		// DELETE /api/v1/dlq/{id}
		req = httptest.NewRequest(http.MethodDelete, "/api/v1/dlq/"+dead2.ID, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on dlq delete, got %d", rr.Code)
		}
	})
}

func TestDismissAllDLQIsScopedAndPreservesHistory(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	other := &model.User{ID: "other-dlq-user", Username: "other_dlq", PasswordHash: "fixture", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	for _, item := range []*model.OutboxItem{
		{ID: "dead-own", IdempotencyKey: "dead-own", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "1", SeriesTitle: "one", Status: "pending", MaxRetries: 1},
		{ID: "dead-other", IdempotencyKey: "dead-other", UserID: other.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "2", SeriesTitle: "two", Status: "pending", MaxRetries: 1},
		{ID: "pending-own", IdempotencyKey: "pending-own", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "3", SeriesTitle: "three", Status: "pending", MaxRetries: 1},
	} {
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		if item.ID != "pending-own" {
			if err := server.outboxRepo.MarkFailed(ctx, item.ID, fmt.Errorf("fixture"), time.Second); err != nil {
				t.Fatal(err)
			}
		}
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/dlq", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("dismiss: %d %s", res.Code, res.Body.String())
	}
	var result struct {
		Count int `json:"dismissed_count"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || result.Count != 1 {
		t.Fatalf("result: %s %v", res.Body.String(), err)
	}
	for id, expected := range map[string]string{"dead-own": "deleted", "dead-other": "dead", "pending-own": "pending"} {
		item, err := db.GetOutboxItemByID(ctx, id)
		if err != nil || item == nil || item.Status != expected {
			t.Fatalf("%s: %+v %v", id, item, err)
		}
	}
	res = httptest.NewRecorder()
	server.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !bytes.Contains(res.Body.Bytes(), []byte(`"dismissed_count":0`)) {
		t.Fatalf("retry: %s", res.Body.String())
	}
}

func TestTimelineOrdersByCreationEvenAfterOldEventChanges(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, event := range []struct {
		id               string
		created, updated time.Time
		completed        bool
	}{
		{"old-deleted", now.Add(-6 * 24 * time.Hour), now, false},
		{"recent", now.Add(-9 * time.Minute), now.Add(-9 * time.Minute), false},
		{"middle-completed", now.Add(-time.Hour), now.Add(-time.Hour), true},
	} {
		item := &model.OutboxItem{ID: event.id, IdempotencyKey: event.id, UserID: user.ID, Tracker: "anilist", MediaType: "anime", MediaItemID: event.id, SeriesTitle: event.id, EpisodeNumber: 1}
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		if event.completed {
			if err := server.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
		}
		for _, table := range []string{"sync_outbox", "sync_timeline"} {
			if _, err := db.SQLDB().ExecContext(ctx, `UPDATE `+table+` SET created_at=?, updated_at=? WHERE id=?`, event.created, event.updated, event.id); err != nil {
				t.Fatal(err)
			}
		}
		if event.id == "old-deleted" {
			if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET status='deleted' WHERE id=?`, event.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, page := range []struct {
		offset int
		want   []string
	}{{0, []string{"recent", "middle-completed"}}, {2, []string{"old-deleted"}}} {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=2&offset=%d", page.offset), nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("page %d: %s", page.offset, rr.Body.String())
		}
		var events []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &events); err != nil {
			t.Fatal(err)
		}
		if len(events) != len(page.want) {
			t.Fatalf("page %d: got %+v", page.offset, events)
		}
		for i, want := range page.want {
			if events[i].ID != want {
				t.Fatalf("page %d: got %+v, want %v", page.offset, events, page.want)
			}
		}
	}
}

func TestTimelineKeepsCompletedEventsAfterQueuePrune(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		item := &model.OutboxItem{
			ID: uuid.NewString(), IdempotencyKey: fmt.Sprintf("reading-%d", i),
			UserID: user.ID, Tracker: "anilist", MediaType: "manga",
			MediaItemID: "anilist:213942", TargetMediaID: "anilist:213942",
			SeriesTitle: "Pintor de mazmorras", SeasonNumber: 1, EpisodeNumber: 29 + i,
		}
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		if err := server.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET updated_at = ? WHERE id = ?`, time.Now().Add(-48*time.Hour), item.ID); err != nil {
			t.Fatal(err)
		}
	}
	if pruned, err := server.outboxRepo.PruneByStatus(ctx, user.ID, "completed", time.Now().Add(-24*time.Hour)); err != nil || pruned != 3 {
		t.Fatalf("prune completed queue: pruned=%d err=%v", pruned, err)
	}
	for _, offset := range []int{0, 2} {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=2&offset=%d", offset), nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("timeline page %d returned %d: %s", offset, rr.Code, rr.Body.String())
		}
		var events []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &events); err != nil {
			t.Fatal(err)
		}
		want := 2
		if offset == 2 {
			want = 1
		}
		if len(events) != want || events[0]["series_title"] != "Pintor de mazmorras" {
			t.Fatalf("timeline page %d: got %v", offset, events)
		}
		if got := rr.Header().Get("X-Timeline-Has-More"); (got == "true") != (offset == 0) {
			t.Fatalf("timeline page %d has-more=%s", offset, got)
		}
	}
}

func TestTimelineReviewUsesCandidateCatalogID(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()
	item := &model.OutboxItem{
		ID:             uuid.NewString(),
		IdempotencyKey: "simkl-review-link-test",
		UserID:         user.ID,
		Tracker:        "simkl",
		MediaType:      "anime",
		MediaItemID:    "tvdb:410378",
		TargetMediaID:  "unmapped",
		SeriesTitle:    "Sasaki to P-chan Season 2",
		SeasonNumber:   2,
		EpisodeNumber:  6,
		Status:         "pending",
		MaxRetries:     5,
	}
	if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatalf("enqueue review outbox item: %v", err)
	}
	if err := server.outboxRepo.MarkForReview(ctx, item.ID, nil); err != nil {
		t.Fatalf("mark outbox item for review: %v", err)
	}
	review := &model.ReviewItem{
		ID:                uuid.NewString(),
		UserID:            user.ID,
		SeriesTitle:       item.SeriesTitle,
		SourceProvider:    "plex",
		SourceID:          item.MediaItemID,
		SourceScope:       `{"idempotency_key":"simkl-review-link-test","media_type":"anime","source_media_item_id":"tvdb:410378"}`,
		Season:            2,
		Episode:           6,
		TargetProvider:    "simkl",
		CandidateTargetID: "2414238",
		CandidateTitle:    item.SeriesTitle,
		Status:            "pending",
	}
	if err := db.CreateReview(ctx, review); err != nil {
		t.Fatalf("create candidate review: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	resp := httptest.NewRecorder()
	server.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET events: status=%d body=%s", resp.Code, resp.Body.String())
	}
	var events []map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &events); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if len(events) != 1 || events[0]["target_media_id"] != "simkl:2414238" {
		t.Fatalf("timeline event should expose the pending SIMKL candidate ID, got %+v", events)
	}
}

func TestReviewHandlers(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()

	// Insert 2 review candidates (siblings: same series & season for MAL and AniList)
	rev1 := &model.ReviewItem{
		ID:                  uuid.NewString(),
		UserID:              user.ID,
		SeriesTitle:         "Dandadan",
		SourceProvider:      "plex",
		SourceID:            "Dandadan (2024)",
		SourceScope:         "s1",
		Season:              1,
		Episode:             6,
		TargetProvider:      "anilist",
		TargetID:            "171018",
		CandidateTargetID:   "171018",
		TargetTitle:         "Dandadan",
		CandidateTitle:      "Dandadan",
		CandidateYear:       2024,
		ProposedSrcRange:    "1-12",
		ProposedTargetRange: "1-12",
		TargetRange:         "1-12",
		Confidence:          0.75,
		Status:              "pending",
	}
	rev2 := &model.ReviewItem{
		ID:                  uuid.NewString(),
		UserID:              user.ID,
		SeriesTitle:         "Dandadan",
		SourceProvider:      "plex",
		SourceID:            "Dandadan (2024)",
		SourceScope:         "s1",
		Season:              1,
		Episode:             6,
		TargetProvider:      "myanimelist",
		TargetID:            "57334",
		CandidateTargetID:   "57334",
		TargetTitle:         "Dandadan",
		CandidateTitle:      "Dandadan",
		CandidateYear:       2024,
		ProposedSrcRange:    "1-12",
		ProposedTargetRange: "1-12",
		TargetRange:         "1-12",
		Confidence:          0.75,
		Status:              "pending",
	}

	if err := db.CreateReview(ctx, rev1); err != nil {
		t.Fatalf("create review 1: %v", err)
	}
	if err := db.CreateReview(ctx, rev2); err != nil {
		t.Fatalf("create review 2: %v", err)
	}

	// 1. GET /api/v1/review
	req := httptest.NewRequest(http.MethodGet, "/api/v1/review", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var revs []model.ReviewItem
	_ = json.Unmarshal(rr.Body.Bytes(), &revs)
	if len(revs) != 2 {
		t.Fatalf("expected 2 pending reviews, got %d", len(revs))
	}

	// 2. Approve with sibling resolution POST /api/v1/review/{id}/approve
	approveBody, _ := json.Marshal(map[string]any{
		"target_range":     "1-12",
		"approve_siblings": true,
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/review/"+rev1.ID+"/approve", bytes.NewReader(approveBody))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Each tracker candidate uses its own catalog ID with the confirmed range.
	remaining, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(remaining) != 0 {
		t.Errorf("expected both tracker reviews to be approved, got %+v (err=%v)", remaining, err)
	}

	// Both approved reviews should create tracker-specific overrides.
	overrides, err := db.GetOverrides(ctx, user.ID)
	if err != nil || len(overrides) != 2 {
		t.Errorf("expected AniList and MAL overrides, got %+v (%v)", overrides, err)
	}

	// 3. Test Reject POST /api/v1/review/{id}/reject
	rev3 := &model.ReviewItem{
		ID:             uuid.NewString(),
		UserID:         user.ID,
		SeriesTitle:    "Bleach Filler",
		SourceProvider: "plex",
		SourceID:       "Bleach",
		TargetProvider: "anilist",
		TargetID:       "99999",
		Status:         "pending",
	}
	_ = db.CreateReview(ctx, rev3)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/review/"+rev3.ID+"/reject", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on reject, got %d", rr.Code)
	}
	remaining, _ = db.GetReviews(ctx, user.ID)
	for _, r := range remaining {
		if r.ID == rev3.ID {
			t.Errorf("rejected review still appears in pending list")
		}
	}

	// 4. Test Approve All POST /api/v1/review/approve-all
	rev4 := &model.ReviewItem{
		ID:             uuid.NewString(),
		UserID:         user.ID,
		SeriesTitle:    "Chainsaw Man",
		SourceProvider: "plex",
		SourceID:       "Chainsaw Man",
		TargetProvider: "anilist",
		TargetID:       "127230",
		Status:         "pending",
	}
	_ = db.CreateReview(ctx, rev4)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/review/approve-all", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on approve-all, got %d", rr.Code)
	}
	var approveAllResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &approveAllResp)
	if approveAllResp["count"] != float64(0) {
		t.Errorf("expected no incomplete reviews approved, got %v", approveAllResp["count"])
	}
}

func TestOverridesHandlers(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()

	// 1. POST /api/v1/overrides with source_ref and target_ref
	body, _ := json.Marshal(map[string]any{
		"source_ref":   "tvdb_show:267440:s4",
		"target_ref":   "anilist:131681",
		"src_range":    "1-28",
		"target_range": "1-28",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/overrides", bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on create override, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO library_entries
		(id, user_id, media_type, title, tvdb_id) VALUES ('override-work', ?, 'anime', 'Example Season', '267440')`, user.ID); err != nil {
		t.Fatal(err)
	}

	// 2. GET /api/v1/overrides
	req = httptest.NewRequest(http.MethodGet, "/api/v1/overrides", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	server.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on get overrides, got %d: %s", rr.Code, rr.Body.String())
	}
	var list []model.OverrideRule
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if len(list) != 1 {
		t.Fatalf("expected 1 override, got %d", len(list))
	}
	ov := list[0]
	if ov.SourceProvider != "tvdb_show" || ov.SourceID != "267440" || ov.SourceScope != "s4" {
		t.Errorf("unexpected source mapping: %+v", ov)
	}
	if ov.SourceTitle != "Example Season" {
		t.Errorf("override source title not resolved from library: %+v", ov)
	}
	if ov.TargetProvider != "anilist" || ov.TargetID != "131681" {
		t.Errorf("unexpected target mapping: %+v", ov)
	}
	if ov.SrcStart != 1 || ov.SrcEnd != 28 {
		t.Errorf("unexpected src range: %d-%d", ov.SrcStart, ov.SrcEnd)
	}

	// 3. DELETE /api/v1/overrides by ID
	delBody, _ := json.Marshal(map[string]any{
		"id": ov.ID,
	})
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/overrides", bytes.NewReader(delBody))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	rr = httptest.NewRecorder()
	server.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on delete override, got %d: %s", rr.Code, rr.Body.String())
	}
	remaining, err := db.GetOverrides(ctx, user.ID)
	if err != nil || len(remaining) != 0 {
		t.Errorf("expected 0 overrides, got %d (%v)", len(remaining), err)
	}
}

func TestArchiveCannotRemoveClaimedReadingEvent(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	item := &model.OutboxItem{ID: uuid.NewString(), IdempotencyKey: "claimed", UserID: user.ID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", EpisodeNumber: 170, Status: "processing"}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/events/"+item.ID, nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	resp := httptest.NewRecorder()
	s.ServeHTTP(resp, req)
	if resp.Code != http.StatusConflict {
		t.Fatalf("archive of claimed event: %d %s", resp.Code, resp.Body.String())
	}
	event, err := db.GetOutboxItemByID(ctx, item.ID)
	if err != nil || event == nil || event.Status != "processing" {
		t.Fatalf("claimed event lost: %+v %v", event, err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatalf("worker could not record the result: %v", err)
	}
}
