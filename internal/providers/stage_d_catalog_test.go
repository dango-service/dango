package providers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/builtin"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
	maladapter "github.com/dango-service/dango/internal/providers/trackers/mal"
	simkladapter "github.com/dango-service/dango/internal/providers/trackers/simkl"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestStageDSharedCatalogAnonymousLookupAndCache(t *testing.T) {
	var hits atomic.Int32
	aniServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("catalog lookup must be anonymous, got Authorization=%q", got)
		}
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":         202986,
					"idMal":      189030,
					"seasonYear": 2024,
					"title": map[string]any{
						"romaji":  "Catalog Romaji",
						"english": "Catalog English",
						"native":  "カタログイン",
					},
					"synonyms": []string{"Alt Synonym"},
				},
			},
		})
	}))
	defer aniServer.Close()

	svc := catalog.NewSharedCatalogServiceWithClient(nil, aniServer.Client(), goanilist.WithBaseURL(aniServer.URL))
	ctx := context.Background()

	rec1, err := svc.LookupRecord(ctx, "anilist:202986", "manga")
	if err != nil {
		t.Fatalf("LookupRecord: %v", err)
	}
	if rec1.MALID != 189030 || rec1.EnglishTitle != "Catalog English" || rec1.Year != 2024 {
		t.Fatalf("unexpected CatalogRecord: %+v", rec1)
	}

	// Second lookup and cross-identity resolution should reuse cache
	rec2, err := svc.LookupRecord(ctx, "anilist:202986", "manga")
	if err != nil || rec2.MALID != 189030 {
		t.Fatalf("cached LookupRecord mismatch: %+v err=%v", rec2, err)
	}
	resolved, err := svc.ResolveCrossIdentity(ctx, "anilist:202986", "myanimelist")
	if err != nil || resolved != "189030" {
		t.Fatalf("ResolveCrossIdentity = %q err=%v", resolved, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 anonymous HTTP request (cached thereafter), got %d", hits.Load())
	}
}

