package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
)

type auditModularTracker struct{ restored int }

func (m *auditModularTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "audit-provider", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}, SupportsUndo: true}}
}
func (m *auditModularTracker) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return m, nil
}
func (m *auditModularTracker) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *auditModularTracker) Execute(context.Context, contracts.SyncRequest) (contracts.SyncResult, error) {
	return contracts.SyncResult{Status: contracts.SyncApplied}, nil
}
func (m *auditModularTracker) Restore(_ context.Context, r contracts.RestoreRequest) (contracts.RestoreResult, error) {
	m.restored++
	return contracts.RestoreResult{Success: true, RestoredState: r.BeforeState}, nil
}

func TestAuditModularRegisteredUndoMustReachRealAPI(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	mod := &auditModularTracker{}
	reg := registry.New()
	if err := reg.RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	s.SetProviderRegistry(reg)
	item := &model.OutboxItem{ID: "modular-undo", IdempotencyKey: "modular-undo", UserID: user.ID, Tracker: "audit-provider", MediaType: "anime", MediaItemID: "anilist:1", TargetMediaID: "audit-provider:42", EpisodeNumber: 3}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: database.TrackerState{Exists: true, Progress: 2}, After: database.TrackerState{Exists: true, Progress: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
	t.Logf("HTTP=%d restore_calls=%d body=%s", rec.Code, mod.restored, rec.Body.String())
	if rec.Code != http.StatusOK || mod.restored != 1 {
		t.Error("registering an UndoRestorer must make the actual authorized Undo endpoint delegate to it")
	}
}

type auditModularLibrary struct{ reads int }

func (m *auditModularLibrary) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "audit-library", Role: contracts.RoleLibrary, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}}}
}
func (m *auditModularLibrary) OpenConnection(context.Context, contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *auditModularLibrary) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *auditModularLibrary) ReadObservations(context.Context, contracts.ScanRequest) (contracts.ObservationPage, error) {
	m.reads++
	return contracts.ObservationPage{}, nil
}

func TestAuditModularRegisteredLibraryMustReachRealScanAPI(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	mod := &auditModularLibrary{}
	reg := registry.New()
	if err := reg.RegisterLibrary(mod); err != nil {
		t.Fatal(err)
	}
	s.SetProviderRegistry(reg)
	token, err := crypto.Encrypt("fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "source", UserID: user.ID, ServerType: "audit-library", ServerURL: "http://unused.invalid", ServerToken: token, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "fixture", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=audit-library", session, nil))
	t.Logf("HTTP=%d reads=%d body=%s", rec.Code, mod.reads, rec.Body.String())
	if rec.Code != http.StatusOK || mod.reads != 1 {
		t.Error("the scan coordinator must consult its library registry instead of rejecting every source except Plex/Jellyfin")
	}
}
