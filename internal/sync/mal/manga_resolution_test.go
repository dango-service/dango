package mal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/catalog"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestResolveMangaIDUsesAniListMappingBeforeLocalTitle(t *testing.T) {
	for _, listingExists := range []bool{true, false} {
		t.Run(map[bool]string{true: "catalog match", false: "no MAL listing"}[listingExists], func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			mappingDir := filepath.Join(dataDir, "mappings")
			if err := os.MkdirAll(mappingDir, 0755); err != nil {
				t.Fatal(err)
			}
			mapping := `[{
				"title":"Kkul Ppalgo Sipeun Cheonjae Gyosunim","type":"manhwa",
				"anilist_id":216732,"mal_id":0,
				"synonyms":["The Genius Professor Wants to Take It Easy","The Genius Professor Wants an Easy Life"]
			}]`
			if err := os.WriteFile(filepath.Join(mappingDir, "manga_mapping.json"), []byte(mapping), 0600); err != nil {
				t.Fatal(err)
			}
			svc := mappings.NewService(dataDir, nil)
			if entry := svc.FindByAniList(216732); entry == nil || entry.MALID != 0 {
				t.Fatalf("expected AniList-only community entry, got %+v", entry)
			}

			var queries []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				queries = append(queries, r.URL.Query().Get("q"))
				w.Header().Set("Content-Type", "application/json")
				data := []any{}
				if listingExists && r.URL.Query().Get("q") == "The Genius Professor Wants to Take It Easy" {
					data = append(data, map[string]any{"node": map[string]any{"id": 194701, "title": "The Genius Professor Wants to Take It Easy"}})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer server.Close()

			db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Now().UTC()
			if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			dispatcher := NewDispatcher(db, nil, server.Client())
			dispatcher.SetMappingsService(svc)
			client := gomal.NewClient("", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
			item := &model.OutboxItem{UserID: "reader", Tracker: "myanimelist", MediaType: "manhwa", MediaItemID: "anilist:216732", SeriesTitle: "El Profesor Genio solo Quiere una Vida Tranquila", SeasonNumber: 1, EpisodeNumber: 27}
			id, err := dispatcher.resolveMangaID(ctx, client, item)
			if listingExists {
				if !errors.Is(err, outbox.ErrNeedsReview) || id != 0 {
					t.Fatalf("unverified edition must be reviewed, got id=%d err=%v", id, err)
				}
			} else {
				if !errors.Is(err, outbox.ErrNeedsReview) || id != 0 {
					t.Fatalf("expected one review for missing MAL listing, got id=%d err=%v", id, err)
				}
				reviews, err := db.GetReviews(ctx, "reader")
				if err != nil || len(reviews) != 1 || reviews[0].SourceID != "216732" {
					t.Fatalf("expected AniList-sourced review, got reviews=%+v err=%v", reviews, err)
				}
			}
			if len(queries) == 0 || queries[0] != "Kkul Ppalgo Sipeun Cheonjae Gyosunim" {
				t.Fatalf("catalog title was not searched first: %v", queries)
			}
			for _, query := range queries {
				if query == item.SeriesTitle {
					t.Fatalf("searched local translated title despite catalog aliases: %v", queries)
				}
			}
		})
	}
}

