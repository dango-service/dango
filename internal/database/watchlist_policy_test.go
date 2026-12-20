package database_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestWatchlistPolicyMigrationPreservesLegacyPlexAndNoNewSources(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	plex := watchlistScopeFixture(t, db, "owner", "plex", "legacy-plex")
	// Legacy Plex bindings may have a username without a numeric remote ID.
	if _, err := db.SQLDB().Exec(`UPDATE user_connections SET remote_user_id='',remote_username='Alice' WHERE id=?`, plex.ConnectionID); err != nil {
		t.Fatal(err)
	}
	plex.ProfileID = "Alice"
	silo := watchlistScopeFixture(t, db, "owner", "silo", "silo")
	for _, name := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: name, UserID: "owner", Tracker: name, IsEnabled: true, SyncAnime: true, AccessToken: "encrypted-fixture", ClientID: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	// Only remove the migration marker to represent an upgrade from phase 4.
	if _, err := db.SQLDB().Exec(`DELETE FROM system_settings WHERE key='watchlist_policies_v1'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := db.WatchlistPolicy(ctx, plex)
	if err != nil || !p.Enabled || !p.AnimeOnly || !reflect.DeepEqual(p.Trackers, []string{"anilist", "myanimelist", "simkl"}) {
		t.Fatal(p, err)
	}
	s, err := db.WatchlistPolicy(ctx, silo)
	if err != nil || s.Enabled || len(s.Trackers) != 0 {
		t.Fatal("Silo was implicitly activated", s, err)
	}
	p.Enabled = false
	tx, err := db.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.SaveWatchlistPolicyTx(ctx, tx, "owner", p); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err = db.WatchlistPolicy(ctx, plex)
	if err != nil || p.Enabled {
		t.Fatal("second startup re-enabled a user decision", p, err)
	}
	newPlex := watchlistScopeFixture(t, db, "owner", "plex", "new-plex")
	newPolicy, err := db.WatchlistPolicy(ctx, newPlex)
	if err != nil || newPolicy.Enabled {
		t.Fatal("new connection inherited a legacy source policy", newPolicy, err)
	}
}

func TestWatchlistPolicyCannotCombineAuthorityFromDifferentOrigins(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	a := watchlistScopeFixture(t, db, "owner", "silo", "a")
	b := watchlistScopeFixture(t, db, "owner", "future-list", "b")
	save := func(scope model.WatchlistScope, enabled bool) {
		t.Helper()
		p, err := db.WatchlistPolicy(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		p.Enabled = enabled
		p.Trackers = []string{"anilist"}
		tx, err := db.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.SaveWatchlistPolicyTx(ctx, tx, "owner", p); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	save(a, true)
	save(b, false)
	e := watchlistEntry("anime", "anime", "anilist", "200")
	e.Targets = []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}
	commitList(t, db, a, e)
	commitList(t, db, b, e)
	var event string
	if err := db.SQLDB().QueryRow(`SELECT event_id FROM watchlist_intents`).Scan(&event); err != nil {
		t.Fatal(err)
	}
	// A is enabled but its intent was removed. B has a valid intent but is
	// disabled. Neither may borrow the other's permission to write.
	if _, err := db.SQLDB().Exec(`UPDATE watchlist_origins SET decision='approved',import_entry=json_set(import_entry,'$.State','removed') WHERE connection_id='a'`); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.WatchlistIntentEligible(ctx, event); err != nil || !eligible {
		t.Fatal(eligible, err)
	}
	if enabled, err := db.WatchlistIntentPolicyEnabled(ctx, event); err != nil || enabled {
		t.Fatal("different origins combined into write authority", enabled, err)
	}
	save(b, true)
	if enabled, err := db.WatchlistIntentPolicyEnabled(ctx, event); err != nil || !enabled {
		t.Fatal("valid independent source could not resume", enabled, err)
	}
}
