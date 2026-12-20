package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
	trackersync "github.com/dango-service/dango/internal/sync"
)

type secondRoundLibrary struct{}

func (m *secondRoundLibrary) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "second-source", Role: contracts.RoleLibrary, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}}}
}
func (m *secondRoundLibrary) OpenConnection(context.Context, contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *secondRoundLibrary) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *secondRoundLibrary) ReadObservations(context.Context, contracts.ScanRequest) (contracts.ObservationPage, error) {
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	return contracts.ObservationPage{Observations: []model.PlaybackObservation{{SourceKey: "native-episode-42", WatchedAt: &at, Historical: true, MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Typed fixture", SeasonNumber: 2, EpisodeNumber: 5}}}, nil
}

func secondRoundConnection(t *testing.T, s *Server, db *database.DB, user *model.User, id string) {
	t.Helper()
	ctx := context.Background()
	token, err := crypto.Encrypt("fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: id, UserID: user.ID, ServerType: "second-source", ServerURL: "http://unused.invalid/" + id, ServerToken: token, RemoteUserID: id, RemoteUsername: user.Username, WebhookSecret: "fixture-" + id, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: id + "-trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
}
func secondRoundScan(s *Server, session string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=second-source", session, nil))
	return rec
}
func secondRoundRegister(t *testing.T, s *Server) {
	t.Helper()
	reg := registry.New()
	if err := reg.RegisterLibrary(&secondRoundLibrary{}); err != nil {
		t.Fatal(err)
	}
	s.SetProviderRegistry(reg)
}

func TestAuditModularSecondScanMustNotQueueInvalidPlayback(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	secondRoundRegister(t, s)
	secondRoundConnection(t, s, db, user, "conn-one")
	rec := secondRoundScan(s, session)
	if rec.Code != http.StatusOK {
		t.Logf("incomplete observation rejected explicitly: HTTP %d", rec.Code)
		return
	}
	var id, mediaType, source string
	var season, episode int
	if err := db.SQLDB().QueryRow("SELECT id, media_type, media_item_id, season_number, episode_number FROM sync_outbox LIMIT 1").Scan(&id, &mediaType, &source, &season, &episode); err != nil {
		t.Fatal(err)
	}
	observation, err := db.GetPlaybackObservation(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("HTTP=%d type=%s source=%s S%dE%d persisted_observation=%+v", rec.Code, mediaType, source, season, episode, observation)
	if mediaType == "anime" && (season < 1 || episode < 1) {
		t.Error("coordinator invented anime playback with no episode coordinates")
	}
	if observation == nil || observation.WatchedAt == nil || observation.WatchedAt.Year() != 2020 {
		t.Error("source observation/date was discarded before enqueue")
	}
}

func TestAuditModularSecondScanMustIsolateUsers(t *testing.T) {
	s, db, owner, ownerSession := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secondRoundRegister(t, s)
	secondRoundConnection(t, s, db, owner, "owner-conn")
	member := &model.User{ID: "second-member", Username: "second-member", Role: "user", Enabled: true}
	if err := db.CreateUser(ctx, member); err != nil {
		t.Fatal(err)
	}
	memberSession := "second-member-session"
	if err := db.CreateSession(ctx, &model.UserSession{TokenHash: auth.HashToken(memberSession), UserID: member.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	secondRoundConnection(t, s, db, member, "member-conn")
	for _, fixture := range []struct {
		user    *model.User
		session string
	}{{owner, ownerSession}, {member, memberSession}} {
		rec := secondRoundScan(s, fixture.session)
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
		}
		var count int
		if err := db.SQLDB().QueryRowContext(ctx, "SELECT count(*) FROM sync_outbox WHERE user_id = ?", fixture.user.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		t.Logf("user=%s durable_tasks=%d body=%s", fixture.user.ID, count, rec.Body.String())
		if count != 1 {
			t.Error("same native item from independent users/connections must not collide in idempotency")
		}
	}
}

func TestAuditModularSecondScanMustPropagateEnqueueFailure(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	secondRoundRegister(t, s)
	secondRoundConnection(t, s, db, user, "conn-one")
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER reject_scan BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT, 'audit enqueue denied'); END`); err != nil {
		t.Fatal(err)
	}
	rec := secondRoundScan(s, session)
	t.Logf("HTTP=%d body=%s", rec.Code, rec.Body.String())
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"status":"completed"`) {
		t.Error("a failed durable enqueue must not become a successful completed scan")
	}
}

type secondRoundReviewTracker struct{}

func (m *secondRoundReviewTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "second-review", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}}}
}
func (m *secondRoundReviewTracker) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return m, nil
}
func (m *secondRoundReviewTracker) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *secondRoundReviewTracker) Execute(context.Context, contracts.SyncRequest) (contracts.SyncResult, error) {
	return contracts.SyncResult{Status: contracts.SyncNeedsReview, RemoteID: "second-review:entry-42", ReviewReason: "confirm mapping"}, nil
}

func TestAuditModularSecondReviewMustAllowProviderNativeIdentity(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	if err := d.Registry().RegisterTracker(&secondRoundReviewTracker{}); err != nil {
		t.Fatal(err)
	}
	s.SetProviderRegistry(d.Registry())
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "second-auth", UserID: user.ID, Tracker: "second-review", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "second-review-event", IdempotencyKey: "second-review-event", UserID: user.ID, Tracker: "second-review", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "unmapped", SeriesTitle: "Fixture", SeasonNumber: 1, EpisodeNumber: 1}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	dispatchErr := d.Dispatch(ctx, item)
	if dispatchErr == nil {
		t.Fatal("expected review")
	}
	if err := s.outboxRepo.MarkForReview(ctx, item.ID, dispatchErr); err != nil {
		t.Fatal(err)
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reviews) != 1 {
		t.Fatalf("reviews=%d", len(reviews))
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/approve", session, strings.NewReader(`{"target_id":"entry-42","source_range":"1","target_range":"1"}`)))
	t.Logf("HTTP=%d body=%s", rec.Code, rec.Body.String())
	if rec.Code != http.StatusOK {
		t.Error("generic review approval applies numeric-only validation instead of provider native identity")
	}
}
