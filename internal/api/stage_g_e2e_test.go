package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
	_ "modernc.org/sqlite"
)

type stageGE2ELibrary struct {
	mu           sync.Mutex
	scannedPages []string
}

func (l *stageGE2ELibrary) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "emby-e2e",
		Role:        contracts.RoleLibrary,
		DisplayName: "Emby E2E",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:       []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeShow},
			AuthFlows:        []contracts.AuthFlow{contracts.AuthFlowAPIKey},
			SupportsScrobble: true,
		},
	}
}

func (l *stageGE2ELibrary) OpenConnection(_ context.Context, _ contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return l, nil
}

func (l *stageGE2ELibrary) Descriptor() contracts.ProviderDescriptor { return l.Describe() }

func (l *stageGE2ELibrary) ReadObservations(_ context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.scannedPages = append(l.scannedPages, req.Cursor)

	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 1, 11, 0, 0, 0, time.UTC)

	if req.Cursor == "" {
		return contracts.ObservationPage{
			Observations: []model.PlaybackObservation{
				{
					MediaType:     "anime",
					MediaItemID:   "tvdb:81111",
					SeriesTitle:   "E2E Complete Anime",
					Year:          2025,
					SeasonNumber:  1,
					EpisodeNumber: 4,
					SourceKey:     "emby-e2e:item-1",
					WatchedAt:     &t1,
					Historical:    true,
				},
			},
			NextCursor: "page-2",
			HasMore:    true,
		}, nil
	}
	return contracts.ObservationPage{
		Observations: []model.PlaybackObservation{
			{
				MediaType:     "anime",
				MediaItemID:   "tvdb:82222",
				SeriesTitle:   "E2E Needs Review Anime",
				Year:          2025,
				SeasonNumber:  1,
				EpisodeNumber: 0, // Incomplete coordinates -> candidate review
				SourceKey:     "emby-e2e:item-2",
				WatchedAt:     &t2,
				Historical:    true,
			},
		},
		HasMore: false,
	}, nil
}

type stageGE2ETracker struct {
	mu       sync.Mutex
	db       *database.DB
	executed []contracts.SyncRequest
	restored []contracts.RestoreRequest
}

func (t *stageGE2ETracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "kitsu-e2e",
		Role:        contracts.RoleTracker,
		DisplayName: "Kitsu E2E",
		WebsiteURL:  "https://kitsu.app",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:             []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeShow},
			AuthFlows:              []contracts.AuthFlow{contracts.AuthFlowDirectToken},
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

func (t *stageGE2ETracker) VerifyToken(ctx context.Context, token string) (string, error) {
	return t.VerifyTokenWithClient(ctx, "", token)
}

func (t *stageGE2ETracker) VerifyTokenWithClient(_ context.Context, _ string, _ string) (string, error) {
	return "e2e-kitsu-user", nil
}

func (t *stageGE2ETracker) ValidateTargetID(_ context.Context, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "bad") {
		return "", fmt.Errorf("invalid custom target ID %q", raw)
	}
	return trimmed, nil
}

func (t *stageGE2ETracker) IsUndoSupported(req contracts.RestoreRequest) bool {
	return req.BeforeState != nil && req.AfterState != nil && req.AfterState.Exists
}

func (t *stageGE2ETracker) OpenAccount(_ context.Context, binding contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return &stageGE2EAccount{mod: t, binding: binding}, nil
}

type stageGE2EAccount struct {
	mod     *stageGE2ETracker
	binding contracts.AccountBinding
}

func (a *stageGE2EAccount) Descriptor() contracts.ProviderDescriptor { return a.mod.Describe() }

func (a *stageGE2EAccount) LookupMediaMetadata(_ context.Context, _ string, _ string) (int, string, error) {
	return 12, "FINISHED", nil
}

func (a *stageGE2EAccount) SyncRating(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	return a.Execute(ctx, req)
}

func (a *stageGE2EAccount) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	a.mod.mu.Lock()
	a.mod.executed = append(a.mod.executed, req)
	a.mod.mu.Unlock()

	targetID := req.TargetMediaID
	if targetID == "" || targetID == "unmapped" {
		targetID = "kitsu-e2e:slug-auto-1"
	} else if !strings.Contains(targetID, ":") {
		targetID = "kitsu-e2e:" + targetID
	}
	if a.mod.db != nil && req.EventID != "" {
		_ = a.mod.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
			EventID:       req.EventID,
			TargetMediaID: targetID,
			Before:        database.TrackerState{Exists: true, Status: "watching", Progress: req.EpisodeNumber - 1},
			After:         database.TrackerState{Exists: true, Status: "watching", Progress: req.EpisodeNumber},
		})
	}
	return contracts.SyncResult{
		Status:   contracts.SyncApplied,
		RemoteID: targetID,
	}, nil
}

func (a *stageGE2EAccount) Restore(_ context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	a.mod.mu.Lock()
	a.mod.restored = append(a.mod.restored, req)
	a.mod.mu.Unlock()
	return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
}

