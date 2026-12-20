package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
)

type followupPagedLibrary struct{ reads int }

func (m *followupPagedLibrary) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "audit-paged", Role: contracts.RoleLibrary, Available: true}
}
func (m *followupPagedLibrary) OpenConnection(context.Context, contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *followupPagedLibrary) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *followupPagedLibrary) ReadObservations(_ context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	m.reads++
	return contracts.ObservationPage{Observations: []model.PlaybackObservation{{SourceKey: "fixture:episode-1", Historical: true}}, HasMore: req.Cursor == "", NextCursor: "page-2"}, nil
}

func TestAuditModularFollowupScanCannotCompleteWithUnreadPages(t *testing.T) {
	for _, endpoint := range []string{"full-scan", "poll-scan"} {
		t.Run(endpoint, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			mod := &followupPagedLibrary{}
			reg := registry.New()
			if err := reg.RegisterLibrary(mod); err != nil {
				t.Fatal(err)
			}
			s.SetProviderRegistry(reg)
			token, err := crypto.Encrypt("fixture", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "paged", UserID: user.ID, ServerType: "audit-paged", ServerURL: "http://unused.invalid", ServerToken: token, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "fixture", IsActive: true}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/sync/"+endpoint+"?source=audit-paged", session, nil))
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			var pending int
			if err := db.SQLDB().QueryRowContext(ctx, "SELECT count(*) FROM sync_outbox").Scan(&pending); err != nil {
				t.Fatal(err)
			}
			t.Logf("HTTP=%d reads=%d outbox=%d body=%s", rec.Code, mod.reads, pending, rec.Body.String())
			if rec.Code == http.StatusOK && body["status"] == "completed" && mod.reads < 2 {
				t.Error("coordinator reports completed after discarding observations and an advertised next page")
			}
		})
	}
}

type followupUndoTracker struct{ seen contracts.RestoreRequest }

func (m *followupUndoTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "audit-undo-exact", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{SupportsUndo: true, MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}}}
}
func (m *followupUndoTracker) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return m, nil
}
func (m *followupUndoTracker) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *followupUndoTracker) Execute(context.Context, contracts.SyncRequest) (contracts.SyncResult, error) {
	return contracts.SyncResult{Status: contracts.SyncApplied}, nil
}
func (m *followupUndoTracker) Restore(_ context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	m.seen = req
	return contracts.RestoreResult{Success: true}, nil
}

func TestAuditModularFollowupUndoMustPreserveExactSnapshot(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	mod := &followupUndoTracker{}
	reg := registry.New()
	if err := reg.RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	s.SetProviderRegistry(reg)
	item := &model.OutboxItem{ID: "undo-exact", IdempotencyKey: "undo-exact", UserID: user.ID, Tracker: "audit-undo-exact", MediaType: "anime", MediaItemID: "anilist:1", TargetMediaID: "audit-undo-exact:42", EpisodeNumber: 3}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	started := "2020-01-01"
	before := database.TrackerState{Exists: true, Progress: 2, EntryID: 42, Volumes: 3, Repeats: 2, StartedAt: &started, WatchStateComplete: true, Episodes: []database.TrackerEpisode{{Season: 2, Number: 1}}, HistoryIDs: []int64{123456}, PlaybackFields: []string{"progress", "started_at"}}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: before}); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	wire, err := json.Marshal(mod.seen.BeforeState)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("restore_before=%s", wire)
	for _, value := range []string{"2020-01-01", "123456", "started_at", "episodes"} {
		if !strings.Contains(string(wire), value) {
			t.Errorf("exact snapshot evidence %q lost at Restore boundary", value)
		}
	}
}