func TestResolveMangaID_WithDirectAniListID_FetchesAniListAndResolvesIDMal(t *testing.T) {
	ctx := context.Background()
	aniServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":    202986,
					"idMal": 189030,
					"type":  "MANGA",
					"title": map[string]any{
						"romaji":  "Mawanginde Yongsaga Neomu Maneum",
						"english": "Too Many Heroes for the Demon Lord",
						"native":  "마왕인데 용사가 너무 많음",
					},
					"synonyms": []string{
						"The Demon King Overrun by Heroes",
						"I’m the Demon King, but There Are Too Many Heroes",
					},
				},
			},
		})
	}))
	defer aniServer.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CreateUser(ctx, &model.User{ID: "test-user", Username: "test-user", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	dispatcher := NewDispatcher(db, nil, aniServer.Client())
	dispatcher.SetCatalogService(catalog.NewSharedCatalogServiceWithClient(nil, aniServer.Client(), goanilist.WithBaseURL(aniServer.URL)))

	client := gomal.NewClient("", gomal.WithHTTPClient(aniServer.Client()))
	item := &model.OutboxItem{
		UserID:        "test-user",
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "anilist:202986",
		SeriesTitle:   "El Rey Demonio Abrumado por Héroes",
		SeasonNumber:  1,
		EpisodeNumber: 55,
	}

	id, err := dispatcher.resolveMangaID(ctx, client, item)
	if err != nil {
		t.Fatalf("expected resolution to succeed, got %v", err)
	}
	if id != 189030 {
		t.Fatalf("expected MAL ID 189030, got %d", id)
	}

	// Verify ReadingMALID pair was persisted
	storedMalID, err := db.ReadingMALID(ctx, "test-user", "manga", 202986)
	if err != nil || storedMalID != 189030 {
		t.Fatalf("expected stored ReadingMALID=189030, got %d (err: %v)", storedMalID, err)
	}

	// Verify NovelCatalogLookup was cached as found
	cachedID, missing, err := db.GetNovelCatalogLookup(ctx, item, "mal")
	if err != nil || missing || cachedID != "189030" {
		t.Fatalf("expected cached catalog lookup 189030, got cachedID=%q missing=%v err=%v", cachedID, missing, err)
	}

	// Verify next call re-uses ReadingMALID even without AniList server
	aniServer.Close()
	secondID, err := dispatcher.resolveMangaID(ctx, client, item)
	if err != nil || secondID != 189030 {
		t.Fatalf("expected stored pair to resolve without network, got id=%d err=%v", secondID, err)
	}
}

func TestResolveMangaID_AniListWithoutIDMal_SearchesOfficialTitlesFirst(t *testing.T) {
	ctx := context.Background()
	aniServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":    202986,
					"idMal": nil,
					"type":  "MANGA",
					"title": map[string]any{
						"romaji":  "Mawanginde Yongsaga Neomu Maneum",
						"english": "Too Many Heroes for the Demon Lord",
					},
					"synonyms": []string{"The Demon King Overrun by Heroes"},
				},
			},
		})
	}))
	defer aniServer.Close()

	var searchedQueries []string
	malServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		searchedQueries = append(searchedQueries, q)
		w.Header().Set("Content-Type", "application/json")
		data := []any{}
		if q == "Too Many Heroes for the Demon Lord" {
			data = append(data, map[string]any{
				"node": map[string]any{
					"id":         189030,
					"title":      "Too Many Heroes for the Demon Lord",
					"media_type": "manga",
				},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer malServer.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	dispatcher := NewDispatcher(db, nil, aniServer.Client())
	dispatcher.SetCatalogService(catalog.NewSharedCatalogServiceWithClient(nil, aniServer.Client(), goanilist.WithBaseURL(aniServer.URL)))
	malClient := gomal.NewClient("", gomal.WithHTTPClient(malServer.Client()), gomal.WithBaseURL(malServer.URL))

	item := &model.OutboxItem{
		UserID:        "reader",
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "anilist:202986",
		SeriesTitle:   "El Rey Demonio Abrumado por Héroes",
		SeasonNumber:  1,
		EpisodeNumber: 55,
	}

	id, err := dispatcher.resolveMangaID(ctx, malClient, item)
	if !errors.Is(err, outbox.ErrNeedsReview) || id != 0 {
		t.Fatalf("unverified edition: %d %v", id, err)
	}

	// Ensure official English title was searched and local Spanish title was never searched
	if len(searchedQueries) == 0 || searchedQueries[0] != "Too Many Heroes for the Demon Lord" {
		t.Fatalf("expected official English title searched first, got %v", searchedQueries)
	}
	for _, q := range searchedQueries {
		if q == item.SeriesTitle {
			t.Fatalf("local translated title was searched despite official AniList titles: %v", searchedQueries)
		}
	}

	// A title match cannot establish a trusted cross-catalog ID pair.
	stored, err := db.ReadingMALID(ctx, "reader", "manga", 202986)
	if err != nil || stored != 0 {
		t.Fatalf("unverified title link persisted: %d %v", stored, err)
	}
}

func TestResolveMangaID_RevalidatesNegativeCacheWhenOfficialAniListAvailable(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	item := &model.OutboxItem{
		UserID:        "reader",
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "anilist:202986",
		SeriesTitle:   "El Rey Demonio Abrumado por Héroes",
		SeasonNumber:  1,
		EpisodeNumber: 55,
	}

	// Simulate a prior negative lookup created 1 day ago by searching the Spanish title
	if err := db.SaveNovelCatalogLookup(ctx, item, "mal", ""); err != nil {
		t.Fatal(err)
	}
	// Verify it's initially missing
	_, missing, err := db.GetNovelCatalogLookup(ctx, item, "mal")
	if err != nil || !missing {
		t.Fatalf("expected negative cache missing=true, got missing=%v err=%v", missing, err)
	}

	requests := 0
	aniServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":    202986,
					"idMal": 189030,
					"type":  "MANGA",
					"title": map[string]any{"romaji": "Mawanginde Yongsaga Neomu Maneum"},
				},
			},
		})
	}))
	defer aniServer.Close()

	dispatcher := NewDispatcher(db, nil, aniServer.Client())
	dispatcher.SetCatalogService(catalog.NewSharedCatalogServiceWithClient(nil, aniServer.Client(), goanilist.WithBaseURL(aniServer.URL)))
	malClient := gomal.NewClient("", gomal.WithHTTPClient(aniServer.Client()))

	if err := db.SaveSyncRules(ctx, "reader", &model.SyncRules{NovelCatalogLookup: true, NovelSkipMissingReview: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatcher.resolveMangaID(ctx, malClient, item); !errors.Is(err, outbox.ErrCatalogMissing) || requests != 0 {
		t.Fatalf("recent miss retried remotely: requests=%d error=%v", requests, err)
	}
	// An expired miss permits a new lookup, including official cross-reference data.
	if _, err := db.SQLDB().Exec(`UPDATE novel_catalog_lookups SET checked_at=?`, time.Now().UTC().Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	id, err := dispatcher.resolveMangaID(ctx, malClient, item)
	if err != nil {
		t.Fatalf("expected resolution to succeed despite prior negative cache, got %v", err)
	}
	if id != 189030 {
		t.Fatalf("expected MAL ID 189030, got %d", id)
	}

	// Verify negative cache was replaced by found entry
	cachedID, missing, err := db.GetNovelCatalogLookup(ctx, item, "mal")
	if err != nil || missing || cachedID != "189030" {
		t.Fatalf("expected negative cache replaced by 189030, got cachedID=%q missing=%v err=%v", cachedID, missing, err)
	}
}

func TestResolveMangaID_NegativeCacheRespectedWhenNoOfficialEvidence(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	item := &model.OutboxItem{
		UserID:        "reader",
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "unknown:9999",
		SeriesTitle:   "Nonexistent Manga In Spanish",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}

	// Save negative cache
	if err := db.SaveNovelCatalogLookup(ctx, item, "mal", ""); err != nil {
		t.Fatal(err)
	}

	// Set sync rules with NovelSkipMissingReview = true
	if err := db.SaveSyncRules(ctx, "reader", &model.SyncRules{
		NovelCatalogLookup:     true,
		NovelSkipMissingReview: true,
	}); err != nil {
		t.Fatal(err)
	}

	dispatcher := NewDispatcher(db, nil, http.DefaultClient)
	malClient := gomal.NewClient("", gomal.WithHTTPClient(http.DefaultClient))

	_, err = dispatcher.resolveMangaID(ctx, malClient, item)
	if !errors.Is(err, outbox.ErrCatalogMissing) {
		t.Fatalf("expected ErrCatalogMissing due to negative cache, got %v", err)
	}
}

func TestResolveMangaID_SearchesAliasesBeyondFourth(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	mappingDir := filepath.Join(dataDir, "mappings")
	if err := os.MkdirAll(mappingDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Mapping with primary title + 5 synonyms (total 6 aliases)
	// The 5th synonym (6th query) is the ONLY one that matches MAL
	mapping := `[{
		"title":"Alias One","type":"manga",
		"anilist_id":112233,"mal_id":0,
		"synonyms":["Alias Two","Alias Three","Alias Four","Alias Five","Exact Match On MAL"]
	}]`
	if err := os.WriteFile(filepath.Join(mappingDir, "manga_mapping.json"), []byte(mapping), 0600); err != nil {
		t.Fatal(err)
	}
	svc := mappings.NewService(dataDir, nil)

	var searchedQueries []string
	malServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		searchedQueries = append(searchedQueries, q)
		w.Header().Set("Content-Type", "application/json")
		data := []any{}
		if q == "Exact Match On MAL" {
			data = append(data, map[string]any{
				"node": map[string]any{
					"id":         778899,
					"title":      "Exact Match On MAL",
					"media_type": "manga",
				},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer malServer.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	aniServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":    112233,
					"idMal": nil,
					"type":  "MANGA",
					"title": map[string]any{"romaji": "Alias One"},
				},
			},
		})
	}))
	defer aniServer.Close()

	dispatcher := NewDispatcher(db, nil, malServer.Client())
	dispatcher.SetCatalogService(catalog.NewSharedCatalogServiceWithClient(nil, aniServer.Client(), goanilist.WithBaseURL(aniServer.URL)))
	dispatcher.SetMappingsService(svc)
	malClient := gomal.NewClient("", gomal.WithHTTPClient(malServer.Client()), gomal.WithBaseURL(malServer.URL))

	item := &model.OutboxItem{
		UserID:        "reader",
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "anilist:112233",
		SeriesTitle:   "Some Local Title",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}

	id, err := dispatcher.resolveMangaID(ctx, malClient, item)
	if !errors.Is(err, outbox.ErrNeedsReview) || id != 0 {
		t.Fatalf("unverified edition: %d %v", id, err)
	}
	reviews, err := db.GetReviews(ctx, item.UserID)
	if err != nil || len(reviews) != 1 || reviews[0].CandidateTargetID != "778899" {
		t.Fatalf("expected suggested edition: %+v %v", reviews, err)
	}
	foundExact := false
	for _, q := range searchedQueries {
		if q == "Exact Match On MAL" {
			foundExact = true
			break
		}
	}
	if !foundExact {
		t.Fatalf("did not search 5th synonym beyond fourth query: %v", searchedQueries)
	}
}

