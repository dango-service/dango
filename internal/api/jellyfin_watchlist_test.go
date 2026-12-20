package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-plex"
)

func jellyfinWatchlistFixture(t *testing.T, srv *Server, user *model.User) {
	t.Helper()
	plexWatchlistFixture(t, srv, user) // Reuse mappings and connected trackers.
	if err := srv.db.DeleteConnection(context.Background(), "plex-watchlist", user.ID); err != nil {
		t.Fatal(err)
	}
	key, err := crypto.Encrypt("jellyfin-fixture-key", srv.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "jellyfin-favorites", UserID: user.ID, ServerType: "jellyfin",
		IsActive: true, ServerURL: "http://jellyfin.fixture", ServerToken: key, RemoteUserID: "alice-id", RemoteUsername: "alice", WebhookSecret: "jellyfin-favorites-secret", AllowedLibs: `["anime-library"]`}); err != nil {
		t.Fatal(err)
	}
}

func TestJellyfinFavoriteCreatesMissingPlanWithoutPlayback(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()
	jellyfinWatchlistFixture(t, srv, user)
	result, err := srv.syncWatchlists(context.Background(), user)
	if err != nil || result.Checked != 0 || result.Queued != 0 {
		t.Fatalf("Jellyfin Favorites watchlist sync must remain disabled: result=%+v err=%v", result, err)
	}
	events, err := db.GetOutboxEvents(context.Background(), user.ID, 10, 0)
	if err != nil || len(events) != 0 {
		t.Fatalf("Jellyfin Favorites created unexpected events: %+v, %v", events, err)
	}
}

func TestJellyfinFavoritesRespectActivityAndLibraryRouting(t *testing.T) {
	srv, db, user, _ := setupTestServer(t)
	defer db.Close()
	jellyfinWatchlistFixture(t, srv, user)
	result, err := srv.syncWatchlists(context.Background(), user)
	if err != nil || result.Queued != 0 || result.Checked != 0 {
		t.Fatalf("Jellyfin Favorites must not import plans: %+v, %v", result, err)
	}
}

func TestWatchlistPreservesAllLocalStates(t *testing.T) {
	for _, status := range []string{"CURRENT", "COMPLETED", "PAUSED", "DROPPED"} {
		for _, source := range []string{"plex-watchlist", "jellyfin-watchlist"} {
			t.Run(source+"/"+status, func(t *testing.T) {
				srv, db, user, _ := setupTestServer(t)
				defer db.Close()
				plexWatchlistFixture(t, srv, user)
				ani, mal := 200, 300
				entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Mapped anime", AniListID: &ani, MALID: &mal, Status: status}
				if err := db.UpsertLibraryEntry(context.Background(), entry); err != nil {
					t.Fatal(err)
				}
				metadata := plex.MetadataItem{Title: entry.Title}
				queued, err := srv.enqueueWatchlistAnime(context.Background(), user.ID, metadata, watchlistAnimeIDs{AniList: ani, MAL: mal, Simkl: 400}, source, nil)
				if err != nil || queued != 0 {
					t.Fatalf("replaced local status %s: queued=%d err=%v", status, queued, err)
				}
				stored, _ := db.GetLibraryEntryByID(context.Background(), user.ID, entry.ID)
				encoded, _ := json.Marshal(stored)
				if stored.Status != status || stored.Progress != 0 {
					t.Fatalf("existing state changed: %s", encoded)
				}
			})
		}
	}
}
