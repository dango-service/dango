package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
	"github.com/google/uuid"
)

type stageCKitsuTracker struct {
	verifiedTokens []string
	verifiedCids   []string
	oauthExchanges int
	validatedIDs   []string
	restoredReqs   []contracts.RestoreRequest
	metadataLookups int
}

func (m *stageCKitsuTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "kitsu-ext",
		Role:        contracts.RoleTracker,
		DisplayName: "Kitsu Ext",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:             []contracts.MediaType{contracts.MediaTypeAnime},
			AuthFlows:              []contracts.AuthFlow{contracts.AuthFlowDirectToken, contracts.AuthFlowOAuthPKCE},
			SupportsScrobble:       true,
			SupportsProgress:       true,
			SupportsRatings:        true,
			SupportsUndo:           true,
			SupportsWatchlist:      true,
			SupportsManualEdits:    true,
			SupportsMetadataLookup: true,
			RequiresClientID:       true,
		},
	}
}

func (m *stageCKitsuTracker) OpenAccount(_ context.Context, binding contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return &stageCKitsuAccount{mod: m, binding: binding}, nil
}

func (m *stageCKitsuTracker) VerifyToken(ctx context.Context, token string) (string, error) {
	return m.VerifyTokenWithClient(ctx, "", token)
}

func (m *stageCKitsuTracker) VerifyTokenWithClient(_ context.Context, clientID, token string) (string, error) {
	m.verifiedCids = append(m.verifiedCids, clientID)
	m.verifiedTokens = append(m.verifiedTokens, token)
	return "kitsu-direct-user", nil
}

func (m *stageCKitsuTracker) GetAuthorizationURL(ctx context.Context, clientID, redirectURI, state string, extra map[string]string) (string, error) {
	res, err := m.PrepareAuthorizationURL(ctx, clientID, redirectURI, state, extra)
	if err != nil {
		return "", err
	}
	return res.AuthURL, nil
}

func (m *stageCKitsuTracker) PrepareAuthorizationURL(_ context.Context, clientID, redirectURI, state string, _ map[string]string) (*contracts.AuthorizationURLResult, error) {
	return &contracts.AuthorizationURLResult{
		AuthURL:      "https://kitsu.example/oauth/authorize?client_id=" + clientID + "&state=" + state + "&redirect_uri=" + redirectURI,
		CodeVerifier: "kitsu-pkce-verifier",
	}, nil
}

func (m *stageCKitsuTracker) ExchangeCode(_ context.Context, _, _, _, _, verifier string) (*contracts.TokenExchangeResult, error) {
	m.oauthExchanges++
	return &contracts.TokenExchangeResult{
		AccessToken:      "kitsu-access-" + verifier,
		RefreshToken:     "kitsu-refresh-1",
		ExpiresIn:        3600,
		Username:         "kitsu-oauth-user",
		OmitClientSecret: true,
	}, nil
}

func (m *stageCKitsuTracker) ValidateTargetID(_ context.Context, raw string) (string, error) {
	m.validatedIDs = append(m.validatedIDs, raw)
	return strings.TrimSpace(raw), nil
}

func (m *stageCKitsuTracker) IsUndoSupported(req contracts.RestoreRequest) bool {
	return req.BeforeState != nil && req.AfterState != nil && req.AfterState.Exists
}

type stageCKitsuAccount struct {
	mod     *stageCKitsuTracker
	binding contracts.AccountBinding
}

func (a *stageCKitsuAccount) Descriptor() contracts.ProviderDescriptor { return a.mod.Describe() }
func (a *stageCKitsuAccount) Execute(context.Context, contracts.SyncRequest) (contracts.SyncResult, error) {
	return contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: "kitsu-ext:slug-1"}, nil
}
func (a *stageCKitsuAccount) SyncRating(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	return a.Execute(ctx, req)
}
func (a *stageCKitsuAccount) Restore(_ context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	a.mod.restoredReqs = append(a.mod.restoredReqs, req)
	return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
}
func (a *stageCKitsuAccount) LookupMediaMetadata(_ context.Context, targetID, _ string) (int, string, error) {
	a.mod.metadataLookups++
	return 24, "FINISHED", nil
}

