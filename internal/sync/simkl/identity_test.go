package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	goanilist "github.com/dango-service/go-anilist"
	gosimkl "github.com/dango-service/go-simkl"
)

func identityFixture(t *testing.T, data string) (*Dispatcher, *model.OutboxItem) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.CreateUser(context.Background(), &model.User{ID: "fixture-user", Username: "fixture", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mappings", "anime_mapping.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(db, nil, nil)
	d.catalog = nil // All metadata lookups in these tests are explicitly mocked.
	d.SetMappingsService(mappings.NewService(dir, nil))
	return d, &model.OutboxItem{UserID: "fixture-user", MediaItemID: "tvdb:100", MediaType: "anime", SeriesTitle: "Plex localized title", SeasonNumber: 2, EpisodeNumber: 14}
}

func TestExactAnimeIDPriorityAndEpisodeMapping(t *testing.T) {
	for _, tc := range []struct {
		name, source, mapping          string
		season, episode, targetEpisode int
	}{
		{"sequel MAL before whole-show TVDB", "tvdb:100", `{"tvdb_show:100:s2":{"mal:200":{"1-12":"1-12"}}}`, 2, 6, 6},
		{"partial AniDB range must not block a complete MAL range", "tvdb:100", `{"tvdb_show:100:s2":{"anidb:17789:R":{"1-4":"1-4"},"anilist:159042":{"1-12":"1-12"},"mal:200":{"1-12":"1-12"},"tmdb_show:134667:s2":{"1-12":"1-12"}}}`, 2, 6, 6},
		{"split cour selects episode-specific MAL", "tvdb:100", `{"tvdb_show:100:s2":{"mal:100":{"1-12":"1-12"},"mal:200":{"13-24":"1-12"},"anilist:300":{"1-24":"1-24"}}}`, 2, 14, 2},
		{"TMDB source also translates episodes", "tmdb:100", `{"tmdb_show:100:s2":{"mal:200":{"13-24":"1-12"}}}`, 2, 14, 2},
		{"native MAL source already has flat episodes", "mal:200", `{}`, 1, 6, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, item := identityFixture(t, tc.mapping)
			item.MediaItemID, item.SeasonNumber, item.EpisodeNumber = tc.source, tc.season, tc.episode
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.Path)
				if r.URL.Path != "/search/id" || r.URL.Query().Get("mal") != "200" {
					t.Errorf("expected exact MAL 200 first, got %s", r.URL)
					http.Error(w, "unexpected lookup", 400)
					return
				}
				_ = json.NewEncoder(w).Encode([]any{map[string]any{"title": "Exact sequel", "type": "anime", "ids": map[string]any{"simkl": 900}}})
			}))
			defer server.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
			ids, err := d.resolveMediaIDs(context.Background(), client, item)
			if err != nil || ids.PrimaryID() != 900 || item.EpisodeNumber != tc.targetEpisode {
				t.Fatalf("ids=%+v episode=%d err=%v", ids, item.EpisodeNumber, err)
			}
			if len(requests) != 1 {
				t.Fatalf("unexpected fallback requests: %v", requests)
			}
			if identity, err := d.db.FindAutomaticIdentityForItem(context.Background(), item.UserID, tc.source, item.SeriesTitle, "simkl", "anime", tc.season, tc.episode); err != nil || identity == nil {
				t.Fatalf("identity not saved in source coordinates: %+v %v", identity, err)
			}
		})
	}
}

type catalogFixture struct {
	media  *goanilist.Media
	malIDs []int
}

func (c *catalogFixture) GetByID(ctx context.Context, id int) (*goanilist.Media, *goanilist.Response, error) {
	return c.media, nil, nil
}
func (c *catalogFixture) GetByIDMal(ctx context.Context, id int) (*goanilist.Media, *goanilist.Response, error) {
	c.malIDs = append(c.malIDs, id)
	return c.media, nil, nil
}

func TestMappedEpisodeUsesMALWriteIDBeforeTitleSearch(t *testing.T) {
	d, item := identityFixture(t, `{"tvdb_show:100:s2":{"mal:200":{"13-24":"1-12"}}}`)
	english, native, year := "Official sequel season 2", "公式 第二期", 2026
	catalog := &catalogFixture{media: &goanilist.Media{Title: goanilist.MediaTitle{Romaji: "Official sequel II", English: &english, Native: &native}, Synonyms: []string{"Sequel alternative"}, SeasonYear: &year}}
	d.catalog = catalog
	item.Year = 2020 // Plex's series year must not penalize the sequel's year.
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search/id" || r.URL.Path == "/redirect" {
			if r.URL.Path == "/redirect" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		queries = append(queries, r.URL.Query().Get("q"))
		_ = json.NewEncoder(w).Encode([]any{map[string]any{"title": "Official sequel II", "year": year, "type": "anime", "ids": map[string]any{"simkl": 900}}})
	}))
	defer server.Close()
	client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
	ids, err := d.resolveMediaIDs(context.Background(), client, item)
	if err != nil || ids.PrimaryID() != 0 || ids.MAL != "200" || item.EpisodeNumber != 2 {
		t.Fatalf("ids=%+v item=%+v err=%v", ids, item, err)
	}
	if len(queries) != 0 || len(catalog.malIDs) != 0 {
		t.Fatalf("queries=%v MAL lookups=%v", queries, catalog.malIDs)
	}
}