func TestResolveMangaID_CommunityMappingPrecedenceOverNegativeCache(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	mappingDir := filepath.Join(dataDir, "mappings")
	if err := os.MkdirAll(mappingDir, 0755); err != nil {
		t.Fatal(err)
	}
	mapping := `[{
		"title":"Community Manga","type":"manga",
		"anilist_id":334455,"mal_id":998877,
		"synonyms":[]
	}]`
	if err := os.WriteFile(filepath.Join(mappingDir, "manga_mapping.json"), []byte(mapping), 0600); err != nil {
		t.Fatal(err)
	}
	svc := mappings.NewService(dataDir, nil)

	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	item := &model.OutboxItem{
		UserID:        "reader",
		Tracker:       "myanimelist",
		MediaType:     "manga",
		MediaItemID:   "anilist:334455",
		SeriesTitle:   "Local Manga",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}

	// Save negative cache in DB
	if err := db.SaveNovelCatalogLookup(ctx, item, "mal", ""); err != nil {
		t.Fatal(err)
	}

	// Set sync rules with NovelSkipMissingReview = true
	if err := db.SaveSyncRules(ctx, "reader", &model.SyncRules{
		NovelCatalogLookup:     true,
		NovelSkipMissingReview: true,
	}); err != nil {
		t.Fatal(err)
	}

	dispatcher := NewDispatcher(db, nil, http.DefaultClient)
	dispatcher.SetMappingsService(svc)
	malClient := gomal.NewClient("", gomal.WithHTTPClient(http.DefaultClient))

	id, err := dispatcher.resolveMangaID(ctx, malClient, item)
	if err != nil {
		t.Fatalf("expected community mapping to resolve, got %v", err)
	}
	if id != 998877 {
		t.Fatalf("expected MAL ID 998877 from community mapping, got %d", id)
	}
}

