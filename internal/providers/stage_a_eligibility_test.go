package providers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
	gomal "github.com/dango-service/go-myanimelist"
)

type stageACountingModule struct {
	mu       sync.Mutex
	id       string
	opened   []contracts.AccountBinding
	executed []contracts.SyncRequest
}

func (m *stageACountingModule) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:        m.id,
		Role:      contracts.RoleTracker,
		Available: true,
		Aliases:   []string{m.id + "-alias"},
		Capabilities: contracts.Capabilities{
			MediaTypes:        []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeShow, contracts.MediaTypeManga},
			SupportsScrobble:  true,
			SupportsProgress:  true,
			SupportsRatings:   true,
			SupportsWatchlist: true,
		},
	}
}

func (m *stageACountingModule) OpenAccount(_ context.Context, b contracts.AccountBinding) (contracts.TrackerAccount, error) {
	m.mu.Lock()
	m.opened = append(m.opened, b)
	m.mu.Unlock()
	return m, nil
}

func (m *stageACountingModule) Descriptor() contracts.ProviderDescriptor { return m.Describe() }

func (m *stageACountingModule) Execute(_ context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	m.mu.Lock()
	m.executed = append(m.executed, req)
	m.mu.Unlock()
	return contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: m.id + ":101"}, nil
}

func (m *stageACountingModule) counts() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.opened), len(m.executed)
}

func TestStageAEligibilityMultiUserFlagsAndAliases(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "stagea.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, uid := range []string{"alice", "bob"} {
		if err := db.CreateUser(ctx, &model.User{ID: uid, Username: uid, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}

	key := []byte("01234567890123456789012345678901")
	tok, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}

	var malCalls atomic.Int32
	malServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		malCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":20,"num_episodes":12,"my_list_status":{"status":"watching","num_episodes_watched":0}}`))
	}))
	defer malServer.Close()

	d := trackersync.NewMultiDispatcher(db, key, malServer.Client(), nil, []gomal.ClientOption{gomal.WithBaseURL(malServer.URL)}, nil, nil)
	customMod := &stageACountingModule{id: "custom-trk"}
	if err := d.Registry().RegisterTracker(customMod); err != nil {
		t.Fatal(err)
	}

	// Alice has custom-trk enabled ONLY for shows; Bob has it enabled ONLY for anime.
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "a1", UserID: "alice", Tracker: "custom-trk", IsEnabled: true, SyncShows: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "b1", UserID: "bob", Tracker: "custom-trk", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	// MAL auth stored under canonical "myanimelist" with SyncAnime=false, SyncManga=true; task uses alias "mal".
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "m1", UserID: "alice", Tracker: "myanimelist", AccessToken: tok, ClientID: "c", IsEnabled: true, SyncAnime: false, SyncManga: true}); err != nil {
		t.Fatal(err)
	}

	// Alice anime on custom-trk must suspend without opening account.
	err = d.Dispatch(ctx, &model.OutboxItem{ID: "a-anime", UserID: "alice", Tracker: "custom-trk", MediaType: "anime", MediaItemID: "tvdb:1", EpisodeNumber: 1})
	if !errors.Is(err, contracts.ErrProviderSuspended) {
		t.Fatalf("expected Alice anime suspended, got %v", err)
	}
	if o, e := customMod.counts(); o != 0 || e != 0 {
		t.Fatalf("expected 0 opened/executed on Alice anime, got %d/%d", o, e)
	}

	// Bob anime on custom-trk via alias must execute.
	err = d.Dispatch(ctx, &model.OutboxItem{ID: "b-anime", UserID: "bob", Tracker: "custom-trk-alias", MediaType: "anime", MediaItemID: "tvdb:1", TargetMediaID: "custom-trk:1", EpisodeNumber: 2})
	if err != nil {
		t.Fatalf("expected Bob anime to succeed via alias, got %v", err)
	}
	if o, e := customMod.counts(); o != 1 || e != 1 {
		t.Fatalf("expected 1/1 for Bob anime, got %d/%d", o, e)
	}

	// Alice reading via "mal" alias on unsupported/unconfigured vs SyncAnime=false on "mal" alias:
	// First check MAL anime with "mal" alias while SyncAnime=false: MUST suspend with 0 HTTP calls!
	err = d.Dispatch(ctx, &model.OutboxItem{ID: "mal-anime", UserID: "alice", Tracker: "mal", MediaType: "anime", MediaItemID: "mal:20", EpisodeNumber: 1})
	if !errors.Is(err, contracts.ErrProviderSuspended) || malCalls.Load() != 0 {
		t.Fatalf("expected MAL alias anime suspended with 0 HTTP, got err=%v calls=%d", err, malCalls.Load())
	}

	// Unsupported media type on Trakt ("manga") must return ErrNotSupported, NOT ErrProviderSuspended.
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "t1", UserID: "alice", Tracker: "trakt", IsEnabled: true, SyncShows: true, SyncManga: true}); err != nil {
		t.Fatal(err)
	}
	err = d.Dispatch(ctx, &model.OutboxItem{ID: "t-manga", UserID: "alice", Tracker: "trakt", MediaType: "manga", MediaItemID: "anilist:1", EpisodeNumber: 1})
	if !errors.Is(err, contracts.ErrNotSupported) || errors.Is(err, contracts.ErrProviderSuspended) {
		t.Fatalf("expected ErrNotSupported (not suspended) for Trakt manga, got %v", err)
	}

	// Unknown tracker must return ErrNotSupported (not suspended).
	err = d.Dispatch(ctx, &model.OutboxItem{ID: "unk", UserID: "alice", Tracker: "nonexistent", MediaType: "anime", EpisodeNumber: 1})
	if !errors.Is(err, contracts.ErrNotSupported) || errors.Is(err, contracts.ErrProviderSuspended) {
		t.Fatalf("expected ErrNotSupported for unknown tracker, got %v", err)
	}
}