func TestStageGCustomLibraryAndTrackerFullLifecycleWithOutboxWorker(t *testing.T) {
	srv, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	libMod := &stageGE2ELibrary{}
	trkMod := &stageGE2ETracker{db: db}
	disp := trackersync.NewMultiDispatcher(db, srv.encKey, http.DefaultClient, nil, nil, nil, nil)
	reg := disp.Registry()
	if err := reg.RegisterLibrary(libMod); err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	if err := reg.RegisterTracker(trkMod); err != nil {
		t.Fatalf("RegisterTracker: %v", err)
	}
	srv.SetProviderRegistry(reg)

	engine := outbox.NewEngine(srv.outboxRepo, disp)
	engine.Start(ctx)
	defer engine.Stop()

	// 1. Discovery exposes both custom providers via GET /api/v1/providers
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/api/v1/providers", session, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"emby-e2e"`) || !strings.Contains(rec.Body.String(), `"id":"kitsu-e2e"`) {
		t.Fatalf("providers discovery failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Connect tracker via API & configure custom library connection
	connReq, _ := json.Marshal(map[string]string{"tracker": "kitsu-e2e", "token": "tok-1", "client_id": "cid-1"})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/oauth-direct-token", session, bytes.NewReader(connReq)))
	if rec.Code != http.StatusOK {
		t.Fatalf("connect custom tracker failed: %d %s", rec.Code, rec.Body.String())
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "emby-conn", UserID: user.ID, ServerType: "emby-e2e", ServerName: "Emby Living Room",
		ServerURL: "http://emby.local", RemoteUserID: "user-1", IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	// 3. Paginated scan (cursor "" -> "page-2")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=emby-e2e", session, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"checked_count":2`) || !strings.Contains(rec.Body.String(), `"reviews_created":1`) {
		t.Fatalf("paginated scan failed: %d %s", rec.Code, rec.Body.String())
	}
	libMod.mu.Lock()
	pages := append([]string(nil), libMod.scannedPages...)
	libMod.mu.Unlock()
	if len(pages) != 2 || pages[0] != "" || pages[1] != "page-2" {
		t.Fatalf("expected 2 paginated reads ['', 'page-2'], got %v", pages)
	}

	// 4. Review check-episodes + approve with custom target slug -> enqueues resumed task retaining timestamp & SourceKey
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("expected 1 review, got %+v err=%v", reviews, err)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/check-episodes", session, bytes.NewReader([]byte(`{"target_id":"slug-77"}`))))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total_episodes":12`) {
		t.Fatalf("review check-episodes failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/review/"+reviews[0].ID+"/approve", session, bytes.NewReader([]byte(`{"target_id":"slug-77","source_range":"1-1","target_range":"1-1"}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("review approve failed: %d %s", rec.Code, rec.Body.String())
	}

	// Force queued tasks ready immediately so outbox worker processes without waiting backoff
	_, _ = db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET next_retry_at = datetime('now', '-5 seconds'), updated_at = datetime('now', '-5 seconds')`)

	// 5. Wait for outbox worker to complete both tasks via OpenAccount -> Execute
	deadline := time.Now().Add(8 * time.Second)
	var completed []*model.OutboxItem
	for time.Now().Before(deadline) {
		events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
		if err == nil {
			var done []*model.OutboxItem
			for i := range events {
				if events[i].Status == "completed" {
					done = append(done, &events[i])
				}
			}
			if len(done) == 2 {
				completed = done
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(completed) != 2 {
		events, _ := db.GetOutboxEvents(ctx, user.ID, 20, 0)
		t.Fatalf("expected 2 completed tasks from outbox worker, got %+v", events)
	}

	// Verify both completed tasks preserved observation timestamps from Emby scan
	for _, ev := range completed {
		obs, err := db.GetPlaybackObservation(ctx, ev.ID)
		if err != nil || obs == nil || obs.WatchedAt == nil {
			t.Fatalf("expected preserved WatchedAt observation for completed task %s, got %+v err=%v", ev.ID, obs, err)
		}
	}

	// 6. Timeline exposes can_undo=true, then Undo & Resync succeed via HTTP
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=10", session, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"can_undo":true`) {
		t.Fatalf("timeline events mismatch: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+completed[0].ID+"/undo", session, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("undo failed: %d %s", rec.Code, rec.Body.String())
	}
	trkMod.mu.Lock()
	restoredCount := len(trkMod.restored)
	trkMod.mu.Unlock()
	if restoredCount != 1 {
		t.Fatalf("expected 1 UndoRestorer call, got %d", restoredCount)
	}

	// 7. Suspend tracker, enqueue resync while suspended -> stays pending with zero Execute calls; resume -> dispatches!
	toggleOff, _ := json.Marshal(map[string]any{"global_sync_enabled": false})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, bytes.NewReader(toggleOff)))
	if rec.Code != http.StatusOK {
		t.Fatalf("suspend sync failed: %d %s", rec.Code, rec.Body.String())
	}
	trkMod.mu.Lock()
	execBeforeSuspend := len(trkMod.executed)
	trkMod.mu.Unlock()

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+completed[0].ID+"/resync", session, nil))
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("resync failed: %d %s", rec.Code, rec.Body.String())
	}

	time.Sleep(120 * time.Millisecond)
	trkMod.mu.Lock()
	execWhileSuspended := len(trkMod.executed)
	trkMod.mu.Unlock()
	if execWhileSuspended != execBeforeSuspend {
		t.Fatalf("suspended sync must not execute tracker: before=%d during=%d", execBeforeSuspend, execWhileSuspended)
	}

	// Resume global sync -> resynced item completes!
	toggleOn, _ := json.Marshal(map[string]any{"global_sync_enabled": true})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, bytes.NewReader(toggleOn)))
	if rec.Code != http.StatusOK {
		t.Fatalf("resume sync failed: %d %s", rec.Code, rec.Body.String())
	}
	_, _ = db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET next_retry_at = datetime('now', '-5 seconds') WHERE status = 'pending'`)
	resyncedDone := false
	for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); {
		trkMod.mu.Lock()
		n := len(trkMod.executed)
		trkMod.mu.Unlock()
		if n > execBeforeSuspend {
			resyncedDone = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !resyncedDone {
		t.Fatal("resumed tracker did not complete resynced task")
	}
}

func TestStageGLegacyDatabaseAndSnapshotUpgradeCompatibility(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_v1.db")
	rawSQL, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// Seed a minimal legacy pre-modular schema (no source_scope / playback_observations)
	legacyDDL := `
		CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT UNIQUE, password_hash TEXT, role TEXT DEFAULT 'user', enabled INTEGER DEFAULT 1, plex_user TEXT DEFAULT '', global_sync_enabled INTEGER DEFAULT 1, sync_anime INTEGER DEFAULT 1, sync_shows INTEGER DEFAULT 1, sync_manga INTEGER DEFAULT 1, created_at DATETIME, updated_at DATETIME);
		CREATE TABLE sync_outbox (id TEXT PRIMARY KEY, idempotency_key TEXT UNIQUE, user_id TEXT, tracker TEXT, media_type TEXT, media_item_id TEXT, target_media_id TEXT, series_title TEXT, year INTEGER DEFAULT 0, season_number INTEGER, episode_number INTEGER, completion_check_required INTEGER DEFAULT 0, season_fully_watched INTEGER DEFAULT 0, volume_number INTEGER, status TEXT DEFAULT 'pending', retry_count INTEGER DEFAULT 0, max_retries INTEGER DEFAULT 5, last_error TEXT, next_retry_at DATETIME, created_at DATETIME, updated_at DATETIME);
		CREATE TABLE sync_undo_snapshots (event_id TEXT PRIMARY KEY, target_media_id TEXT, before_state TEXT, after_state TEXT, created_at DATETIME, undone_at DATETIME);
	`
	if _, err := rawSQL.Exec(legacyDDL); err != nil {
		rawSQL.Close()
		t.Fatalf("seed legacy DDL: %v", err)
	}
	_, err = rawSQL.Exec(`
		INSERT INTO users (id, username, password_hash) VALUES ('leg-u', 'legacy', 'hash');
		INSERT INTO sync_outbox (id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status, created_at, updated_at)
			VALUES ('leg-ev', 'leg-key', 'leg-u', 'anilist', 'anime', 'tvdb:100', 'anilist:500', 'Legacy Show', 1, 2, 'completed', datetime('now'), datetime('now'));
		INSERT INTO sync_undo_snapshots (event_id, target_media_id, before_state, after_state, created_at)
			VALUES ('leg-ev', 'anilist:500', '{"exists":true,"status":"watching","progress":1}', '{"exists":true,"status":"watching","progress":2}', datetime('now'));
	`)
	rawSQL.Close()
	if err != nil {
		t.Fatalf("insert legacy rows: %v", err)
	}

	// Open with v2 migration engine -> must upgrade cleanly without losing rows or snapshots
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.Open legacy upgrade: %v", err)
	}
	defer db.Close()

	ev, err := db.GetOutboxItemByID(context.Background(), "leg-ev")
	if err != nil || ev == nil || ev.TargetMediaID != "anilist:500" || ev.Status != "completed" {
		t.Fatalf("expected upgraded legacy outbox item preserved, got %+v err=%v", ev, err)
	}
	snap, err := db.GetUndoSnapshot(context.Background(), "leg-ev")
	if err != nil || snap == nil || snap.TargetMediaID != "anilist:500" || snap.Before.Progress != 1 || snap.After.Progress != 2 {
		t.Fatalf("expected upgraded legacy Undo snapshot preserved, got %+v err=%v", snap, err)
	}
}
