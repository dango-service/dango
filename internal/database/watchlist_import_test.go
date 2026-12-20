package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func watchlistScopeFixture(t *testing.T, db *database.DB, user, provider, connection string) model.WatchlistScope {
	t.Helper()
	ctx := context.Background()
	var count int
	if err := db.SQLDB().QueryRow(`SELECT COUNT(*) FROM users WHERE id=?`, user).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, DisplayName: user, Enabled: true, PasswordHash: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	scope := model.WatchlistScope{UserID: user, Provider: provider, ConnectionID: connection, ProfileID: connection + "-profile", ServerURL: "http://source.test"}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: connection, UserID: user, ServerType: provider, ServerURL: scope.ServerURL, RemoteUserID: scope.ProfileID, WebhookSecret: connection, AllowedLibs: "[]", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	return scope
}

func watchlistEntry(native, kind, provider, id string) model.WatchlistImportEntry {
	return model.WatchlistImportEntry{SourceEntryID: native, MediaType: kind, Title: "Title " + native, Year: 2026, IDs: []model.CatalogIdentity{{Provider: provider, ID: id}}, State: "active", Payload: `{"AddedAt":"2026-01-01T00:00:00Z"}`}
}

func commitList(t *testing.T, db *database.DB, scope model.WatchlistScope, entries ...model.WatchlistImportEntry) model.WatchlistImportResult {
	t.Helper()
	ctx := context.Background()
	scan, err := db.BeginWatchlistScan(ctx, scope, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.CommitWatchlistPage(ctx, scan, entries, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseWatchlistScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	return r
}

func listCount(t *testing.T, db *database.DB, table string) int {
	t.Helper()
	var count int
	if err := db.SQLDB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestDurableWatchlistLocalOnlyTypedIdentityAndSourceMigration(t *testing.T) {
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	movie := watchlistEntry("external:movie:100", "movie", "tmdb", "100")
	show := watchlistEntry("external:series:100", "show", "tmdb", "100")
	r := commitList(t, db, scope, movie, show)
	if r.Created != 2 || r.Queued != 0 {
		t.Fatal(r)
	}
	movie.SourceEntryID = "available:native-film"
	movie.SourceItemID = "native-film"
	movie.Title = "Localized new title"
	movie.Payload = `{"AddedAt":"2026-02-01T01:02:03Z"}`
	if r := commitList(t, db, scope, movie); r.Created != 0 || r.Queued != 0 {
		t.Fatal(r)
	}
	other := watchlistScopeFixture(t, db, "owner", "future-list", "future-1")
	if r := commitList(t, db, other, movie); r.Created != 0 {
		t.Fatal(r)
	}
	if listCount(t, db, "library_entries") != 2 || listCount(t, db, "watchlist_origins") != 4 || listCount(t, db, "watchlist_works") != 2 {
		t.Fatal("typed identities/provenance were merged or duplicated")
	}
	var planning int
	if err := db.SQLDB().QueryRow(`SELECT COUNT(*) FROM library_entries WHERE status='PLANNING' AND progress=0 AND score IS NULL AND started_at IS NULL AND last_watched_at IS NULL`).Scan(&planning); err != nil || planning != 2 {
		t.Fatal(planning, err)
	}
	second := watchlistScopeFixture(t, db, "second-owner", "silo", "silo-2")
	if r := commitList(t, db, second, movie); r.Created != 1 {
		t.Fatal("user scopes collapsed", r)
	}
}

func TestDurableWatchlistPreservesLegacyStateAndRejectsTitleOnlyMatches(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	_, err := db.SQLDB().Exec(`INSERT INTO library_entries(id,user_id,media_type,title,year,status,progress,score,started_at,finished_at,repeats,rewatching,total_volumes,tmdb_id) VALUES('legacy','owner','movie','Same title',2026,'COMPLETED',1,9,'2025-01-01','2025-01-02',3,1,8,'100')`)
	if err != nil {
		t.Fatal(err)
	}
	e := watchlistEntry("film", "movie", "tmdb", "100")
	e.Title = "Same title"
	if r := commitList(t, db, scope, e); r.Created != 0 || r.Queued != 0 {
		t.Fatal(r)
	}
	var status string
	var progress, repeats, volumes, rewatching int
	var score float64
	if err := db.SQLDB().QueryRow(`SELECT status,progress,score,repeats,total_volumes,rewatching FROM library_entries WHERE id='legacy'`).Scan(&status, &progress, &score, &repeats, &volumes, &rewatching); err != nil {
		t.Fatal(err)
	}
	if status != "COMPLETED" || progress != 1 || score != 9 || repeats != 3 || volumes != 8 || rewatching != 1 {
		t.Fatal("existing user state changed")
	}
	e.SourceEntryID = "other-film"
	e.IDs[0].ID = "200"
	if r := commitList(t, db, scope, e); r.Reviews != 1 || r.Created != 0 {
		t.Fatal(r)
	}
	if r := commitList(t, db, scope, e); r.Reviews != 0 {
		t.Fatal("review duplicated", r)
	}
	reviews, err := db.GetReviews(ctx, "owner")
	if err != nil || len(reviews) != 1 || !database.IsWatchlistImportReview(&reviews[0]) {
		t.Fatal(reviews, err)
	}
	if listCount(t, db, "library_entries") != 1 {
		t.Fatal("title fallback imported an unrelated film")
	}
}

func TestDurableWatchlistReviewApprovalRejectionAndLocalTombstones(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	e := watchlistEntry("external-film", "movie", "tmdb", "100")
	e.State = "needs_review"
	if r := commitList(t, db, scope, e); r.Reviews != 1 {
		t.Fatal(r)
	}
	reviews, _ := db.GetReviews(ctx, "owner")
	if err := db.RejectWatchlistImport(ctx, "owner", reviews[0].ID); err != nil {
		t.Fatal(err)
	}
	e.SourceEntryID = "available-film"
	if r := commitList(t, db, scope, e); r.Reviews != 0 || r.Created != 0 {
		t.Fatal("source rejection resurrected after arrival", r)
	}
	other := watchlistScopeFixture(t, db, "owner", "silo", "silo-2")
	e.State = "active"
	if r := commitList(t, db, other, e); r.Created != 1 {
		t.Fatal("rejection escaped its source scope", r)
	}
	var localID string
	db.SQLDB().QueryRow(`SELECT id FROM library_entries LIMIT 1`).Scan(&localID)
	if err := db.DeleteLibraryEntry(ctx, "owner", localID); err != nil {
		t.Fatal(err)
	}
	e.SourceEntryID = "new-native-id"
	if r := commitList(t, db, other, e); r.Created != 0 {
		t.Fatal("local removal resurrected", r)
	}
	if listCount(t, db, "library_entries") != 0 {
		t.Fatal("local tombstone lost")
	}
	unknown := watchlistEntry("no-id", "show", "", "")
	unknown.IDs = nil
	if r := commitList(t, db, scope, unknown); r.Reviews != 1 {
		t.Fatal(r)
	}
	reviews, _ = db.GetReviews(ctx, "owner")
	if len(reviews) != 1 {
		t.Fatal(reviews)
	}
	unknown.IDs = []model.CatalogIdentity{{Provider: "tmdb", ID: "300"}}
	unknown.State = "active"
	r, err := db.ApproveWatchlistImport(ctx, "owner", reviews[0].ID, unknown, "")
	if err != nil || r.Created != 1 {
		t.Fatal(r, err)
	}
	if r := commitList(t, db, scope, unknown); r.Created != 0 || r.Reviews != 0 {
		t.Fatal("approved decision was lost", r)
	}
	var accepted string
	if err := db.SQLDB().QueryRow(`SELECT approved_entry FROM watchlist_origins WHERE source_entry_id='no-id'`).Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	var selected model.WatchlistImportEntry
	if json.Unmarshal([]byte(accepted), &selected) != nil || selected.IDs[0].ID != "300" {
		t.Fatal(accepted)
	}
}

func TestDurableWatchlistAtomicPageRollbackAndRetry(t *testing.T) {
	for _, point := range []string{"origin", "intent", "cursor", "review"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			db := newTestDB(t)
			scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
			scan, err := db.BeginWatchlistScan(ctx, scope, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			statement := map[string]string{"origin": "BEFORE UPDATE ON watchlist_origins", "intent": "BEFORE INSERT ON watchlist_intents", "cursor": "BEFORE UPDATE OF cursor ON watchlist_scans", "review": "BEFORE INSERT ON user_reviews"}[point]
			if _, err := db.SQLDB().Exec(`CREATE TRIGGER deny_page ` + statement + ` BEGIN SELECT RAISE(ABORT,'audit page denied'); END`); err != nil {
				t.Fatal(err)
			}
			e := watchlistEntry("anime", "anime", "anilist", "200")
			e.Targets = []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}
			entries := []model.WatchlistImportEntry{e}
			if point == "review" {
				unknown := watchlistEntry("unknown", "show", "", "")
				unknown.IDs = nil
				entries = append(entries, unknown)
			}
			r, err := db.CommitWatchlistPage(ctx, scan, entries, "next", true)
			if err == nil || r.Created != 0 || r.Queued != 0 {
				t.Fatal("partial persistence reported success", r, err)
			}
			for _, table := range []string{"library_entries", "watchlist_origins", "watchlist_intents", "sync_outbox", "watchlist_scan_cursors", "user_reviews"} {
				if listCount(t, db, table) != 0 {
					t.Fatal("failed page leaked rows", table)
				}
			}
			var cursor string
			db.SQLDB().QueryRow(`SELECT cursor FROM watchlist_scans`).Scan(&cursor)
			if cursor != "" || scan.Cursor != "" {
				t.Fatal("failed page advanced cursor")
			}
			if _, err := db.SQLDB().Exec(`DROP TRIGGER deny_page`); err != nil {
				t.Fatal(err)
			}
			r, err = db.CommitWatchlistPage(ctx, scan, entries, "next", true)
			if err != nil || r.Created != 1 || r.Queued != 1 {
				t.Fatal(r, err)
			}
		})
	}
}

func TestDurableWatchlistRestartLeaseAndPageCycle(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "watchlist.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	scan, err := db.BeginWatchlistScan(ctx, scope, "config-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginWatchlistScan(ctx, scope, "config-a"); !errors.Is(err, database.ErrWatchlistBusy) {
		t.Fatal("concurrent scanner acquired source", err)
	}
	e := watchlistEntry("first", "movie", "tmdb", "100")
	if _, err := db.CommitWatchlistPage(ctx, scan, []model.WatchlistImportEntry{e}, "page-2", true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseWatchlistScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resumed, err := db.BeginWatchlistScan(ctx, scope, "config-a")
	if err != nil || resumed.Cursor != "page-2" {
		t.Fatal(resumed, err)
	}
	if _, err := db.CommitWatchlistPage(ctx, resumed, []model.WatchlistImportEntry{e}, "page-3", true); err == nil {
		t.Fatal("repeated page changed cursor indefinitely")
	}
	if resumed.Cursor != "page-2" {
		t.Fatal("cycle failure advanced cursor")
	}
	db.ReleaseWatchlistScan(ctx, resumed)
	changed, err := db.BeginWatchlistScan(ctx, scope, "config-b")
	if err != nil || changed.Cursor != "" {
		t.Fatal("configuration change reused stale cursor", changed, err)
	}
	if _, err := db.CommitWatchlistPage(ctx, scan, nil, "stale", true); !errors.Is(err, database.ErrWatchlistBusy) {
		t.Fatal("stale writer committed", err)
	}
	if _, err := db.CommitWatchlistPage(ctx, changed, nil, "", false); err != nil {
		t.Fatal(err)
	}
	if listCount(t, db, "library_entries") != 1 {
		t.Fatal("restart/config change deleted imported content")
	}
}

func TestDurableWatchlistIntentDedupUndoAndLocalDispatchGuard(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	e := watchlistEntry("first", "anime", "anilist", "200")
	e.Targets = []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}
	if r := commitList(t, db, scope, e); r.Queued != 1 {
		t.Fatal(r)
	}
	var event, local string
	if err := db.SQLDB().QueryRow(`SELECT event_id FROM watchlist_intents`).Scan(&event); err != nil {
		t.Fatal(err)
	}
	db.SQLDB().QueryRow(`SELECT id FROM library_entries`).Scan(&local)
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || !eligible {
		t.Fatal(eligible, err)
	}
	for _, update := range []string{"status='CURRENT',progress=1", "status='DROPPED'", "score=7", "started_at='2026-01-01'"} {
		if _, err := db.SQLDB().Exec(`UPDATE library_entries SET status='PLANNING',progress=0,score=NULL,started_at=NULL`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQLDB().Exec(`UPDATE library_entries SET ` + update); err != nil {
			t.Fatal(err)
		}
		if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || eligible {
			t.Fatal("local user state was eligible for planning", update, eligible, err)
		}
	}
	if err := db.MarkEventUndone(ctx, event); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`UPDATE library_entries SET status='PLANNING',progress=0,score=NULL,started_at=NULL`); err != nil {
		t.Fatal(err)
	}
	e.SourceEntryID = "available"
	other := watchlistScopeFixture(t, db, "owner", "future-list", "future-1")
	if r := commitList(t, db, other, e); r.Queued != 0 {
		t.Fatal("undone plan resurrected from another source", r)
	}
	if listCount(t, db, "watchlist_intents") != 1 || listCount(t, db, "sync_outbox") != 0 {
		t.Fatal("intent retention failed")
	}
	if err := db.DeleteLibraryEntry(ctx, "owner", local); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || eligible {
		t.Fatal("removed local entry remained eligible", eligible, err)
	}
}

func TestDurableWatchlistSchemaUpgradeAndSecondOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	// Simulate a database predating these additive tables, retaining its user,
	// connection and all old library data.
	if _, err := db.SQLDB().Exec(`DROP TRIGGER watchlist_local_removal`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"watchlist_scan_cursors", "watchlist_scans", "watchlist_origins", "watchlist_rejections", "watchlist_intents", "watchlist_identities", "watchlist_works"} {
		if _, err := db.SQLDB().Exec(`DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	for n := 0; n < 2; n++ {
		db, err = database.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		r := commitList(t, db, scope, watchlistEntry("film", "movie", "tmdb", "100"))
		if r.Created != 1-n {
			t.Fatal(fmt.Sprintf("open %d: %+v", n, r))
		}
		db.Close()
	}
}

func TestDurableWatchlistAdoptsLegacyPendingCompletedAndUndonePlans(t *testing.T) {
	for _, status := range []string{"pending", "completed", "undone"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			db := newTestDB(t)
			scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
			table := "sync_timeline"
			if status == "pending" {
				table = "sync_outbox"
			}
			_, err := db.SQLDB().Exec(`INSERT INTO `+table+`(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,season_number,episode_number,status) VALUES('legacy','plex-watchlist:owner:anilist:200','owner','anilist','plan_anime','anilist:200','anilist:200','Legacy',1,0,?)`, status)
			if err != nil {
				t.Fatal(err)
			}
			e := watchlistEntry("new-source", "anime", "anilist", "200")
			e.Targets = []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}
			if r := commitList(t, db, scope, e); r.Queued != 0 || r.Created != 1 {
				t.Fatal("legacy operation resurrected", r)
			}
			var event string
			if err := db.SQLDB().QueryRow(`SELECT event_id FROM watchlist_intents`).Scan(&event); err != nil || event != "legacy" {
				t.Fatal(event, err)
			}
			if _, err := db.SQLDB().Exec(`DELETE FROM ` + table); err != nil {
				t.Fatal(err)
			}
			if r := commitList(t, db, scope, e); r.Queued != 0 {
				t.Fatal("legacy tombstone disappeared after retention", r)
			}
			if eligible, err := db.WatchlistIntentEligible(ctx, "legacy"); err != nil || !eligible {
				t.Fatal(eligible, err)
			}
		})
	}
}

func TestDurableWatchlistRejectsContradictoryAliasesAndScopeChange(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	a := watchlistEntry("first", "movie", "tmdb", "100")
	a.IDs = append(a.IDs, model.CatalogIdentity{Provider: "imdb", ID: "tt001"})
	b := watchlistEntry("second", "movie", "tmdb", "200")
	b.IDs = append(b.IDs, model.CatalogIdentity{Provider: "imdb", ID: "tt002"})
	commitList(t, db, scope, a, b)
	conflict := watchlistEntry("conflict", "movie", "tmdb", "100")
	conflict.IDs = append(conflict.IDs, model.CatalogIdentity{Provider: "imdb", ID: "tt002"})
	if r := commitList(t, db, scope, conflict); r.Reviews != 1 || r.Created != 0 || r.Queued != 0 {
		t.Fatal(r)
	}
	if listCount(t, db, "library_entries") != 2 || listCount(t, db, "watchlist_works") != 2 {
		t.Fatal("conflict mutated canonical identities")
	}
	scan, err := db.BeginWatchlistScan(ctx, scope, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`UPDATE user_connections SET remote_user_id='different-profile' WHERE id=?`, scope.ConnectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CommitWatchlistPage(ctx, scan, []model.WatchlistImportEntry{watchlistEntry("stale", "movie", "tmdb", "300")}, "", false); err == nil {
		t.Fatal("source profile changed during scan but data still committed")
	}
	if listCount(t, db, "library_entries") != 2 {
		t.Fatal("stale binding imported data")
	}
}

func TestDurableWatchlistSourcePlaybackEvidenceStopsPendingPlan(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	e := watchlistEntry("external", "anime", "anilist", "200")
	e.Targets = []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}
	if r := commitList(t, db, scope, e); r.Queued != 1 {
		t.Fatal(r)
	}
	var event string
	if err := db.SQLDB().QueryRow(`SELECT event_id FROM watchlist_intents`).Scan(&event); err != nil {
		t.Fatal(err)
	}
	// The item arrives in the available list with positive playback evidence,
	// before a separate playback scan has updated local progress.
	e.SourceEntryID = "available"
	e.HasPlayback = true
	if r := commitList(t, db, scope, e); r.Created != 0 || r.Queued != 0 || r.Skipped != 1 {
		t.Fatal(r)
	}
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || eligible {
		t.Fatal("source activity did not supersede a pending plan", eligible, err)
	}
	e.HasPlayback = false
	if r := commitList(t, db, scope, e); r.Queued != 0 || r.Skipped != 1 {
		t.Fatal("unknown/false evidence erased known playback", r)
	}
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || eligible {
		t.Fatal(eligible, err)
	}
	other := watchlistEntry("already-watched", "movie", "tmdb", "300")
	other.HasPlayback = true
	if r := commitList(t, db, scope, other); r.Created != 0 {
		t.Fatal(r)
	}
	other.SourceEntryID = "other-list"
	other.HasPlayback = false
	if r := commitList(t, db, scope, other); r.Created != 0 {
		t.Fatal("watched item was later planned without new evidence", r)
	}
}

func TestDurableWatchlistPendingPlanRequiresUncontestedSourceIntent(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	scope := watchlistScopeFixture(t, db, "owner", "silo", "silo-1")
	e := watchlistEntry("anime", "anime", "anilist", "200")
	e.Targets = []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}
	commitList(t, db, scope, e)
	var event string
	if err := db.SQLDB().QueryRow(`SELECT event_id FROM watchlist_intents`).Scan(&event); err != nil {
		t.Fatal(err)
	}
	e.State = "needs_review"
	if r := commitList(t, db, scope, e); r.Reviews != 1 {
		t.Fatal(r)
	}
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || eligible {
		t.Fatal("conflicting source evidence left pending plan authorized", eligible, err)
	}
	other := watchlistScopeFixture(t, db, "owner", "future-list", "future-1")
	e.State = "active"
	commitList(t, db, other, e)
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || !eligible {
		t.Fatal("independent verified source intention was lost", eligible, err)
	}
}