func TestStageAAuthRepositoryErrorIsNotSwallowedOrSuspended(t *testing.T) {
	db := followupDB(t)
	ctx := context.Background()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	mod := &stageACountingModule{id: "err-trk"}
	if err := d.Registry().RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `DROP TABLE user_tracker_auth`); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "db-err", UserID: "followup-user", Tracker: "err-trk", MediaType: "anime", EpisodeNumber: 1}
	err := d.Dispatch(ctx, item)
	if err == nil || errors.Is(err, contracts.ErrProviderSuspended) {
		t.Fatalf("expected non-suspended DB error, got %v", err)
	}
	if o, e := mod.counts(); o != 0 || e != 0 {
		t.Fatalf("module executed despite auth repository failure: %d/%d", o, e)
	}
	eligible, checkErr := d.IsEligible(ctx, item)
	if checkErr != nil || !eligible {
		t.Fatalf("IsEligible should let Dispatch surface auth DB error explicitly, got eligible=%t err=%v", eligible, checkErr)
	}
}

func TestStageASuspendedTasksDoNotStarveActiveProvidersAndResumeOnce(t *testing.T) {
	db := followupDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := db.CreateUser(ctx, &model.User{ID: "second-user", Username: "second-user", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	suspMod := &stageACountingModule{id: "susp-mod"}
	actMod := &stageACountingModule{id: "act-mod"}
	if err := d.Registry().RegisterTracker(suspMod); err != nil {
		t.Fatal(err)
	}
	if err := d.Registry().RegisterTracker(actMod); err != nil {
		t.Fatal(err)
	}

	// Queue 30 tasks (> Engine batchSize 20) for susp-mod (currently disabled).
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "s1", UserID: "followup-user", Tracker: "susp-mod", IsEnabled: false, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "a1", UserID: "second-user", Tracker: "act-mod", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}

	repo := outbox.NewRepository(db.SQLDB())
	for i := 1; i <= 30; i++ {
		at := time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC)
		it := &model.OutboxItem{
			ID: "susp-" + string(rune('a'+i/26)) + string(rune('a'+i%26)), IdempotencyKey: "susp-k-" + time.Duration(i).String(),
			UserID: "followup-user", Tracker: "susp-mod", MediaType: "anime",
			MediaItemID: "tvdb:100", TargetMediaID: "susp-mod:1", SeasonNumber: 1, EpisodeNumber: i,
		}
		if err := db.SavePlaybackObservation(ctx, it.ID, &model.PlaybackObservation{SourceKey: it.IdempotencyKey, WatchedAt: &at}); err != nil {
			t.Fatal(err)
		}
		if err := repo.Enqueue(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	// Enqueue active task AFTER the 30 suspended ones.
	later := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	actItem := &model.OutboxItem{
		ID: "active-after-30", IdempotencyKey: "active-after-30",
		UserID: "second-user", Tracker: "act-mod", MediaType: "anime",
		MediaItemID: "tvdb:200", TargetMediaID: "act-mod:2", SeasonNumber: 1, EpisodeNumber: 1,
	}
	if err := db.SavePlaybackObservation(ctx, actItem.ID, &model.PlaybackObservation{SourceKey: "active-k", WatchedAt: &later}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Enqueue(ctx, actItem); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET updated_at = datetime('now','-10 seconds')`); err != nil {
		t.Fatal(err)
	}

	// Verify FetchReadyEligible selects active item without starvation.
	ready, err := repo.FetchReadyEligible(ctx, 5, 0, d.IsEligible)
	if err != nil || len(ready) != 1 || ready[0].ID != "active-after-30" {
		t.Fatalf("FetchReadyEligible starved or wrong selection: %+v err=%v", ready, err)
	}

	// Start real Engine worker with fast completion of active item.
	engine := outbox.NewEngine(repo, d)
	engine.Start(ctx)
	defer engine.Stop()

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		st, err := db.GetOutboxItemByID(ctx, "active-after-30")
		if err != nil {
			t.Fatal(err)
		}
		if st != nil && st.Status == "completed" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	st, err := db.GetOutboxItemByID(ctx, "active-after-30")
	if err != nil || st == nil || st.Status != "completed" {
		t.Fatalf("active task starved by suspended queue: %+v err=%v", st, err)
	}
	if o, e := suspMod.counts(); o != 0 || e != 0 {
		t.Fatalf("suspended tracker opened/executed %d/%d times", o, e)
	}
	// Verify all 30 suspended items retained retry_count = 0 & status = 'pending'.
	var pendingZero int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT count(*) FROM sync_outbox WHERE tracker = 'susp-mod' AND status = 'pending' AND retry_count = 0`).Scan(&pendingZero); err != nil || pendingZero != 30 {
		t.Fatalf("suspended items modified: count=%d err=%v", pendingZero, err)
	}

	// Re-enable susp-mod: suspended items should process and complete once each!
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "s1", UserID: "followup-user", Tracker: "susp-mod", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var completed int
		_ = db.SQLDB().QueryRowContext(ctx, `SELECT count(*) FROM sync_outbox WHERE tracker = 'susp-mod' AND status = 'completed'`).Scan(&completed)
		if completed == 30 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	var completed int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT count(*) FROM sync_outbox WHERE tracker = 'susp-mod' AND status = 'completed'`).Scan(&completed); err != nil || completed != 30 {
		t.Fatalf("reactivated tasks completed=%d, want 30 (err=%v)", completed, err)
	}
	if _, e := suspMod.counts(); e != 30 {
		t.Fatalf("expected exact 30 executions after reactivation, got %d", e)
	}
}

func TestStageAPublicCatalogRemainsAvailableWhenAniListAccountDisabled(t *testing.T) {
	svc := catalog.NewSharedCatalogService(&mappings.Service{})
	db := followupDB(t)
	ctx := context.Background()
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "al", UserID: "followup-user", Tracker: "anilist", IsEnabled: false, SyncAnime: false}); err != nil {
		t.Fatal(err)
	}
	// Suspension of AniList writer must not block or fail public catalog lookup.
	_, err := svc.ResolveCrossIdentity(ctx, "anilist:1", "mal")
	if errors.Is(err, contracts.ErrProviderSuspended) {
		t.Fatalf("public catalog unexpectedly suspended when AniList user account was disabled: %v", err)
	}
}