func TestNovelWithoutMALCrossReferenceRespectsMissingReviewPreference(t *testing.T) {
	ctx := context.Background()
	ani := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Media":{"id":101,"type":"MANGA","format":"NOVEL","idMal":null,"title":{"romaji":"Example novel"}}}}`))
	}))
	defer ani.Close()
	db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(db, nil, ani.Client())
	d.SetCatalogService(catalog.NewSharedCatalogServiceWithClient(nil, ani.Client(), goanilist.WithBaseURL(ani.URL)))
	item := &model.OutboxItem{UserID: "reader", MediaType: "novel", MediaItemID: "anilist:101", SeriesTitle: "Example novel", EpisodeNumber: 2}
	rules, err := db.GetSyncRules(ctx, item.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for _, skip := range []bool{true, false} {
		rules.NovelSkipMissingReview = skip
		if err := db.SaveSyncRules(ctx, item.UserID, rules); err != nil {
			t.Fatal(err)
		}
		id, err := d.resolveMangaID(ctx, nil, item)
		want := outbox.ErrNeedsReview
		if skip {
			want = outbox.ErrCatalogMissing
		}
		if id != 0 || !errors.Is(err, want) {
			t.Fatalf("skip=%t: got (%d,%v), want %v", skip, id, err, want)
		}
	}
}