func TestStageDMALAndSIMKLConsumeInjectedCatalogWithoutAniListAccount(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "stage_d.db"))
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	if err := db.CreateUser(ctx, &model.User{ID: "u-stage-d", Username: "staged", PasswordHash: "hash"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Explicitly enable only MAL & SIMKL — zero AniList user account/sync configured!
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "mal-auth", UserID: "u-stage-d", Tracker: "myanimelist", AccessToken: "mal-tok",
		IsEnabled: true, SyncAnime: true, SyncManga: true,
	}); err != nil {
		t.Fatalf("UpsertTrackerAuth mal: %v", err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "simkl-auth", UserID: "u-stage-d", Tracker: "simkl", AccessToken: "simkl-tok", ClientID: "simkl-cid",
		IsEnabled: true, SyncAnime: true, SyncShows: true,
	}); err != nil {
		t.Fatalf("UpsertTrackerAuth simkl: %v", err)
	}

	var catalogHits atomic.Int32
	aniCatalogServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalogHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":         881122,
					"idMal":      776655,
					"seasonYear": 2025,
					"title": map[string]any{
						"romaji":  "Injected Official Romaji",
						"english": "Injected Official English",
					},
					"synonyms": []string{"Official Alt"},
				},
			},
		})
	}))
	defer aniCatalogServer.Close()

	var malUpdated bool
	malServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manga/776655":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 776655, "title": "Injected Official Romaji", "num_chapters": 50, "status": "currently_publishing",
			})
		case "/manga/776655/my_list_status":
			malUpdated = true
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "reading", "num_chapters_read": 4})
		default:
			t.Errorf("unexpected MAL request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer malServer.Close()

	var simklSearchedQuery string
	var simklSynced bool
	simklServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/redirect":
			http.NotFound(w, r)
		case r.URL.Path == "/search/id":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.URL.Path == "/search/anime":
			simklSearchedQuery = r.URL.Query().Get("q")
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"title": "Injected Official Romaji", "year": 2025, "type": "anime", "ids": map[string]any{"simkl": 443322}},
			})
		case r.URL.Path == "/sync/all-items/anime/443322" || r.URL.Path == "/sync/all-items/shows/443322":
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.URL.Path == "/sync/history":
			simklSynced = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"added": map[string]any{"shows": 1},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer simklServer.Close()

	mappingsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mappingsDir, "mappings"), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:1:s1":{"anilist:1":{"1-12":"1-12"}}}`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	mappingsSvc := mappings.NewService(mappingsDir, nil)

	reg := registry.New()
	mods, err := builtin.RegisterBuiltinTrackers(
		reg, db, nil, http.DefaultClient, mappingsSvc,
		[]goanilist.ClientOption{goanilist.WithBaseURL(aniCatalogServer.URL)},
		[]gomal.ClientOption{gomal.WithBaseURL(malServer.URL)},
		nil,
		[]gosimkl.ClientOption{gosimkl.WithBaseURL(simklServer.URL)},
	)
	if err != nil {
		t.Fatalf("RegisterBuiltinTrackers: %v", err)
	}
	if mods.Catalog == nil {
		t.Fatal("expected BuiltinModules.Catalog to be initialized")
	}

	// Verify MAL module uses injected SharedCatalogService for AniList manga cross-lookup
	malAcc, err := mods.MAL.OpenAccount(ctx, contracts.AccountBinding{
		UserID: "u-stage-d", Provider: "myanimelist", AccountID: "mal-auth", AccessToken: "mal-tok", Enabled: true,
	})
	if err != nil {
		t.Fatalf("MAL OpenAccount: %v", err)
	}
	malRes, err := malAcc.Execute(ctx, contracts.SyncRequest{
		EventID: "mal-stage-d", IdempotencyKey: "mal-stage-d", UserID: "u-stage-d",
		MediaType: "manga", MediaItemID: "anilist:881122", TargetMediaID: "unmapped",
		SeriesTitle: "Localized Unrecognized Title", EpisodeNumber: 4,
	})
	if err != nil || malRes.Status != contracts.SyncApplied || !malUpdated {
		t.Fatalf("MAL execution via SharedCatalogService failed: res=%+v err=%v updated=%v", malRes, err, malUpdated)
	}

	// Verify SIMKL module uses injected SharedCatalogService for official titles without AniList account
	simklAcc, err := mods.Simkl.OpenAccount(ctx, contracts.AccountBinding{
		UserID: "u-stage-d", Provider: "simkl", AccountID: "simkl-auth", AccessToken: "simkl-tok", ClientID: "simkl-cid", Enabled: true,
	})
	if err != nil {
		t.Fatalf("SIMKL OpenAccount: %v", err)
	}
	simklRes, err := simklAcc.Execute(ctx, contracts.SyncRequest{
		EventID: "simkl-stage-d", IdempotencyKey: "simkl-stage-d", UserID: "u-stage-d",
		MediaType: "anime", MediaItemID: "local:anime-881122", TargetMediaID: "anilist:881122",
		SeriesTitle: "Localized Plex Title", SeasonNumber: 1, EpisodeNumber: 2,
	})
	// Even without an AniList account, SIMKL consumes SharedCatalogService's official titles
	// ("Injected Official Romaji" / "Official Alt") to match candidate simkl:443322 for review.
	if simklRes.RemoteID != "simkl:443322" || simklSearchedQuery == "" || catalogHits.Load() == 0 {
		t.Fatalf("SIMKL execution via SharedCatalogService failed: res=%+v err=%v synced=%v query=%q hits=%d", simklRes, err, simklSynced, simklSearchedQuery, catalogHits.Load())
	}

	// Also assert direct NewModule constructors accept contracts.CatalogService cleanly
	_ = maladapter.NewModule(db, nil, nil, mods.Catalog)
	_ = simkladapter.NewModule(db, nil, nil, mods.Catalog)
}
