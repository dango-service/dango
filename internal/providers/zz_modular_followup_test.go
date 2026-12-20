package providers_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	jf "github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	plex "github.com/dango-service/dango/internal/providers/libraries/plex"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func followupDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "followup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.CreateUser(context.Background(), &model.User{ID: "followup-user", Username: "followup-user", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedAuditProviderAuth(t *testing.T, db *database.DB) {
	t.Helper()
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "audit-auth", UserID: "followup-user", Tracker: "audit-provider", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditModularFollowupMustPreserveBatchAndSourceDates(t *testing.T) {
	for _, dated := range []bool{false, true} {
		t.Run(fmt.Sprint(dated), func(t *testing.T) {
			db := followupDB(t)
			seedAuditProviderAuth(t, db)
			ctx := context.Background()
			d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
			mod := &auditTracker{result: contracts.SyncResult{Status: contracts.SyncApplied}}
			if err := d.Registry().RegisterTracker(mod); err != nil {
				t.Fatal(err)
			}
			at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
			var sourceDate *time.Time
			if dated {
				sourceDate = &at
			}
			item := &model.OutboxItem{ID: "batch", UserID: "followup-user", Tracker: "audit-provider", MediaType: "anime", MediaItemID: "tvdb:100", SeasonNumber: 2, EpisodeNumber: 2, CreatedAt: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
			if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "source-key", WatchedAt: sourceDate, Historical: true}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2, WatchedAt: sourceDate}}); err != nil {
				t.Fatal(err)
			}
			if err := d.Dispatch(ctx, item); err != nil {
				t.Fatal(err)
			}
			t.Logf("dated=%t request_date=%s source_date=%v batch_members=%d", dated, mod.seen.WatchedAt, sourceDate, len(mod.seen.BatchEpisodes))
			if len(mod.seen.BatchEpisodes) != 2 {
				t.Error("persisted historical batch was discarded")
			}
			if dated && !mod.seen.WatchedAt.Equal(at) {
				t.Error("source watched date was replaced with queue creation date")
			}
			if !dated && !mod.seen.WatchedAt.IsZero() {
				t.Error("unknown watched date was fabricated from queue creation date")
			}
		})
	}
}

func TestAuditModularFollowupMustTransportRating(t *testing.T) {
	db := followupDB(t)
	seedAuditProviderAuth(t, db)
	ctx := context.Background()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	mod := &auditTracker{result: contracts.SyncResult{Status: contracts.SyncApplied}}
	if err := d.Registry().RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingChange(ctx, "rating", 5.5, true); err != nil {
		t.Fatal(err)
	}
	if err := d.Dispatch(ctx, &model.OutboxItem{ID: "rating", UserID: "followup-user", Tracker: "audit-provider", MediaType: "rate_anime", MediaItemID: "anilist:209219", EpisodeNumber: 8}); err != nil {
		t.Fatal(err)
	}
	t.Logf("stored_score=5.5 request_score=%v", mod.seen.Score)
	if mod.seen.Score != 5.5 {
		t.Error("generic provider receives zero instead of the persisted rating")
	}
}

func TestAuditModularFollowupResolvedTargetMustSurviveEngineCompletion(t *testing.T) {
	db := followupDB(t)
	seedAuditProviderAuth(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	mod := &auditTracker{result: contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: "audit-provider:resolved-42"}}
	if err := d.Registry().RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	repo := outbox.NewRepository(db.SQLDB())
	item := &model.OutboxItem{ID: "resolved", IdempotencyKey: "resolved", UserID: "followup-user", Tracker: "audit-provider", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "unmapped", SeasonNumber: 1, EpisodeNumber: 8, MaxRetries: 5}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, "UPDATE sync_outbox SET updated_at = datetime('now','-10 seconds') WHERE id = ?", item.ID); err != nil {
		t.Fatal(err)
	}
	engine := outbox.NewEngine(repo, d)
	engine.Start(ctx)
	defer engine.Stop()
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		stored, err := db.GetOutboxItemByID(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored != nil && stored.Status == "completed" {
			t.Logf("status=%s persisted_target=%s", stored.Status, stored.TargetMediaID)
			if stored.TargetMediaID != "audit-provider:resolved-42" {
				t.Error("engine archived the unresolved DB target despite successful provider resolution")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("engine did not complete fixture within deadline")
}

func TestAuditModularFollowupLibrariesMustExcludeUnplayedItems(t *testing.T) {
	for _, module := range []contracts.LibraryModule{plex.NewModule(), jf.NewModule()} {
		t.Run(module.Describe().ID, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if module.Describe().ID == "plex" {
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"unplayed","type":"episode","viewCount":0}]}}`)
				} else {
					fmt.Fprint(w, `{"Items":[{"Id":"unplayed","Type":"Episode","UserData":{"Played":false}}],"TotalRecordCount":1}`)
				}
			}))
			defer server.Close()
			conn, err := module.OpenConnection(context.Background(), contracts.ConnectionBinding{ServerURL: server.URL, ProfileID: "profile"})
			if err != nil {
				t.Fatal(err)
			}
			page, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("unplayed_observations=%d", len(page.Observations))
			if len(page.Observations) != 0 {
				t.Error("unplayed item became a playback observation")
			}
		})
	}
}

func TestAuditModularFollowupNeedsReviewMustCreateActionableCandidate(t *testing.T) {
	db := followupDB(t)
	seedAuditProviderAuth(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	mod := &auditTracker{result: contracts.SyncResult{Status: contracts.SyncNeedsReview, ReviewReason: "confirm native identity"}}
	if err := d.Registry().RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	repo := outbox.NewRepository(db.SQLDB())
	item := &model.OutboxItem{ID: "review", IdempotencyKey: "review", UserID: "followup-user", Tracker: "audit-provider", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "audit-provider:42", SeasonNumber: 1, EpisodeNumber: 8, MaxRetries: 5}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, "UPDATE sync_outbox SET updated_at = datetime('now','-10 seconds') WHERE id = ?", item.ID); err != nil {
		t.Fatal(err)
	}
	engine := outbox.NewEngine(repo, d)
	engine.Start(ctx)
	defer engine.Stop()
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		stored, err := db.GetOutboxItemByID(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored != nil && stored.Status == "review" {
			candidates, err := db.GetReviews(ctx, item.UserID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("event_status=%s actionable_candidates=%d", stored.Status, len(candidates))
			if len(candidates) == 0 {
				t.Error("event is frozen for review without any candidate the user can approve or reject")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("engine did not transition fixture to review within deadline")
}