func TestMappedMALEpisodeUsesSimklWriteIDWhenSearchDoesNotResolve(t *testing.T) {
	d, item := identityFixture(t, `{"tvdb_show:410378:s2":{"anidb:17789:R":{"1-4":"1-4"},"anilist:159042":{"1-12":"1-12"},"mal:53913":{"1-12":"1-12"},"tmdb_show:134667:s2":{"1-12":"1-12"}}}`)
	item.MediaItemID, item.SeriesTitle, item.SeasonNumber, item.EpisodeNumber = "tvdb:410378", "Tensei Shitara Ken Deshita", 2, 6
	var lookedUpIDs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/id":
			for _, kind := range []string{"mal", "anilist", "anidb"} {
				if value := r.URL.Query().Get(kind); value != "" {
					lookedUpIDs = append(lookedUpIDs, kind+":"+value)
				}
			}
			_ = json.NewEncoder(w).Encode([]any{})
		case "/sync/history":
			var input gosimkl.HistoryInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if len(input.Anime) != 1 || input.Anime[0].IDs.MAL != "53913" || len(input.Anime[0].Episodes) != 1 || input.Anime[0].Episodes[0].Number != 6 {
				t.Errorf("history input=%+v; want MAL 53913 episode 6", input.Anime)
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": 1}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
	ids, err := d.resolveMediaIDs(context.Background(), client, item)
	if err != nil || ids.PrimaryID() != 0 || ids.MAL != "53913" || item.EpisodeNumber != 6 {
		t.Fatalf("ids=%+v episode=%d err=%v", ids, item.EpisodeNumber, err)
	}
	if !reflect.DeepEqual(lookedUpIDs, []string{"mal:53913", "anilist:159042", "anidb:17789"}) {
		t.Fatalf("unexpected external ID lookup order: %v", lookedUpIDs)
	}
	input := &gosimkl.HistoryInput{Anime: []*gosimkl.SyncItem{{Title: item.SeriesTitle, IDs: ids, Episodes: []gosimkl.SyncEpisode{{Number: item.EpisodeNumber}}}}}
	if _, _, err := client.Sync.AddHistory(context.Background(), input); err != nil {
		t.Fatalf("Simkl should accept the exact MAL ID on write: %v", err)
	}
}

func TestRejectAndRetryDoesNotReuseAutomaticCandidate(t *testing.T) {
	d, item := identityFixture(t, `{}`)
	item.TargetMediaID = "mal:200"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/anime/") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]any{map[string]any{"title": item.SeriesTitle, "type": "anime", "ids": map[string]any{"simkl": 900}}})
	}))
	defer server.Close()
	client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
	ctx := context.Background()
	if _, err := d.resolveMediaIDs(ctx, client, item); !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("expected episode review: %v", err)
	}
	reviews, err := d.db.GetReviews(ctx, item.UserID)
	if err != nil || len(reviews) != 1 || reviews[0].TargetID != "900" {
		t.Fatalf("reviews=%+v err=%v", reviews, err)
	}
	if err := d.db.RejectReview(ctx, reviews[0].ID); err != nil {
		t.Fatal(err)
	}
	item.TargetMediaID = "simkl:900" // An older retry can also carry a cached target.
	if _, err := d.resolveMediaIDs(ctx, client, item); !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("expected unresolved review: %v", err)
	}
	reviews, err = d.db.GetReviews(ctx, item.UserID)
	if err != nil || len(reviews) != 1 || reviews[0].TargetID != "" {
		t.Fatalf("rejected candidate resurfaced: %+v err=%v", reviews, err)
	}
	ov, err := d.db.FindOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "simkl", "anime", item.SeasonNumber, item.EpisodeNumber)
	if err != nil || ov != nil {
		t.Fatalf("rejected automatic identity still active: %+v %v", ov, err)
	}
}

func TestTMDBLookupDisambiguatesShowAndMovie(t *testing.T) {
	for _, mediaType := range []string{"show", "movie"} {
		t.Run(mediaType, func(t *testing.T) {
			d, item := identityFixture(t, `{}`)
			item.MediaType, item.MediaItemID = mediaType, "tmdb:100"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("type") != mediaType {
					t.Errorf("TMDB type missing: %s", r.URL)
				}
				resultType := mediaType
				if mediaType == "show" {
					resultType = "tv"
				}
				_ = json.NewEncoder(w).Encode([]any{map[string]any{"title": "Fixture", "type": resultType, "ids": map[string]any{"simkl": 900}}})
			}))
			defer server.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
			if _, err := d.resolveMediaIDs(context.Background(), client, item); err != nil {
				t.Fatal(err)
			}
		})
	}
}
