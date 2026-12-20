package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// Approving one tracker review with a widened range must also approve sibling
// reviews that were proposed the same single source episode.
func TestApproveSiblingsAcceptsWidenedRangeForSameProposal(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for _, target := range []struct{ tracker, provider string }{{"anilist", "anilist"}, {"myanimelist", "mal"}} {
		key := "widened-" + target.provider
		item := &model.OutboxItem{
			ID: uuid.NewString(), IdempotencyKey: key, UserID: user.ID, Tracker: target.tracker,
			MediaType: "anime", MediaItemID: "tvdb:99887744", TargetMediaID: "unmapped",
			SeriesTitle: "Widened Range Audit", SeasonNumber: 1, EpisodeNumber: 2, Status: "review", MaxRetries: 5,
		}
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		scope, _ := json.Marshal(map[string]any{"media_type": "anime", "source_media_item_id": "tvdb:99887744",
			"idempotency_key": key, "source_season": 1, "manual_episode_mapping": true})
		if err := db.CreateReview(ctx, &model.ReviewItem{
			ID: uuid.NewString(), UserID: user.ID, SeriesTitle: item.SeriesTitle, SourceProvider: "tvdb",
			SourceID: "99887744", SourceScope: string(scope), Season: 1, Episode: 2,
			TargetProvider: target.provider, TargetID: "51", CandidateTargetID: "51",
			ProposedSrcRange: "2", Status: "pending",
		}); err != nil {
			t.Fatal(err)
		}
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 2 {
		t.Fatalf("expected two sibling reviews, got %+v: %v", reviews, err)
	}
	body, _ := json.Marshal(map[string]any{"target_id": "51", "source_range": "1-3", "target_range": "1-3", "approve_siblings": true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/approve", bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("approval failed: %d %s", rec.Code, rec.Body.String())
	}
	var result map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &result)
	if result["approved_count"] != float64(2) || result["status"] != "ok" {
		t.Fatalf("sibling with the same proposal was skipped: %+v", result)
	}
	if remaining, _ := db.GetReviews(ctx, user.ID); len(remaining) != 0 {
		t.Fatalf("reviews remain pending: %+v", remaining)
	}

	// Overriding the candidate target_id away from CandidateTargetID on one
	// tracker must skip the cross-tracker sibling instead of auto-approving it.
	for _, target := range []struct{ tracker, provider string }{{"anilist", "anilist"}, {"myanimelist", "mal"}} {
		key := "changed-target-" + target.provider
		item := &model.OutboxItem{
			ID: uuid.NewString(), IdempotencyKey: key, UserID: user.ID, Tracker: target.tracker,
			MediaType: "anime", MediaItemID: "tvdb:99887745", TargetMediaID: "unmapped",
			SeriesTitle: "Changed Target Audit", SeasonNumber: 1, EpisodeNumber: 2, Status: "review", MaxRetries: 5,
		}
		if err := server.outboxRepo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		scope, _ := json.Marshal(map[string]any{"media_type": "anime", "source_media_item_id": "tvdb:99887745",
			"idempotency_key": key, "source_season": 1, "manual_episode_mapping": true})
		if err := db.CreateReview(ctx, &model.ReviewItem{
			ID: uuid.NewString(), UserID: user.ID, SeriesTitle: item.SeriesTitle, SourceProvider: "tvdb",
			SourceID: "99887745", SourceScope: string(scope), Season: 1, Episode: 2,
			TargetProvider: target.provider, TargetID: "51", CandidateTargetID: "51",
			ProposedSrcRange: "2", Status: "pending",
		}); err != nil {
			t.Fatal(err)
		}
	}
	changedRevs, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(changedRevs) != 2 {
		t.Fatalf("expected two sibling reviews for target override test, got %+v: %v", changedRevs, err)
	}
	overrideBody, _ := json.Marshal(map[string]any{"target_id": "99", "source_range": "1-3", "target_range": "1-3", "approve_siblings": true})
	overrideReq := httptest.NewRequest(http.MethodPost, "/api/v1/review/"+changedRevs[0].ID+"/approve", bytes.NewReader(overrideBody))
	overrideReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	overrideRec := httptest.NewRecorder()
	server.ServeHTTP(overrideRec, overrideReq)
	if overrideRec.Code != http.StatusOK {
		t.Fatalf("override approval failed: %d %s", overrideRec.Code, overrideRec.Body.String())
	}
	var overrideResult map[string]any
	_ = json.Unmarshal(overrideRec.Body.Bytes(), &overrideResult)
	if overrideResult["approved_count"] != float64(1) || overrideResult["skipped_siblings"] != float64(1) || overrideResult["status"] != "partial" {
		t.Fatalf("changing target_id did not skip cross-tracker sibling: %+v", overrideResult)
	}
}

// A local rating part has no catalog identity Simkl or Trakt can resolve, so
// rating it must not enqueue tasks that can only fail into the DLQ.
func TestLocalRatingPartDoesNotQueueUnresolvableSimklOrTrakt(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	score := 7.0
	part, err := db.CreateLocalRatingPart(ctx, user.ID, "Audit Part", "anime", &score)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveRatingGroup(ctx, user.ID, model.RatingGroup{Tracker: "anilist", MediaType: "anime", TargetID: "anilist:6547",
		Title: "Group", Members: []model.RatingGroupMember{{LibraryID: part.ID, Weight: 1}}}); err != nil {
		t.Fatal(err)
	}
	for _, trk := range []*model.TrackerAuth{
		{ID: "a", UserID: user.ID, Tracker: "anilist", AccessToken: "t", IsEnabled: true, SyncAnime: true},
		{ID: "s", UserID: user.ID, Tracker: "simkl", AccessToken: "t", ClientID: "cid", IsEnabled: true, SyncAnime: true},
		{ID: "k", UserID: user.ID, Tracker: "trakt", AccessToken: "t", ClientID: "cid", IsEnabled: true, SyncAnime: true},
	} {
		if err := db.UpsertTrackerAuth(ctx, trk); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, authenticatedRequest(http.MethodPut, "/api/v1/library/"+part.ID, session, strings.NewReader(`{"score":8}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT score failed: %d %s", rec.Code, rec.Body.String())
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Tracker == "simkl" || ev.Tracker == "trakt" {
			t.Fatalf("unresolvable %s rating was queued: %+v (response %s)", ev.Tracker, ev, rec.Body.String())
		}
	}
}

type countingBody struct {
	r    io.Reader
	read int
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += n
	return n, err
}
func (b *countingBody) Close() error { return nil }

// Early rejections must still consume the request body; otherwise closing the
// connection with unread bytes resets it and the client loses the 403.
func TestEarlyRejectionDrainsRequestBody(t *testing.T) {
	server, db, _, _ := setupTestServer(t)
	defer db.Close()
	payload := `{"enabled":true}`
	body := &countingBody{r: strings.NewReader(payload)}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/dry-run", nil)
	req.Body = body
	req.ContentLength = int64(len(payload))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("unexpected status %d", rec.Code)
	}
	if body.read != len(payload) {
		t.Fatalf("request body left unread: %d of %d bytes", body.read, len(payload))
	}
}

func TestIntegrationsOmitsPlexWebhookSecretUntilConnected(t *testing.T) {
	server, db, _, session := setupTestServer(t)
	defer server.Close()
	defer db.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/integrations", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/integrations = %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode integrations JSON: %v", err)
	}
	if _, hasURL := resp["webhook_url"]; hasURL && resp["webhook_url"] != "" {
		t.Fatalf("unconfigured Plex must not synthesize webhook_url, got %v", resp["webhook_url"])
	}
	if _, hasSec := resp["webhook_secret"]; hasSec && resp["webhook_secret"] != "" {
		t.Fatalf("unconfigured Plex must not synthesize webhook_secret, got %v", resp["webhook_secret"])
	}
}

func TestAPITokenReadBoundaryAndQueryTokenScoping(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "token-boundary.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	admin := &model.User{ID: "admin-boundary", Username: "admin", PasswordHash: "x", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	sessToken := "session-secret-not-for-query"
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(sessToken),
		UserID:    admin.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	apiToken := "dango_tok_boundary_check"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash:   auth.HashToken(apiToken),
		UserID:      admin.ID,
		Name:        "reader",
		TokenPrefix: "dango_tok",
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(&config.Config{DataDir: filepath.Join(t.TempDir(), "data"), SecretKey: "test-secret", DevMode: false}, db)
	defer srv.Close()

	for _, path := range []string{
		"/api/v1/integrations",
		"/api/v1/logs",
		"/api/v1/config",
		"/api/v1/users",
		"/api/v1/admin/users",
		"/api/v1/user/tokens",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s with API token expected 403, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	for _, path := range []string{"/api/v1/status", "/api/v1/integrations/sync-options"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s with API token expected 200, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	// Query-string tokens must not work on general GET endpoints or accept session tokens.
	qGet := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/sync-options?token="+apiToken, nil)
	qRec := httptest.NewRecorder()
	srv.ServeHTTP(qRec, qGet)
	if qRec.Code != http.StatusUnauthorized {
		t.Fatalf("GET with query ?token= expected 401, got %d", qRec.Code)
	}
	sessQuery := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading?token="+sessToken, strings.NewReader(`{}`))
	sessRec := httptest.NewRecorder()
	srv.ServeHTTP(sessRec, sessQuery)
	if sessRec.Code != http.StatusUnauthorized {
		t.Fatalf("session token via query ?token= expected 401, got %d", sessRec.Code)
	}
}

func TestExtractClientIPIgnoresUntrustedProxyHeaders(t *testing.T) {
	reqRemote := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	reqRemote.RemoteAddr = "198.51.100.77:54321"
	reqRemote.Header.Set("X-Forwarded-For", "203.0.113.9")
	reqRemote.Header.Set("X-Real-IP", "203.0.113.10")
	if got := extractClientIP(reqRemote); got != "198.51.100.77" {
		t.Fatalf("expected direct peer IP 198.51.100.77, got %q", got)
	}

	reqProxy := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	reqProxy.RemoteAddr = "127.0.0.1:4321"
	reqProxy.Header.Set("X-Forwarded-For", "203.0.113.9, 127.0.0.1")
	if got := extractClientIP(reqProxy); got != "203.0.113.9" {
		t.Fatalf("expected forwarded IP 203.0.113.9 from loopback proxy, got %q", got)
	}
}

func TestSetupConcurrentRequestsAllowOnlySingleAdmin(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "setup-race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	srv := NewServer(&config.Config{DataDir: filepath.Join(t.TempDir(), "data"), SecretKey: "test-secret"}, db)
	defer srv.Close()

	const callers = 5
	var wg sync.WaitGroup
	codes := make(chan int, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := fmt.Sprintf(`{"username":"admin%d","password":"StrongPassword123!"}`, idx)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/setup", strings.NewReader(payload))
			req.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", idx+10)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			codes <- rec.Code
		}(i)
	}
	wg.Wait()
	close(codes)

	var okCount int
	for c := range codes {
		if c == http.StatusOK {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly 1 setup call to succeed, got %d", okCount)
	}
	count, err := db.CountUsers(context.Background())
	if err != nil || count != 1 {
		t.Fatalf("expected exactly 1 user created by setup, got count=%d err=%v", count, err)
	}
}

func TestSessionCookieCSRFGuardBlocksCrossOriginMutations(t *testing.T) {
	server, db, _, session := setupTestServer(t)
	defer server.Close()
	defer db.Close()

	crossSite := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"auto_complete":true}`))
	crossSite.Host = "192.0.2.10:8787"
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	crossSite.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec1 := httptest.NewRecorder()
	server.ServeHTTP(rec1, crossSite)
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Sec-Fetch-Site=cross-site, got %d", rec1.Code)
	}

	crossPort := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"auto_complete":true}`))
	crossPort.Host = "192.0.2.10:8787"
	crossPort.Header.Set("Origin", "http://192.0.2.10:9000")
	crossPort.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec2 := httptest.NewRecorder()
	server.ServeHTTP(rec2, crossPort)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-port Origin, got %d", rec2.Code)
	}

	sameOrigin := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"auto_complete":true}`))
	sameOrigin.Host = "192.0.2.10:8787"
	sameOrigin.Header.Set("Origin", "http://192.0.2.10:8787")
	sameOrigin.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec3 := httptest.NewRecorder()
	server.ServeHTTP(rec3, sameOrigin)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin session POST, got %d: %s", rec3.Code, rec3.Body.String())
	}

	proxiedOrigin := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"auto_complete":true}`))
	proxiedOrigin.Host = "127.0.0.1:8787"
	proxiedOrigin.Header.Set("X-Forwarded-Host", "dango.example.com")
	proxiedOrigin.Header.Set("Origin", "https://dango.example.com")
	proxiedOrigin.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec4 := httptest.NewRecorder()
	server.ServeHTTP(rec4, proxiedOrigin)
	if rec4.Code != http.StatusOK {
		t.Fatalf("expected 200 for X-Forwarded-Host matching Origin, got %d: %s", rec4.Code, rec4.Body.String())
	}
}

func TestRunRetentionMaintenancePrunesExpiredSessions(t *testing.T) {
	server, db, user, activeSession := setupTestServer(t)
	defer server.Close()
	defer db.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	expiredHash := auth.HashToken("expired-session-token")
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: expiredHash,
		UserID:    user.ID,
		ExpiresAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed expired session: %v", err)
	}

	server.runRetentionMaintenance(ctx, nil, now)

	var expiredRows int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM user_sessions WHERE token_hash = ?`, expiredHash).Scan(&expiredRows); err != nil {
		t.Fatalf("count expired session rows: %v", err)
	}
	if expiredRows != 0 {
		t.Fatalf("expected expired session to be pruned, found %d rows", expiredRows)
	}
	activeRow, err := db.GetSession(ctx, auth.HashToken(activeSession))
	if err != nil || activeRow == nil {
		t.Fatalf("expected active session to be preserved, got row=%+v err=%v", activeRow, err)
	}
}

func TestIPRateLimiterCloseIsIdempotent(t *testing.T) {
	lim := NewIPRateLimiter(2, time.Minute)
	lim.Close()
	lim.Close()
}
