package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

func TestActivityScopeOnlyTimelineCanSelectOtherProfiles(t *testing.T) {
	s, db, admin, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	other := &model.User{ID: "scope-other", Username: "scope_other", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []*model.User{admin, other} {
		item := &model.OutboxItem{ID: "dead-" + owner.ID, IdempotencyKey: "dead-" + owner.ID, UserID: owner.ID,
			Tracker: "anilist", MediaType: "anime", MediaItemID: "anilist:1", SeriesTitle: "Scope test", SeasonNumber: 1, EpisodeNumber: 1}
		if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		if err := s.outboxRepo.MarkDead(ctx, item.ID, errors.New("test failure")); err != nil {
			t.Fatal(err)
		}
		review := &model.ReviewItem{ID: "review-" + owner.ID, UserID: owner.ID, SeriesTitle: "Scope review", SourceProvider: "tvdb", SourceID: "100",
			SourceScope: `{"media_type":"anime"}`, Season: 1, Episode: 1, TargetProvider: "anilist", TargetID: "1", CandidateTargetID: "1", ProposedSrcRange: "1", ProposedTargetRange: "1", TargetRange: "1"}
		if err := db.CreateReview(ctx, review); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateOverride(ctx, &model.OverrideRule{ID: "override-" + owner.ID, UserID: owner.ID, SourceProvider: "tvdb", SourceID: "200",
			TargetProvider: "anilist", TargetID: "2", SrcStart: 1, SrcEnd: 1, TargetRange: "1"}); err != nil {
			t.Fatal(err)
		}
	}
	request := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, authenticatedRequest(method, path, session, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: HTTP %d %s", method, path, rr.Code, rr.Body.String())
		}
		return rr
	}
	for _, endpoint := range []string{"review", "dlq", "overrides"} {
		for _, scope := range []string{"", "?user=all", "?user=" + other.ID} {
			var rows []struct {
				UserID string `json:"user_id"`
			}
			if err := json.Unmarshal(request(http.MethodGet, "/api/v1/"+endpoint+scope).Body.Bytes(), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].UserID != admin.ID {
				t.Fatalf("%s%s escaped current user: %+v", endpoint, scope, rows)
			}
		}
	}
	for _, action := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/dlq/dead-" + other.ID + "/retry", ""},
		{http.MethodDelete, "/api/v1/dlq/dead-" + other.ID, ""},
		{http.MethodDelete, "/api/v1/overrides", `{"id":"override-` + other.ID + `"}`},
	} {
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, authenticatedRequest(action.method, action.path, session, bytes.NewBufferString(action.body)))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s %s crossed profile: %d %s", action.method, action.path, rr.Code, rr.Body.String())
		}
	}
	memberToken := "scope-member-token"
	if err := db.CreateSession(ctx, &model.UserSession{TokenHash: auth.HashToken(memberToken), UserID: other.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"dlq", "overrides"} {
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, authenticatedRequest(http.MethodGet, "/api/v1/"+endpoint, memberToken, nil))
		var rows []struct {
			UserID string `json:"user_id"`
		}
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].UserID != other.ID {
			t.Fatalf("member %s scope: %d %s", endpoint, rr.Code, rr.Body.String())
		}
	}
	var events []struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(request(http.MethodGet, "/api/v1/events?user="+other.ID).Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("admin timeline selection lost other user's activity")
	}
	for _, event := range events {
		if event.UserID != other.ID {
			t.Fatalf("timeline ignored selected user: %+v", events)
		}
	}
	request(http.MethodPost, "/api/v1/dlq/retry-all?user="+other.ID)
	request(http.MethodPost, "/api/v1/review/approve-all?user=all")
	var ownStatus, otherStatus, ownReview, otherReview string
	for _, query := range []struct {
		sql, id string
		dst     *string
	}{
		{`SELECT status FROM sync_outbox WHERE id=?`, "dead-" + admin.ID, &ownStatus},
		{`SELECT status FROM sync_outbox WHERE id=?`, "dead-" + other.ID, &otherStatus},
		{`SELECT status FROM user_reviews WHERE id=?`, "review-" + admin.ID, &ownReview},
		{`SELECT status FROM user_reviews WHERE id=?`, "review-" + other.ID, &otherReview},
	} {
		if err := db.SQLDB().QueryRowContext(ctx, query.sql, query.id).Scan(query.dst); err != nil {
			t.Fatal(err)
		}
	}
	if ownStatus != "pending" || otherStatus != "dead" || ownReview != "approved" || otherReview != "pending" {
		t.Fatalf("bulk actions crossed users: own=%s other=%s ownReview=%s otherReview=%s", ownStatus, otherStatus, ownReview, otherReview)
	}
	s.logBuf = NewLogBuffer(1000)
	s.logBuf.Add("INFO", "POLL", "current-user activity")
	s.logBuf.Add("INFO", "OUTBOX", "other-user activity")
	var logs []LogEntry
	if err := json.Unmarshal(request(http.MethodGet, "/api/v1/logs?user="+other.ID).Body.Bytes(), &logs); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("logs must stay global: %+v", logs)
	}
}
