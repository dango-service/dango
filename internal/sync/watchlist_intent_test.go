package sync

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestDurableWatchlistDispatcherPreservesLocalChangesBeforeOpeningAccount(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "guard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "owner", Username: "owner", Enabled: true, PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	scope := model.WatchlistScope{UserID: "owner", Provider: "silo", ConnectionID: "source", ProfileID: "profile", ServerURL: "http://source.test"}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "source", UserID: "owner", ServerType: "silo", ServerURL: scope.ServerURL, RemoteUserID: "profile", WebhookSecret: "fixture", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	scan, err := db.BeginWatchlistScan(ctx, scope, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	e := model.WatchlistImportEntry{SourceEntryID: "anime", MediaType: "anime", Title: "Anime", IDs: []model.CatalogIdentity{{Provider: "anilist", ID: "200"}}, Targets: []model.WatchlistPlanTarget{{Tracker: "anilist", TargetID: "anilist:200"}}}
	if _, err := db.CommitWatchlistPage(ctx, scan, []model.WatchlistImportEntry{e}, "", false); err != nil {
		t.Fatal(err)
	}
	items, err := db.GetOutboxEvents(ctx, "owner", 10, 0)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	client := &http.Client{Transport: watchlistForbiddenTransport{t}}
	dispatcher := NewMultiDispatcher(db, []byte("01234567890123456789012345678901"), client, nil, nil, nil, nil)
	for _, update := range []string{"status='CURRENT',progress=1", "status='DROPPED'", "score=7", "repeats=1", "rewatching=1", "last_watched_at=CURRENT_TIMESTAMP"} {
		if _, err := db.SQLDB().Exec(`UPDATE library_entries SET status='PLANNING',progress=0,score=NULL,repeats=0,rewatching=0,last_watched_at=NULL`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQLDB().Exec(`UPDATE library_entries SET ` + update); err != nil {
			t.Fatal(err)
		}
		if err := dispatcher.Dispatch(ctx, &items[0]); !errors.Is(err, outbox.ErrSuperseded) {
			t.Fatal("local change was not protected before account access", update, err)
		}
	}
}

type watchlistForbiddenTransport struct{ t *testing.T }

func (f watchlistForbiddenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.t.Error("local supersession must not access a tracker")
	return nil, errors.New("forbidden tracker request")
}
