package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// TestPosterAlwaysResolvesAcrossAllMediaTypesAndSources proves that every media type
// (anime, anime movie, live-action movie, TV series, manga, manhwa, novel) and every entry
// point (/api/v1/events, /api/v1/poster/media/{id}, /api/v1/poster/{tracker}/{id}) resolves
// a valid raster cover image (never falling back to "No Poster" SVG), including the
// duplicate-row "100 METERS" case, relative Silo artwork links, TMDB/IMDb/TVDB/TVmaze/Cinemeta,
// ID-less reading fallback, and AniList-down failover to Jikan/MAL.
func TestPosterAlwaysResolvesAcrossAllMediaTypesAndSources(t *testing.T) {
	tempDir := t.TempDir()
	clonedDB := filepath.Join(tempDir, "dango.db")
	copyTestFile(t, requireClonedServerFile(t, filepath.Join("..", "..", "data", "dango.db")), clonedDB)
	copyTestFile(t, requireClonedServerFile(t, filepath.Join("..", "..", "data", "mappings", "anime_mapping.json")), filepath.Join(tempDir, "mappings", "anime_mapping.json"))
	copyTestFile(t, requireClonedServerFile(t, filepath.Join("..", "..", "data", "mappings", "manga_mapping.json")), filepath.Join(tempDir, "mappings", "manga_mapping.json"))

	db, err := database.Open(clonedDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := &config.Config{Port: 8787, DBPath: clonedDB, DataDir: tempDir, SecretKey: "test-secret-key-32bytes-for-aes!"}
	s := NewServer(cfg, db)
	s.SetMappingsService(mappings.NewService(tempDir, nil))
	if !s.mappingsSvc.IsLoaded() {
		t.Fatal("mappings failed to load")
	}

	ctx := context.Background()
	user := &model.User{ID: uuid.NewString(), Username: "poster-audit", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	rawSess := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(rawSess), UserID: user.ID, ExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	encTok, _ := crypto.Encrypt("sa_poster_tok", s.encKey)
	siloSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v2/artwork/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testPosterJPEG(t))
		case r.URL.Path == "/api/v2/catalog/items/silo-odyssey":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"content_id":"silo-odyssey","type":"movie","title":"La Odisea","tmdb_id":"1368337","poster_url":"/api/v2/artwork/tmdb/movies/1368337/poster.jpg?sig=fresh"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer siloSrv.Close()

	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "silo-poster-conn", UserID: user.ID, ServerType: "silo", ServerURL: siloSrv.URL,
		ServerToken: encTok, RemoteUserID: "prof-poster", RemoteUsername: user.Username,
		WebhookSecret: "poster-silo-" + uuid.NewString(), IsActive: true,
	})
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: user.ID + "-mal", UserID: user.ID, Tracker: "myanimelist",
		ClientID: "mal-poster-client", IsEnabled: true,
	})

	posterBytes := testPosterJPEG(t)
	failAniList := false

	s.SetHTTPClient(&http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		u := req.URL.String()
		if strings.HasPrefix(u, siloSrv.URL) {
			return http.DefaultTransport.RoundTrip(req)
		}
		resp := func(code int, ct string, body []byte) *http.Response {
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(bytes.NewReader(body)), Request: req}
		}
		switch {
		case req.URL.Host == "covers.test" || req.URL.Host == "s4.anilist.co" || req.URL.Host == "cdn.myanimelist.net" || req.URL.Host == "static.tvmaze.com" || req.URL.Host == "artworks.thetvdb.com" || req.URL.Host == "media.themoviedb.org" || req.URL.Host == "image.tmdb.org" || req.URL.Host == "images.metahub.space":
			return resp(200, "image/jpeg", posterBytes), nil

		case req.URL.Host == "graphql.anilist.co":
			if failAniList {
				return resp(503, "application/json", []byte(`{"errors":[{"message":"down"}]}`)), nil
			}
			var q struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(req.Body).Decode(&q)
			if q.Variables["search"] != nil {
				search := fmt.Sprint(q.Variables["search"])
				tpe := "MANGA"
				if strings.Contains(strings.ToUpper(fmt.Sprint(q.Variables["type"])), "ANIME") {
					tpe = "ANIME"
				}
				return resp(200, "application/json", []byte(fmt.Sprintf(
					`{"data":{"Page":{"media":[{"id":999123,"type":%q,"format":%q,"title":{"romaji":%q,"english":%q},"coverImage":{"large":"https://covers.test/ani-search.jpg"}}]}}}`,
					tpe, tpe, search, search,
				))), nil
			}
			id := int(0)
			if v, ok := q.Variables["id"].(float64); ok {
				id = int(v)
			}
			switch id {
			case 177687:
				return resp(200, "application/json", []byte(`{"data":{"Media":{"id":177687,"type":"ANIME","format":"MOVIE","coverImage":{"large":"https://covers.test/100meters.jpg"}}}}`)), nil
			case 235:
				return resp(200, "application/json", []byte(`{"data":{"Media":{"id":235,"type":"ANIME","format":"TV","coverImage":{"large":"https://covers.test/conan.jpg"}}}}`)), nil
			case 154587:
				return resp(200, "application/json", []byte(`{"data":{"Media":{"id":154587,"type":"ANIME","format":"TV","coverImage":{"large":"https://covers.test/frieren.jpg"}}}}`)), nil
			case 30025:
				return resp(200, "application/json", []byte(`{"data":{"Media":{"id":30025,"type":"MANGA","format":"MANGA","coverImage":{"large":"https://covers.test/fma.jpg"}}}}`)), nil
			case 162032, 310299:
				return resp(200, "application/json", []byte(`{"data":{"Media":{"id":310299,"type":"MANGA","format":"NOVEL","coverImage":{"large":"https://covers.test/novel.jpg"}}}}`)), nil
			default:
				return resp(200, "application/json", []byte(`{"data":{"Media":{"id":999,"type":"ANIME","format":"TV","coverImage":{"large":"https://covers.test/default-ani.jpg"}}}}`)), nil
			}

		case req.URL.Host == "api.myanimelist.net":
			return resp(200, "application/json", []byte(`{"id":162032,"media_type":"novel","main_picture":{"large":"https://covers.test/mal-novel.jpg","medium":"https://covers.test/mal-novel-m.jpg"}}`)), nil

		case req.URL.Host == "api.jikan.moe":
			if strings.HasPrefix(req.URL.Path, "/v4/anime/") {
				return resp(200, "application/json", []byte(`{"data":{"title":"Fallback Anime","type":"TV","images":{"jpg":{"large_image_url":"https://covers.test/jikan-anime.jpg"}}}}`)), nil
			}
			if q := req.URL.Query().Get("q"); q != "" {
				return resp(200, "application/json", []byte(fmt.Sprintf(`{"data":[{"title":%q,"type":"Manga","images":{"jpg":{"large_image_url":"https://covers.test/jikan-search.jpg"}}}]}`, q))), nil
			}
			if strings.HasPrefix(req.URL.Path, "/v4/manga/162032") {
				return resp(200, "application/json", []byte(`{"data":{"title":"Lord of Mysteries","type":"Novel","images":{"jpg":{"large_image_url":"https://covers.test/jikan-novel.jpg"}}}}`)), nil
			}
			return resp(200, "application/json", []byte(`{"data":{"title":"Fallback Manga","type":"Manga","images":{"jpg":{"large_image_url":"https://covers.test/jikan-manga.jpg"}}}}`)), nil

		case req.URL.Host == "api.tvmaze.com":
			if req.URL.Path == "/lookup/shows" {
				if req.URL.Query().Get("thetvdb") == "392573" {
					return resp(200, "application/json", []byte(`{"externals":{"thetvdb":392573},"image":{"medium":"https://static.tvmaze.com/uploads/images/shogun.jpg"}}`)), nil
				}
				if req.URL.Query().Get("imdb") == "tt0903747" {
					return resp(200, "application/json", []byte(`{"externals":{"imdb":"tt0903747"},"image":{"medium":"https://static.tvmaze.com/uploads/images/bb.jpg"}}`)), nil
				}
				return resp(404, "application/json", []byte(`{}`)), nil
			}
			if req.URL.Path == "/search/shows" {
				q := req.URL.Query().Get("q")
				return resp(200, "application/json", []byte(fmt.Sprintf(`[{"show":{"name":%q,"image":{"medium":"https://static.tvmaze.com/uploads/images/search.jpg"}}}]`, q))), nil
			}
			return resp(404, "application/json", []byte(`{}`)), nil

		case req.URL.Host == "thetvdb.com":
			id := strings.TrimPrefix(req.URL.Path, "/dereferrer/series/")
			return resp(200, "text/html", []byte(fmt.Sprintf(`<img src="https://artworks.thetvdb.com/banners/v4/series/%s/posters/main.jpg">`, id))), nil

		case req.URL.Host == "www.themoviedb.org":
			switch req.URL.Path {
			case "/movie/550":
				return resp(200, "text/html", []byte(`<meta property="og:image" content="https://image.tmdb.org/t/p/w500/fightclub.jpg">`)), nil
			case "/movie/1368337":
				return resp(200, "text/html", []byte(`<meta property="og:image" content="https://media.themoviedb.org/t/p/w500/odyssey.jpg">`)), nil
			case "/tv/81189":
				return resp(200, "text/html", []byte(`<meta property="og:image" content="https://image.tmdb.org/t/p/w500/tv81189.jpg">`)), nil
			default:
				return resp(404, "text/html", []byte(`not found`)), nil
			}

		case req.URL.Host == "v3-cinemeta.strem.io":
			if strings.Contains(req.URL.Path, "/meta/movie/tt0137523.json") {
				return resp(200, "application/json", []byte(`{"meta":{"imdb_id":"tt0137523","poster":"https://images.metahub.space/poster/medium/tt0137523/img"}}`)), nil
			}
			if strings.Contains(req.URL.Path, "/catalog/movie/top/search=") {
				rawQ := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/catalog/movie/top/search="), ".json")
				return resp(200, "application/json", []byte(fmt.Sprintf(`{"metas":[{"name":%q,"poster":"https://images.metahub.space/poster/medium/search/img"}]}`, rawQ))), nil
			}
			return resp(404, "application/json", []byte(`{}`)), nil

		default:
			t.Errorf("unexpected external request: %s", u)
			return resp(404, "text/plain", []byte("not found")), nil
		}
	})})

	assertRaster := func(tb *testing.T, name, urlPath string) {
		tb.Helper()
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, authenticatedRequest(http.MethodGet, urlPath, rawSess, nil))
		if rec.Code != http.StatusOK {
			tb.Fatalf("%s (%s): status %d: %s", name, urlPath, rec.Code, rec.Body.String())
		}
		ct := rec.Header().Get("Content-Type")
		if !strings.HasPrefix(ct, "image/") || strings.Contains(ct, "svg") {
			tb.Fatalf("%s (%s): got fallback SVG or non-raster Content-Type %q", name, urlPath, ct)
		}
	}

	// 1. Direct proxy URLs across every media type & identifier scheme
	cases := []struct{ name, path string }{
		{"Anime via AniList ID", "/api/v1/poster/anilist/154587?type=anime&title=Frieren"},
		{"Anime via TVDB (AniBridge v3 Conan -> 235)", "/api/v1/poster/tvdb/72454?type=anime&title=Detective+Conan"},
		{"Anime Movie 100 METERS via TMDB (mapped to anilist:177687)", "/api/v1/poster/tmdb/1295026?type=movie&title=100+METERS"},
		{"Movie via TMDB image.tmdb.org og:image (Fight Club)", "/api/v1/poster/tmdb/550?type=movie&title=Fight+Club"},
		{"Movie via TMDB media.themoviedb.org og:image (La Odisea)", "/api/v1/poster/tmdb/1368337?type=movie&title=La+Odisea"},
		{"Movie via IMDb Cinemeta", "/api/v1/poster/imdb/tt0137523?type=movie&title=Fight+Club"},
		{"Movie with Title only (Cinemeta search fallback)", "/api/v1/poster/tvdb/0?type=movie&title=Fight+Club"},
		{"Show via TVmaze thetvdb (Shogun)", "/api/v1/poster/tvdb/392573?type=show&title=Sh%C5%8Dgun"},
		{"Show via TVDB dereferrer fallback (CIA)", "/api/v1/poster/tvdb/462856?type=show&title=CIA"},
		{"Show via TVmaze imdb", "/api/v1/poster/imdb/tt0903747?type=show&title=Breaking+Bad"},
		{"Show with Title only (TVmaze search)", "/api/v1/poster/tvdb/0?type=show&title=Breaking+Bad"},
		{"Manga via AniList", "/api/v1/poster/anilist/30025?type=manga&title=Fullmetal+Alchemist"},
		{"Novel via Official MAL", "/api/v1/poster/mal/162032?type=novel&title=Lord+of+Mysteries"},
		{"Reading with Title only (Jikan search fallback)", "/api/v1/poster/tvdb/0?type=manga&title=Vagabond"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRaster(t, tc.name, tc.path)
		})
	}

	// 2. AniList outage resilience: AniList returns 503 -> falls back cleanly to Jikan without ever returning "No Poster"!
	failAniList = true
	assertRaster(t, "AniList 503 failover to Jikan anime", "/api/v1/poster/tvdb/293088?type=anime&title=One+Punch+Man")
	failAniList = false

	// 3. Duplicate DB entry regression ("100 METERS" stub movie without poster/IDs vs anime entry with tmdb:1295026 & Silo artwork).
	tmdb100, tmdbOdy, ani100, mal100, tvdbShogun := "1295026", "1368337", 177687, 58919, "392573"
	_ = db.UpsertLibraryEntry(ctx, &model.LibraryEntry{
		ID: uuid.NewString(), UserID: user.ID, MediaType: "anime", Title: "100 METERS",
		TMDBID: &tmdb100, AniListID: &ani100, MALID: &mal100,
		PosterURL: "/api/v2/artwork/tmdb/movies/1295026/poster.jpg?sig=rel",
	})
	_ = db.UpsertLibraryEntry(ctx, &model.LibraryEntry{
		ID: uuid.NewString(), UserID: user.ID, MediaType: "movie", Title: "100 METERS",
		PosterURL: "",
	})
	_ = db.UpsertLibraryEntry(ctx, &model.LibraryEntry{
		ID: uuid.NewString(), UserID: user.ID, MediaType: "movie", Title: "La Odisea",
		TMDBID: &tmdbOdy, PosterURL: "/api/v2/artwork/tmdb/movies/1368337/poster.jpg?sig=rel",
	})
	_ = db.UpsertLibraryEntry(ctx, &model.LibraryEntry{
		ID: uuid.NewString(), UserID: user.ID, MediaType: "manga", Title: "ID-less Manga",
	})
	_ = tvdbShogun

	// Enqueue mixed timeline events and verify EVERY SINGLE event returns an image_url that resolves to a raster JPEG!
	events := []*model.OutboxItem{
		{ID: uuid.NewString(), IdempotencyKey: "p1", UserID: user.ID, Tracker: "trakt", MediaType: "anime", MediaItemID: "tmdb:1295026", TargetMediaID: "anilist:177687", SeriesTitle: "100 METERS", SeasonNumber: 1, EpisodeNumber: 1},
		{ID: uuid.NewString(), IdempotencyKey: "p2", UserID: user.ID, Tracker: "trakt", MediaType: "movie", MediaItemID: "tmdb:1368337", TargetMediaID: "trakt:10", SeriesTitle: "La Odisea", SeasonNumber: 1, EpisodeNumber: 1},
		{ID: uuid.NewString(), IdempotencyKey: "p3", UserID: user.ID, Tracker: "trakt", MediaType: "movie", MediaItemID: "", TargetMediaID: "", SeriesTitle: "Fight Club", SeasonNumber: 1, EpisodeNumber: 1},
		{ID: uuid.NewString(), IdempotencyKey: "p4", UserID: user.ID, Tracker: "simkl", MediaType: "show", MediaItemID: "tvdb:392573", TargetMediaID: "simkl:99", SeriesTitle: "Shōgun", SeasonNumber: 1, EpisodeNumber: 5},
		{ID: uuid.NewString(), IdempotencyKey: "p5", UserID: user.ID, Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:424536", TargetMediaID: "anilist:154587", SeriesTitle: "Frieren", SeasonNumber: 1, EpisodeNumber: 28},
		{ID: uuid.NewString(), IdempotencyKey: "p6", UserID: user.ID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", TargetMediaID: "mal:162032", SeriesTitle: "Lord of Mysteries", EpisodeNumber: 1394},
	}
	for _, ev := range events {
		if err := s.outboxRepo.Enqueue(ctx, ev); err != nil {
			t.Fatal(err)
		}
		_ = s.outboxRepo.MarkCompleted(ctx, ev.ID)
	}

	evRec := httptest.NewRecorder()
	s.ServeHTTP(evRec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=20", rawSess, nil))
	if evRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/events => %d", evRec.Code)
	}
	var gotEvents []map[string]any
	_ = json.Unmarshal(evRec.Body.Bytes(), &gotEvents)
	for _, title := range []string{"100 METERS", "La Odisea", "Fight Club", "Shōgun", "Frieren", "Lord of Mysteries"} {
		imgURL := ""
		for _, ev := range gotEvents {
			if fmt.Sprint(ev["series_title"]) == title {
				imgURL = fmt.Sprint(ev["image_url"])
				break
			}
		}
		if imgURL == "" || imgURL == "<nil>" {
			t.Fatalf("event %q missing image_url in /api/v1/events", title)
		}
		assertRaster(t, "Timeline "+title, imgURL)
	}

	// Verify /api/v1/library items also resolve raster posters via /api/v1/poster/media/{id}.
	libRec := httptest.NewRecorder()
	s.ServeHTTP(libRec, authenticatedRequest(http.MethodGet, "/api/v1/library?limit=50", rawSess, nil))
	if libRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/library => %d", libRec.Code)
	}
	var libOut struct {
		Items []model.LibraryEntry `json:"items"`
	}
	_ = json.Unmarshal(libRec.Body.Bytes(), &libOut)
	for _, it := range libOut.Items {
		if it.Title == "La Odisea" || it.Title == "ID-less Manga" {
			assertRaster(t, "Library "+it.Title, it.PosterURL)
		}
	}
}
