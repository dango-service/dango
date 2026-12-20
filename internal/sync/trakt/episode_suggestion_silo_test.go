package trakt

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestSiloSourceCatalogUsesEpisodeIDsAndNeverClaimsCanonicalCompleteness(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "silo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "user", Username: "user", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("silo-catalog-test")
	cipher, err := crypto.Encrypt("sa_fixture", key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Profile-Id") != "profile" || r.Header.Get("Authorization") != "Bearer sa_fixture" {
			t.Error("source profile lost")
		}
		switch r.URL.Path {
		case "/api/v2/catalog/items/ep3":
			fmt.Fprint(w, `{"content_id":"ep3","type":"episode","series_id":"series","season_number":2,"episode_number":3}`)
		case "/api/v2/catalog/items/series":
			fmt.Fprint(w, `{"content_id":"series","type":"series","title":"Serie en español","tvdb_id":"100"}`)
		case "/api/v2/catalog/series/series/seasons":
			fmt.Fprint(w, `{"items":[{"season_number":2,"episode_count":12}]}`)
		case "/api/v2/catalog/series/series/seasons/2/episodes":
			if r.URL.Query().Get("library_id") != "lib" {
				t.Error("catalog library scope lost")
			}
			fmt.Fprint(w, `{"items":[{"content_id":"ep1","season_number":2,"episode_number":1,"title":"Primero","tvdb_id":"101"},{"content_id":"ep2","season_number":2,"episode_number":2,"title":"Segundo","tvdb_id":"102"},{"content_id":"ep3","season_number":2,"episode_number":3,"title":"Tercero","tvdb_id":"103"}]}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	conn := &model.MediaConnection{ID: "conn", UserID: user.ID, ServerType: "silo", ServerURL: srv.URL, ServerToken: cipher, RemoteUserID: "profile", AllowedLibs: `["lib"]`, IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "event", UserID: user.ID, MediaType: "anime", MediaItemID: "tvdb:100", SeasonNumber: 2, EpisodeNumber: 3}
	if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "silo:conn:profile:lib:ep3", Historical: true}); err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{db: db, encKey: key, httpClient: srv.Client()}
	cat, provider, err := d.sourceEpisodeCatalogWithMetadata(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	if provider != "silo" || len(cat.Episodes) != 3 || cat.Coverage != CoveragePartial || cat.Seasons[2].IsDefinitive {
		t.Fatalf("local source coverage overstated: %+v", cat)
	}
	if cat.Episodes[0].IDs["tvdb"] != "101" || cat.Episodes[0].IsComplete {
		t.Fatal("episode IDs lost or local prefix declared complete")
	}
	target := []catalogEpisode{{Season: 1, Number: 13, Title: "First", IDs: map[string]string{"tvdb": "101"}}, {Season: 1, Number: 14, Title: "Second", IDs: map[string]string{"tvdb": "102"}}, {Season: 1, Number: 15, Title: "Third", IDs: map[string]string{"tvdb": "103"}}}
	suggestion := suggestEpisodeBlock(cat.Episodes, target, 2, 3, cat)
	if suggestion == nil || suggestion.Offset != 12 || suggestion.TargetSeason != 1 {
		t.Fatalf("native Silo IDs did not establish S2->S1+12: %+v", suggestion)
	}
}