func TestStageCCustomTrackerCapabilitiesEndToEndViaAPI(t *testing.T) {
	srv, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	mod := &stageCKitsuTracker{}
	reg := registry.New()
	if err := reg.RegisterTracker(mod); err != nil {
		t.Fatalf("RegisterTracker: %v", err)
	}
	srv.SetProviderRegistry(reg)

	// 1. Direct token auth via capability
	reqBody, _ := json.Marshal(map[string]string{
		"tracker":   "kitsu-ext",
		"token":     "kitsu-direct-tok",
		"client_id": "kitsu-cid",
	})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/oauth-direct-token", session, bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"kitsu-direct-user"`) {
		t.Fatalf("direct token capability failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. OAuth URL + Exchange via PKCEOAuthFlowHandler
	urlReqBody, _ := json.Marshal(map[string]string{
		"tracker":      "kitsu-ext",
		"client_id":    "kitsu-cid",
		"redirect_uri": "https://dango.example/callback",
	})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/oauth-url", session, bytes.NewReader(urlReqBody)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code_verifier":"kitsu-pkce-verifier"`) {
		t.Fatalf("oauth-url capability failed: %d %s", rec.Code, rec.Body.String())
	}

	exchBody, _ := json.Marshal(map[string]string{
		"tracker":       "kitsu-ext",
		"client_id":     "kitsu-cid",
		"client_secret": "ignored-on-pkce",
		"redirect_uri":  "https://dango.example/callback",
		"code":          "code-xyz",
		"code_verifier": "kitsu-pkce-verifier",
	})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/oauth-exchange", session, bytes.NewReader(exchBody)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"kitsu-oauth-user"`) {
		t.Fatalf("oauth-exchange capability failed: %d %s", rec.Code, rec.Body.String())
	}
	storedAuth, err := db.GetTrackerAuth(ctx, user.ID, "kitsu-ext")
	if err != nil || storedAuth == nil || storedAuth.ClientSecret != "" || !storedAuth.SyncAnime || storedAuth.SyncShows || storedAuth.SyncManga {
		t.Fatalf("expected capability-derived auth settings & omitted secret, got auth=%+v err=%v", storedAuth, err)
	}

	// 3. Manual edit & rating enqueue onto custom tracker via descriptor capabilities
	aniID := 555
	entry := &model.LibraryEntry{
		UserID: user.ID, MediaType: "anime", Title: "Kitsu Ext Title", Progress: 2, TotalEpisodes: 24, Status: "CURRENT", AniListID: &aniID,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatalf("UpsertLibraryEntry: %v", err)
	}
	editReq := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, bytes.NewBufferString(`{"progress":5,"status":"CURRENT","score":8.5}`))
	editReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, editReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"kitsu-ext"`) {
		t.Fatalf("library edit/rating on custom tracker failed: %d %s", rec.Code, rec.Body.String())
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("expected edit_anime + rate_anime events queued for custom tracker, got %+v err=%v", events, err)
	}

	// 4. Undo support + Undo execution (for both edit and rating) through UndoRestorer capability
	evID := uuid.NewString()
	item := &model.OutboxItem{
		ID: evID, IdempotencyKey: "kitsu-undo-" + evID, UserID: user.ID, Tracker: "kitsu-ext",
		MediaType: "anime", MediaItemID: "tvdb:77", TargetMediaID: "kitsu-ext:slug-1",
		SeriesTitle: "Kitsu Ext Title", SeasonNumber: 1, EpisodeNumber: 5, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
		EventID: item.ID, TargetMediaID: item.TargetMediaID,
		Before: database.TrackerState{Exists: true, Status: "watching", Progress: 2},
		After:  database.TrackerState{Exists: true, Status: "watching", Progress: 5},
	}); err != nil {
		t.Fatalf("SaveUndoSnapshot: %v", err)
	}
	if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatalf("MarkCompleted: %v", err)
	}
	// Check timeline exposes can_undo using UndoSupportChecker
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=10", session, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"can_undo":true`) {
		t.Fatalf("expected events can_undo=true for custom UndoSupportChecker, got %d %s", rec.Code, rec.Body.String())
	}
	// Execute Undo through UndoRestorer capability
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
	if rec.Code != http.StatusOK || len(mod.restoredReqs) != 1 || mod.restoredReqs[0].EpisodeNumber != 5 {
		t.Fatalf("custom UndoRestorer restore failed: code=%d body=%s restored=%+v", rec.Code, rec.Body.String(), mod.restoredReqs)
	}

	// 5. TargetIDValidator + MediaMetadataLookup via real Review endpoints
	rev := &model.ReviewItem{
		UserID: user.ID, SeriesTitle: "Kitsu Ext Title", SourceProvider: "tvdb", SourceID: "77",
		SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:77","idempotency_key":"k-rev"}`,
		Season: 1, Episode: 1, TargetProvider: "kitsu-ext", CandidateTargetID: "kitsu-slug-42",
	}
	if err := db.CreateReview(ctx, rev); err != nil {
		t.Fatalf("CreateReview: %v", err)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+rev.ID+"/check-episodes", session, bytes.NewReader([]byte(`{"target_id":"42"}`))))
	if rec.Code != http.StatusOK || mod.metadataLookups != 1 || !strings.Contains(rec.Body.String(), `"total_episodes":24`) {
		t.Fatalf("MediaMetadataLookup check-episodes failed: %d %s lookups=%d", rec.Code, rec.Body.String(), mod.metadataLookups)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+rev.ID+"/approve", session, bytes.NewReader([]byte(`{"target_id":"slug-custom-99","source_range":"1-1","target_range":"1-1"}`))))
	if rec.Code != http.StatusOK || len(mod.validatedIDs) == 0 {
		t.Fatalf("TargetIDValidator review approve failed: %d %s validated=%v", rec.Code, rec.Body.String(), mod.validatedIDs)
	}
}
