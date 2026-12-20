package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
	"github.com/google/uuid"
)

type extensiveMockAnime struct {
	ID           int
	IDMal        int
	Title        string
	Episodes      int
	Status        string
	IsAdult       bool
	NSFW          string
	ListStatus    string
	Progress      int
	Repeat        int
	StartedAt     string
	FinishedAt    string
	IsRewatching  bool
	Private       bool
	Writes        int
}

type extensiveMockReading struct {
	ID          int
	IDMal       int
	Title       string
	Format        string // MANGA, NOVEL, ONE_SHOT
	Chapters      int
	Volumes       int
	Status        string // FINISHED, RELEASING
	IsAdult       bool
	NSFW          string
	ListStatus    string
	Progress      int
	VolumesRead   int
	Repeat        int
	StartedAt     string
	FinishedAt    string
	IsRewatching  bool
	Private       bool
	Writes        int
}

// TestExtensiveRealServerDataAndCatalogMatrix clones the real server DB & full
// AniBridge v3 / manga_mapping datasets into an isolated temp directory and
// exercises movies, TV series, anime mappings, manga/novels completion & dates,
// adult privacy flags, API option toggles, exclusions, unclear API rejections,
// and manual restore -> superseded timeline transitions.
func TestExtensiveRealServerDataAndCatalogMatrix(t *testing.T) {
	srcDataDir := filepath.Join("..", "..", "data")
	srcDB := filepath.Join(srcDataDir, "dango.db")
	srcAnimeMap := filepath.Join(srcDataDir, "mappings", "anime_mapping.json")
	srcMangaMap := filepath.Join(srcDataDir, "mappings", "manga_mapping.json")
	for _, p := range []string{srcDB, srcAnimeMap, srcMangaMap} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("cloned server dataset missing (%s): %v", p, err)
		}
	}

	tempDir := t.TempDir()
	clonedDB := filepath.Join(tempDir, "dango_cloned.db")
	copyFile := func(src, dst string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(srcDB, clonedDB)
	copyFile(srcAnimeMap, filepath.Join(tempDir, "mappings", "anime_mapping.json"))
	copyFile(srcMangaMap, filepath.Join(tempDir, "mappings", "manga_mapping.json"))

	db, err := database.Open(clonedDB)
	if err != nil {
		t.Fatalf("open cloned server db: %v", err)
	}
	defer db.Close()

	cfg := &config.Config{
		Port:      8787,
		DBPath:    clonedDB,
		DataDir:   tempDir,
		SecretKey: "test-secret-key-32bytes-for-aes!",
	}
	s := NewServer(cfg, db)
	s.SetMappingsService(mappings.NewService(tempDir, nil))
	if !s.mappingsSvc.IsLoaded() {
		t.Fatal("real mappings service failed to load cloned server datasets")
	}

	ctx := context.Background()
	user := &model.User{
		ID:          uuid.NewString(),
		Username:    "extensive-audit",
		DisplayName: "Extensive Audit",
		Role:        "admin",
		Enabled:     true,
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	rawSess := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(rawSess),
		UserID:    user.ID,
		ExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	apiTok := "dango_tok_extensive_audit_matrix"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash: auth.HashToken(apiTok), UserID: user.ID, Name: "audit", TokenPrefix: apiTok[:16],
	}); err != nil {
		t.Fatal(err)
	}

	encTok, err := crypto.Encrypt("mock-token", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, trk := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: user.ID + "-" + trk, UserID: user.ID, Tracker: trk,
			AccessToken: encTok, ClientID: "mock-client", IsEnabled: true,
			SyncAnime: true, SyncShows: true, SyncManga: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Stateful in-memory mock remote for AniList, MAL, Simkl, and Trakt.
	var mu sync.Mutex
	aniAnime := map[int]*extensiveMockAnime{
		235:    {ID: 235, Title: "Detective Conan", Episodes: 1218, Status: "RELEASING"},
		21087:  {ID: 21087, Title: "One Punch Man", Episodes: 12, Status: "FINISHED"},
		97668:  {ID: 97668, Title: "One Punch Man S2", Episodes: 12, Status: "FINISHED"},
		21416:  {ID: 21416, Title: "One Punch Man Specials", Episodes: 6, Status: "FINISHED"},
		154587: {ID: 154587, Title: "Frieren", Episodes: 28, Status: "FINISHED"},
		20958:  {ID: 20958, Title: "Attack on Titan S2", Episodes: 12, Status: "FINISHED"},
		129874: {ID: 129874, Title: "Demon Slayer Entertainment District", Episodes: 11, Status: "FINISHED"},
		177509: {ID: 177509, IDMal: 58833, Title: "Makina-san's a Love Bot?!", Episodes: 12, Status: "FINISHED", IsAdult: true},
		177687: {ID: 177687, IDMal: 58919, Title: "100 METERS", Episodes: 1, Status: "FINISHED"},
		16498:  {ID: 16498, IDMal: 16498, Title: "Attack on Titan", Episodes: 25, Status: "FINISHED"},
	}
	malAnime := map[int]*extensiveMockAnime{
		235:   {ID: 235, Title: "Detective Conan", Episodes: 1218, Status: "currently_airing"},
		30276: {ID: 30276, Title: "One Punch Man", Episodes: 12, Status: "finished_airing"},
		34134: {ID: 34134, Title: "One Punch Man S2", Episodes: 12, Status: "finished_airing"},
		31772: {ID: 31772, Title: "One Punch Man Specials", Episodes: 6, Status: "finished_airing"},
		52991: {ID: 52991, Title: "Frieren", Episodes: 28, Status: "finished_airing"},
		25777: {ID: 25777, Title: "Attack on Titan S2", Episodes: 12, Status: "finished_airing"},
		49926: {ID: 49926, Title: "Demon Slayer Entertainment District", Episodes: 11, Status: "finished_airing"},
		58833: {ID: 58833, Title: "Makina-san's a Love Bot?!", Episodes: 12, Status: "finished_airing", NSFW: "rx"},
		16498: {ID: 16498, Title: "Attack on Titan", Episodes: 25, Status: "finished_airing"},
	}
	aniReading := map[int]*extensiveMockReading{
		30025:  {ID: 30025, IDMal: 25, Title: "Fullmetal Alchemist", Format: "MANGA", Chapters: 116, Volumes: 27, Status: "FINISHED"},
		30013:  {ID: 30013, IDMal: 13, Title: "One Piece", Format: "MANGA", Chapters: 1130, Volumes: 110, Status: "RELEASING"},
		101517: {ID: 101517, IDMal: 113138, Title: "Jujutsu Kaisen", Format: "MANGA", Chapters: 271, Volumes: 30, Status: "FINISHED"},
		105398: {ID: 105398, IDMal: 121496, Title: "Solo Leveling", Format: "MANGA", Chapters: 200, Status: "FINISHED"},
		152284: {ID: 152284, IDMal: 152415, Title: "Reincarnation Coliseum", Format: "MANGA", Chapters: 40, Volumes: 5, Status: "RELEASING", IsAdult: true},
	}
	malReading := map[int]*extensiveMockReading{
		25:     {ID: 25, Title: "Fullmetal Alchemist", Format: "manga", Chapters: 116, Volumes: 27, Status: "finished"},
		13:     {ID: 13, Title: "One Piece", Format: "manga", Chapters: 1130, Volumes: 110, Status: "currently_publishing"},
		113138: {ID: 113138, Title: "Jujutsu Kaisen", Format: "manga", Chapters: 271, Volumes: 30, Status: "finished"},
		162032: {ID: 162032, Title: "Lord of Mysteries", Format: "light_novel", Chapters: 1394, Volumes: 18, Status: "finished"},
		152415: {ID: 152415, Title: "Reincarnation Coliseum", Format: "manga", Chapters: 40, Volumes: 5, Status: "currently_publishing", NSFW: "rx"},
		777001: {ID: 777001, Title: "Volume-Only Finished LN", Format: "light_novel", Chapters: 0, Volumes: 6, Status: "finished"},
	}

	var traktMovieWrites, traktShowWrites, simklMovieWrites, simklShowWrites int
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		host := strings.ToLower(r.URL.Host)
		path := r.URL.Path

		switch {
		case strings.Contains(host, "anilist") || path == "/graphql":
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			toDate := func(s string) any {
				if s == "" {
					return nil
				}
				var y, m, d int
				_, _ = fmt.Sscanf(s, "%d-%d-%d", &y, &m, &d)
				return map[string]int{"year": y, "month": m, "day": d}
			}
			parseDate := func(v any) string {
				m, _ := v.(map[string]any)
				if m == nil {
					return ""
				}
				y, _ := m["year"].(float64)
				mo, _ := m["month"].(float64)
				d, _ := m["day"].(float64)
				if y <= 0 {
					return ""
				}
				return fmt.Sprintf("%04d-%02d-%02d", int(y), int(mo), int(d))
			}
			switch {
			case strings.Contains(req.Query, "Viewer"):
				fmt.Fprint(w, `{"data":{"Viewer":{"id":101,"name":"audit"}}}`)
			case strings.Contains(req.Query, "Media("):
				var id int
				if v, ok := req.Variables["id"].(float64); ok {
					id = int(v)
				} else if v, ok := req.Variables["idMal"].(float64); ok {
					malID := int(v)
					for k, a := range aniAnime {
						if k == malID || (malID == 58833 && k == 177509) || (malID == 30276 && k == 21087) {
							id = a.ID
							break
						}
					}
					if id == 0 {
						for k, rd := range aniReading {
							if k == malID || (malID == 152415 && k == 152284) || (malID == 25 && k == 30025) || (malID == 13 && k == 30013) || (malID == 113138 && k == 101517) {
								id = rd.ID
								break
							}
						}
					}
				}
				if a := aniAnime[id]; a != nil {
					m := map[string]any{
						"id": a.ID, "type": "ANIME", "format": "TV", "episodes": a.Episodes, "status": a.Status, "isAdult": a.IsAdult,
					}
					if a.IDMal > 0 {
						m["idMal"] = a.IDMal
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": m}})
					return
				}
				if rd := aniReading[id]; rd != nil {
					m := map[string]any{
						"id": rd.ID, "type": "MANGA", "chapters": rd.Chapters, "volumes": rd.Volumes, "status": rd.Status, "format": rd.Format, "isAdult": rd.IsAdult,
						"title": map[string]string{"romaji": rd.Title, "english": rd.Title},
					}
					if rd.IDMal > 0 {
						m["idMal"] = rd.IDMal
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": m}})
					return
				}
				fmt.Fprint(w, `{"data":{"Media":null}}`)
			case strings.Contains(req.Query, "MediaList("):
				id := int(req.Variables["mediaId"].(float64))
				if a := aniAnime[id]; a != nil && a.ListStatus != "" {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": map[string]any{
						"id": 90000 + id, "status": a.ListStatus, "progress": a.Progress, "repeat": a.Repeat, "private": a.Private,
						"startedAt": toDate(a.StartedAt), "completedAt": toDate(a.FinishedAt),
						"media": map[string]any{"id": a.ID, "episodes": a.Episodes, "status": a.Status, "isAdult": a.IsAdult},
					}}})
					return
				}
				if rd := aniReading[id]; rd != nil && rd.ListStatus != "" {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": map[string]any{
						"id": 90000 + id, "status": rd.ListStatus, "progress": rd.Progress, "progressVolumes": rd.VolumesRead, "repeat": rd.Repeat, "private": rd.Private,
						"startedAt": toDate(rd.StartedAt), "completedAt": toDate(rd.FinishedAt),
						"media": map[string]any{"id": rd.ID, "chapters": rd.Chapters, "volumes": rd.Volumes, "status": rd.Status, "format": rd.Format, "isAdult": rd.IsAdult},
					}}})
					return
				}
				fmt.Fprint(w, `{"data":{"MediaList":null}}`)
			case strings.Contains(req.Query, "SaveMediaListEntry"):
				id := int(req.Variables["mediaId"].(float64))
				if a := aniAnime[id]; a != nil {
					a.Writes++
					if v, ok := req.Variables["status"].(string); ok {
						a.ListStatus = v
					}
					if v, ok := req.Variables["progress"].(float64); ok {
						a.Progress = int(v)
					}
					if v, ok := req.Variables["repeat"].(float64); ok {
						a.Repeat = int(v)
					}
					if v, ok := req.Variables["private"].(bool); ok {
						a.Private = v
					}
					if _, has := req.Variables["startedAt"]; has {
						a.StartedAt = parseDate(req.Variables["startedAt"])
					}
					if _, has := req.Variables["completedAt"]; has {
						a.FinishedAt = parseDate(req.Variables["completedAt"])
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{
						"id": 90000 + id, "status": a.ListStatus, "progress": a.Progress, "repeat": a.Repeat, "private": a.Private,
						"startedAt": toDate(a.StartedAt), "completedAt": toDate(a.FinishedAt),
					}}})
					return
				}
				if rd := aniReading[id]; rd != nil {
					rd.Writes++
					if v, ok := req.Variables["status"].(string); ok {
						rd.ListStatus = v
					}
					if v, ok := req.Variables["progress"].(float64); ok {
						rd.Progress = int(v)
					}
					if v, ok := req.Variables["progressVolumes"].(float64); ok {
						rd.VolumesRead = int(v)
					}
					if v, ok := req.Variables["repeat"].(float64); ok {
						rd.Repeat = int(v)
					}
					if v, ok := req.Variables["private"].(bool); ok {
						rd.Private = v
					}
					if _, has := req.Variables["startedAt"]; has {
						rd.StartedAt = parseDate(req.Variables["startedAt"])
					}
					if _, has := req.Variables["completedAt"]; has {
						rd.FinishedAt = parseDate(req.Variables["completedAt"])
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{
						"id": 90000 + id, "status": rd.ListStatus, "progress": rd.Progress, "progressVolumes": rd.VolumesRead, "repeat": rd.Repeat, "private": rd.Private,
						"startedAt": toDate(rd.StartedAt), "completedAt": toDate(rd.FinishedAt),
					}}})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}

		case strings.HasPrefix(path, "/mal/"):
			malPath := strings.TrimPrefix(path, "/mal")
			switch {
			case strings.HasPrefix(malPath, "/anime/") && !strings.HasSuffix(malPath, "/my_list_status"):
				var id int
				_, _ = fmt.Sscanf(strings.TrimPrefix(malPath, "/anime/"), "%d", &id)
				a := malAnime[id]
				if a == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				resp := map[string]any{
					"id": a.ID, "title": a.Title, "num_episodes": a.Episodes, "status": a.Status, "nsfw": a.NSFW,
				}
				if a.ListStatus != "" {
					resp["my_list_status"] = map[string]any{
						"status": a.ListStatus, "num_episodes_watched": a.Progress, "num_times_rewatched": a.Repeat,
						"start_date": a.StartedAt, "finish_date": a.FinishedAt, "is_rewatching": a.IsRewatching,
					}
				}
				_ = json.NewEncoder(w).Encode(resp)
			case strings.HasPrefix(malPath, "/anime/") && strings.HasSuffix(malPath, "/my_list_status") && r.Method == http.MethodPatch:
				var id int
				_, _ = fmt.Sscanf(strings.TrimPrefix(malPath, "/anime/"), "%d", &id)
				a := malAnime[id]
				_ = r.ParseForm()
				a.Writes++
				if v := r.Form.Get("status"); v != "" {
					a.ListStatus = v
				}
				if v := r.Form.Get("num_watched_episodes"); v != "" {
					_, _ = fmt.Sscanf(v, "%d", &a.Progress)
				}
				if v := r.Form.Get("num_times_rewatched"); v != "" {
					_, _ = fmt.Sscanf(v, "%d", &a.Repeat)
				}
				if v := r.Form.Get("is_rewatching"); v != "" {
					a.IsRewatching = v == "true"
				}
				if r.Form.Has("start_date") {
					a.StartedAt = r.Form.Get("start_date")
				}
				if r.Form.Has("finish_date") {
					a.FinishedAt = r.Form.Get("finish_date")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": a.ListStatus, "num_episodes_watched": a.Progress, "num_times_rewatched": a.Repeat,
					"is_rewatching": a.IsRewatching, "start_date": a.StartedAt, "finish_date": a.FinishedAt,
				})
			case strings.HasPrefix(malPath, "/manga/") && !strings.HasSuffix(malPath, "/my_list_status"):
				var id int
				_, _ = fmt.Sscanf(strings.TrimPrefix(malPath, "/manga/"), "%d", &id)
				rd := malReading[id]
				if rd == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				resp := map[string]any{
					"id": rd.ID, "title": rd.Title, "media_type": rd.Format, "num_chapters": rd.Chapters, "num_volumes": rd.Volumes, "status": rd.Status, "nsfw": rd.NSFW,
				}
				if rd.ListStatus != "" {
					resp["my_list_status"] = map[string]any{
						"status": rd.ListStatus, "num_chapters_read": rd.Progress, "num_volumes_read": rd.VolumesRead,
						"num_times_reread": rd.Repeat, "start_date": rd.StartedAt, "finish_date": rd.FinishedAt,
					}
				}
				_ = json.NewEncoder(w).Encode(resp)
			case strings.HasPrefix(malPath, "/manga/") && strings.HasSuffix(malPath, "/my_list_status") && r.Method == http.MethodPatch:
				var id int
				_, _ = fmt.Sscanf(strings.TrimPrefix(malPath, "/manga/"), "%d", &id)
				rd := malReading[id]
				_ = r.ParseForm()
				rd.Writes++
				if v := r.Form.Get("status"); v != "" {
					rd.ListStatus = v
				}
				if v := r.Form.Get("num_chapters_read"); v != "" {
					_, _ = fmt.Sscanf(v, "%d", &rd.Progress)
				}
				if v := r.Form.Get("num_volumes_read"); v != "" {
					_, _ = fmt.Sscanf(v, "%d", &rd.VolumesRead)
				}
				if v := r.Form.Get("num_times_reread"); v != "" {
					_, _ = fmt.Sscanf(v, "%d", &rd.Repeat)
				}
				if r.Form.Has("start_date") {
					rd.StartedAt = r.Form.Get("start_date")
				}
				if r.Form.Has("finish_date") {
					rd.FinishedAt = r.Form.Get("finish_date")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": rd.ListStatus, "num_chapters_read": rd.Progress, "num_volumes_read": rd.VolumesRead,
					"num_times_reread": rd.Repeat, "start_date": rd.StartedAt, "finish_date": rd.FinishedAt,
				})
			}

		case strings.HasPrefix(path, "/simkl/"):
			simklPath := strings.TrimPrefix(path, "/simkl")
			switch {
			case simklPath == "/sync/all-items/shows", simklPath == "/sync/all-items/movies", simklPath == "/sync/all-items/anime":
				fmt.Fprint(w, `{}`)
			case simklPath == "/search/id":
				if q := r.URL.Query().Get("tmdb"); q != "" {
					_ = json.NewEncoder(w).Encode([]map[string]any{{"ids": map[string]any{"simkl": 888000, "tmdb": q}}})
					return
				}
				if q := r.URL.Query().Get("tvdb"); q != "" {
					_ = json.NewEncoder(w).Encode([]map[string]any{{"ids": map[string]any{"simkl": 777000, "tvdb": q}}})
					return
				}
				if q := r.URL.Query().Get("mal"); q != "" {
					_ = json.NewEncoder(w).Encode([]map[string]any{{"ids": map[string]any{"simkl": 666000, "mal": q}}})
					return
				}
				fmt.Fprint(w, `[]`)
			case simklPath == "/sync/history":
				b, _ := io.ReadAll(r.Body)
				if strings.Contains(string(b), `"movies"`) {
					simklMovieWrites++
				} else {
					simklShowWrites++
				}
				fmt.Fprint(w, `{"added":{"movies":1,"shows":1,"episodes":1}}`)
			default:
				fmt.Fprint(w, `{}`)
			}

		case strings.HasPrefix(path, "/trakt/"):
			traktPath := strings.TrimPrefix(path, "/trakt")
			switch {
			case strings.HasPrefix(traktPath, "/search/"):
				kind := strings.TrimPrefix(traktPath, "/search/")
				if strings.HasPrefix(kind, "tmdb/") {
					_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "movie", "movie": map[string]any{"title": "Movie", "ids": map[string]any{"trakt": 555001, "tmdb": 1295026}}}})
					return
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "show", "show": map[string]any{"title": "Show", "ids": map[string]any{"trakt": 555002, "tvdb": 1001}}}})
			case traktPath == "/sync/watched/movies", traktPath == "/sync/watched/shows":
				fmt.Fprint(w, `[]`)
			case traktPath == "/sync/history":
				b, _ := io.ReadAll(r.Body)
				if strings.Contains(string(b), `"movies"`) {
					traktMovieWrites++
				} else {
					traktShowWrites++
				}
				fmt.Fprint(w, `{"added":{"movies":1,"episodes":1},"not_found":{"movies":[],"shows":[]}}`)
			default:
				fmt.Fprint(w, `[]`)
			}
		}
	}))
	defer remote.Close()

	simklMovies := make(map[int]bool)
	simklShows := make(map[int]map[int]map[int]bool)
	simklAnime := make(map[int]map[int]map[int]bool)
	simklMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		recordEpisodes := func(target map[int]map[int]map[int]bool, items []*gosimkl.SyncItem, isAnime bool) {
			for _, it := range items {
				if it == nil {
					continue
				}
				simklID := it.IDs.PrimaryID()
				if simklID <= 0 {
					if it.IDs.MAL == "58919" || it.IDs.AniList == "177687" {
						simklID = 666000
					} else {
						simklID = 777000
					}
				}
				if target[simklID] == nil {
					target[simklID] = make(map[int]map[int]bool)
				}
				for _, ep := range it.Episodes {
					sNum := ep.Season
					if isAnime && sNum == 0 {
						sNum = 1
					}
					if target[simklID][sNum] == nil {
						target[simklID][sNum] = make(map[int]bool)
					}
					target[simklID][sNum][ep.Number] = true
				}
				for _, sn := range it.Seasons {
					if target[simklID][sn.Number] == nil {
						target[simklID][sn.Number] = make(map[int]bool)
					}
					for _, ep := range sn.Episodes {
						target[simklID][sn.Number][ep.Number] = true
					}
				}
			}
		}
		buildSeasonRows := func(target map[int]map[int]map[int]bool, key string) []any {
			out := make([]any, 0, len(target))
			for id, seasons := range target {
				var rows []any
				totalEps := 0
				for sNum, eps := range seasons {
					var epRows []any
					for epNum := range eps {
						epRows = append(epRows, map[string]any{"number": epNum})
						totalEps++
					}
					rows = append(rows, map[string]any{"number": sNum, "episodes": epRows})
				}
				entry := map[string]any{"status": "watching", "watched_episodes_count": totalEps, "seasons": rows}
				if key == "anime" {
					entry["show"] = map[string]any{"ids": map[string]any{"simkl": id}}
				} else {
					entry["show"] = map[string]any{"ids": map[string]any{"simkl": id}}
				}
				out = append(out, entry)
			}
			return out
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/sync/all-items/movies"):
			var rows []any
			for id := range simklMovies {
				rows = append(rows, map[string]any{"status": "completed", "movie": map[string]any{"ids": map[string]any{"simkl": id}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"movies": rows})
		case strings.HasPrefix(r.URL.Path, "/sync/all-items/anime"):
			_ = json.NewEncoder(w).Encode(map[string]any{"anime": buildSeasonRows(simklAnime, "anime")})
		case strings.HasPrefix(r.URL.Path, "/sync/all-items/shows"):
			_ = json.NewEncoder(w).Encode(map[string]any{"shows": buildSeasonRows(simklShows, "shows")})
		case r.URL.Path == "/search/id":
			if q := r.URL.Query().Get("tmdb"); q != "" {
				var tmdbInt int
				_, _ = fmt.Sscanf(q, "%d", &tmdbInt)
				_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "movie", "ids": map[string]any{"simkl": 888000 + tmdbInt%1000, "tmdb": q}}})
				return
			}
			if q := r.URL.Query().Get("tvdb"); q != "" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "show", "ids": map[string]any{"simkl": 777000, "tvdb": q}}})
				return
			}
			if q := r.URL.Query().Get("mal"); q != "" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "anime", "ids": map[string]any{"simkl": 666000, "mal": q}}})
				return
			}
			if q := r.URL.Query().Get("anilist"); q != "" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "anime", "ids": map[string]any{"simkl": 666000, "anilist": q}}})
				return
			}
			fmt.Fprint(w, `[]`)
		case strings.HasPrefix(r.URL.Path, "/search/"):
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/sync/history":
			var input gosimkl.HistoryInput
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, m := range input.Movies {
				if m != nil && m.IDs.PrimaryID() > 0 {
					simklMovies[m.IDs.PrimaryID()] = true
				}
				simklMovieWrites++
			}
			if len(input.Shows) > 0 {
				recordEpisodes(simklShows, input.Shows, false)
				simklShowWrites += len(input.Shows)
			}
			if len(input.Anime) > 0 {
				recordEpisodes(simklAnime, input.Anime, true)
				simklMovieWrites += len(input.Anime)
			}
			fmt.Fprint(w, `{"added":{"movies":1,"shows":1,"episodes":1}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer simklMock.Close()

	type traktPlay struct {
		ID      int64
		Season  int
		Episode int
	}
	var traktNextPlayID int64 = 1000
	traktMoviePlays := make(map[int][]int64)
	traktShowPlays := make(map[int][]traktPlay)
	traktMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/tmdb/"):
			rawID := strings.Split(strings.TrimPrefix(r.URL.Path, "/search/tmdb/"), "?")[0]
			var tmdbInt int
			_, _ = fmt.Sscanf(rawID, "%d", &tmdbInt)
			if r.URL.Query().Get("type") == "show" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "show", "show": map[string]any{"title": "Show", "ids": map[string]any{"trakt": 555000 + tmdbInt%1000, "tmdb": tmdbInt}}}})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "movie", "movie": map[string]any{"title": "Movie", "ids": map[string]any{"trakt": 556000 + tmdbInt%1000, "tmdb": tmdbInt}}}})
		case strings.HasPrefix(r.URL.Path, "/search/"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "show", "show": map[string]any{"title": "Show", "ids": map[string]any{"trakt": 555002, "tvdb": 81189}}}})
		case strings.HasPrefix(r.URL.Path, "/sync/history/movies/") && r.Method == http.MethodGet:
			var id int
			_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/sync/history/movies/"), "%d", &id)
			rows := make([]map[string]any, 0, len(traktMoviePlays[id]))
			for _, pid := range traktMoviePlays[id] {
				rows = append(rows, map[string]any{"id": pid, "watched_at": "2026-12-08T10:00:00Z", "action": "watch", "type": "movie", "movie": map[string]any{"ids": map[string]any{"trakt": id}}})
			}
			w.Header().Set("X-Pagination-Page-Count", "1")
			_ = json.NewEncoder(w).Encode(rows)
		case strings.HasPrefix(r.URL.Path, "/sync/history/shows/") && r.Method == http.MethodGet:
			var id int
			_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/sync/history/shows/"), "%d", &id)
			rows := make([]map[string]any, 0, len(traktShowPlays[id]))
			for _, pl := range traktShowPlays[id] {
				rows = append(rows, map[string]any{"id": pl.ID, "watched_at": "2026-12-08T10:00:00Z", "action": "watch", "type": "episode", "show": map[string]any{"ids": map[string]any{"trakt": id}}, "episode": map[string]any{"season": pl.Season, "number": pl.Episode}})
			}
			w.Header().Set("X-Pagination-Page-Count", "1")
			_ = json.NewEncoder(w).Encode(rows)
		case r.URL.Path == "/sync/history" && r.Method == http.MethodPost:
			var input gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&input)
			for _, m := range input.Movies {
				if m != nil && m.IDs.Trakt > 0 {
					traktNextPlayID++
					traktMoviePlays[m.IDs.Trakt] = append(traktMoviePlays[m.IDs.Trakt], traktNextPlayID)
				}
				traktMovieWrites++
			}
			for _, sh := range input.Shows {
				if sh != nil && sh.IDs.Trakt > 0 {
					for _, sn := range sh.Seasons {
						for _, ep := range sn.Episodes {
							traktNextPlayID++
							traktShowPlays[sh.IDs.Trakt] = append(traktShowPlays[sh.IDs.Trakt], traktPlay{ID: traktNextPlayID, Season: sn.Number, Episode: ep.Number})
						}
					}
				}
				traktShowWrites++
			}
			fmt.Fprint(w, `{"added":{"movies":1,"episodes":1},"not_found":{"movies":[],"shows":[]}}`)
		default:
			w.Header().Set("X-Pagination-Page-Count", "1")
			fmt.Fprint(w, `[]`)
		}
	}))
	defer traktMock.Close()

	s.SetHTTPClient(remote.Client())
	dispatcher := trackersync.NewMultiDispatcher(
		db, s.encKey, remote.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(remote.URL + "/graphql")},
		[]gomal.ClientOption{gomal.WithBaseURL(remote.URL + "/mal")},
		[]gotrakt.ClientOption{gotrakt.WithBaseURL(traktMock.URL)},
		[]gosimkl.ClientOption{gosimkl.WithBaseURL(simklMock.URL)},
	)
	dispatcher.SetMappingsService(s.mappingsSvc)
	// Do not override s.ProviderRegistry() with dispatcher.Registry() (which lacks builtin library modules like Silo);
	// let s.ProviderRegistry() lazy-initialize builtin trackers + library providers cleanly.

	setSyncOptions := func(payload map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", rawSess, bytes.NewReader(b)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/integrations/sync-options %s => %d %s", string(b), rec.Code, rec.Body.String())
		}
		getRec := httptest.NewRecorder()
		s.ServeHTTP(getRec, authenticatedRequest(http.MethodGet, "/api/v1/integrations/sync-options", rawSess, nil))
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/integrations/sync-options => %d", getRec.Code)
		}
		var out map[string]any
		_ = json.Unmarshal(getRec.Body.Bytes(), &out)
		return out
	}

	dispatchUserPending := func() {
		t.Helper()
		items, err := s.outboxRepo.FetchPending(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		for i := range items {
			if items[i].UserID != user.ID {
				continue
			}
			if err := dispatcher.Dispatch(ctx, &items[i]); err != nil {
				if errors.Is(err, outbox.ErrSuperseded) {
					_ = s.outboxRepo.MarkSupersededWithReason(ctx, items[i].ID, err)
					continue
				}
				t.Logf("dispatch (%s/%s): %v", items[i].Tracker, items[i].SeriesTitle, err)
				continue
			}
			_ = s.outboxRepo.MarkCompleted(ctx, items[i].ID)
		}
	}

	postScrobble := func(path string, payload map[string]any, wantCode int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+apiTok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("POST %s (%s) => %d (want %d): %s", path, string(b), rec.Code, wantCode, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	// 1. Real AniBridge v3 anime mappings across multiple shows & seasons.
	t.Run("1_real_anibridge_v3_mappings_multi_series", func(t *testing.T) {
		setSyncOptions(map[string]any{
			"auto_complete": true, "rule_started_at": true, "rule_finished_at": true,
			"rule_repeats": true, "rule_progress": true, "rule_status": true,
			"private_adult_anime": false, "private_adult_reading": false,
		})
		cases := []struct {
			title     string
			tvdb      int
			season    int
			episode   int
			wantAniID int
			wantMALID int
			wantEp    int
		}{
			{"Detective Conan S25E03", 72454, 25, 3, 235, 235, 806},
			{"One Punch Man S1", 293088, 1, 12, 21087, 30276, 12},
			{"One Punch Man S2", 293088, 2, 5, 97668, 34134, 5},
			{"One Punch Man Special", 293088, 0, 2, 21416, 31772, 1},
			{"Attack on Titan S2", 267440, 2, 3, 20958, 25777, 3},
			{"Demon Slayer S2", 348545, 2, 4, 129874, 49926, 4},
			{"Frieren S1 Completion", 424536, 1, 28, 154587, 52991, 28},
		}
		for _, tc := range cases {
			postScrobble("/api/v1/scrobble", map[string]any{
				"title": tc.title, "media_type": "anime", "season": tc.season, "episode": tc.episode,
				"identifiers": map[string]any{"tvdb_id": tc.tvdb}, "trackers": []string{"anilist", "myanimelist"},
			}, http.StatusAccepted)
		}
		dispatchUserPending()
		mu.Lock()
		for _, tc := range cases {
			if aniAnime[tc.wantAniID].Progress != tc.wantEp {
				mu.Unlock()
				t.Fatalf("%s: AniList[%d].Progress = %d, want %d", tc.title, tc.wantAniID, aniAnime[tc.wantAniID].Progress, tc.wantEp)
			}
			if malAnime[tc.wantMALID].Progress != tc.wantEp {
				mu.Unlock()
				t.Fatalf("%s: MAL[%d].Progress = %d, want %d", tc.title, tc.wantMALID, malAnime[tc.wantMALID].Progress, tc.wantEp)
			}
		}
		if aniAnime[154587].ListStatus != "COMPLETED" || aniAnime[154587].FinishedAt == "" || malAnime[52991].ListStatus != "completed" || malAnime[52991].FinishedAt == "" {
			mu.Unlock()
			t.Fatalf("Frieren completion lost status/finish date: ani=%+v mal=%+v", aniAnime[154587], malAnime[52991])
		}
		mu.Unlock()
	})

	// 2. Movies (live-action & anime movie) and TV Series.
	t.Run("2_movies_and_tv_series_through_silo_and_api", func(t *testing.T) {
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "100 METERS", "media_type": "anime", "video_format": "movie", "season": 1, "episode": 1,
			"identifiers": map[string]any{"tmdb_id": 1295026}, "trackers": []string{"anilist", "trakt", "simkl"},
		}, http.StatusAccepted)
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "La Odisea", "media_type": "movie", "season": 1, "episode": 1,
			"identifiers": map[string]any{"tmdb_id": 1368337}, "trackers": []string{"trakt", "simkl"},
		}, http.StatusAccepted)
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "Fight Club", "media_type": "movie", "season": 1, "episode": 1,
			"identifiers": map[string]any{"tmdb_id": 550}, "trackers": []string{"trakt"},
		}, http.StatusAccepted)
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "Breaking Bad", "media_type": "show", "season": 1, "episode": 4,
			"identifiers": map[string]any{"tvdb_id": 81189}, "trackers": []string{"trakt", "simkl"},
		}, http.StatusAccepted)
		dispatchUserPending()
		mu.Lock()
		if aniAnime[177687].ListStatus != "COMPLETED" || aniAnime[177687].Progress != 1 {
			mu.Unlock()
			t.Fatalf("anime movie 100 METERS failed on AniList: %+v", aniAnime[177687])
		}
		if traktMovieWrites < 2 || simklMovieWrites < 1 || traktShowWrites < 1 || simklShowWrites < 1 {
			mu.Unlock()
			t.Fatalf("expected movie & show writes on Trakt/Simkl: traktM=%d simklM=%d traktS=%d simklS=%d",
				traktMovieWrites, simklMovieWrites, traktShowWrites, simklShowWrites)
		}
		mu.Unlock()
	})

	// 3. Manga, releasing manga, chapter-tracked novel, and volume-only novel.
	t.Run("3_reading_completion_and_finish_dates", func(t *testing.T) {
		postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "Fullmetal Alchemist", "media_type": "manga", "chapter": 116,
			"identifiers": map[string]any{"anilist_id": 30025, "mal_id": 25}, "trackers": []string{"anilist", "myanimelist"},
			"read_at": "2026-12-01T10:00:00Z",
		}, http.StatusAccepted)
		postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "One Piece", "media_type": "manga", "chapter": 1130,
			"identifiers": map[string]any{"anilist_id": 30013, "mal_id": 13}, "trackers": []string{"anilist", "myanimelist"},
			"read_at": "2026-12-02T10:00:00Z",
		}, http.StatusAccepted)
		jjk := postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "Jujutsu Kaisen", "media_type": "manga", "chapter": 194,
			"identifiers": map[string]any{"mal_id": 113138, "anilist_id": 101517}, "trackers": []string{"myanimelist"},
		}, http.StatusAccepted)
		if jjk["volume"] != float64(22) || jjk["volume_source"] != "community_mapping" {
			t.Fatalf("Jujutsu Kaisen ch 194 did not resolve volume 22 from cloned manga_mapping.json: %+v", jjk)
		}
		postScrobble("/api/v1/scrobble/reading", map[string]any{
			"title": "Lord of Mysteries", "media_type": "novel", "chapter": 1394, "volume": 18,
			"identifiers": map[string]any{"mal_id": 162032}, "trackers": []string{"myanimelist"},
			"read_at": "2026-12-03T10:00:00Z",
		}, http.StatusAccepted)
		postScrobble("/api/v1/scrobble/reading", map[string]any{
			"title": "Volume-Only Finished LN", "media_type": "novel", "volume": 6,
			"identifiers": map[string]any{"mal_id": 777001}, "trackers": []string{"myanimelist"},
			"read_at": "2026-12-04T10:00:00Z",
		}, http.StatusAccepted)
		dispatchUserPending()
		mu.Lock()
		if aniReading[30025].ListStatus != "COMPLETED" || aniReading[30025].FinishedAt != "2026-12-01" ||
			malReading[25].ListStatus != "completed" || malReading[25].FinishedAt != "2026-12-01" {
			mu.Unlock()
			t.Fatalf("finished manga dates/status wrong: ani=%+v mal=%+v", aniReading[30025], malReading[25])
		}
		if aniReading[30013].ListStatus != "CURRENT" || aniReading[30013].FinishedAt != "" ||
			malReading[13].ListStatus != "reading" || malReading[13].FinishedAt != "" {
			mu.Unlock()
			t.Fatalf("releasing One Piece falsely completed: ani=%+v mal=%+v", aniReading[30013], malReading[13])
		}
		if malReading[162032].ListStatus != "completed" || malReading[162032].FinishedAt != "2026-12-03" {
			mu.Unlock()
			t.Fatalf("Lord of Mysteries completion failed: %+v", malReading[162032])
		}
		if malReading[777001].ListStatus != "completed" || malReading[777001].VolumesRead != 6 || malReading[777001].FinishedAt != "2026-12-04" {
			mu.Unlock()
			t.Fatalf("volume-only finished novel failed: %+v", malReading[777001])
		}
		mu.Unlock()
	})

	// 4. Option toggles via API: dry_run, rewatch/reread date rules, repeat counters, adult flags.
	t.Run("4_api_option_toggles_rewatch_reread_and_adult", func(t *testing.T) {
		// Rewatch/reread date flags default false -> repeat increments without changing dates!
		opts := setSyncOptions(map[string]any{
			"auto_rewatch":                 true,
			"rule_update_dates_on_rewatch": false,
			"rule_update_dates_on_reread":  false,
		})
		if opts["rule_update_dates_on_rewatch"] != false || opts["rule_update_dates_on_reread"] != false {
			t.Fatalf("expected rewatch/reread date toggles false, got %+v", opts)
		}
		// Seed already-completed Attack on Titan S1 on AniList & MAL (2024 dates, repeats=0) + Plex server for timestamped rewatch.
		plexRewatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/library/metadata/aot-s1" {
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"aot-s1","type":"show","title":"Attack on Titan","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://267440"}]}]}}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer plexRewatch.Close()
		if err := db.UpsertConnection(ctx, &model.MediaConnection{
			ID: "plex-rewatch-ext", UserID: user.ID, ServerType: "plex", ServerURL: plexRewatch.URL,
			ServerToken: encTok, RemoteUserID: "u-rewatch", RemoteUsername: user.Username, WebhookSecret: "rewatch-ext-" + uuid.NewString(), IsActive: true,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist","myanimelist"]}`); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		aniAnime[16498].ListStatus, aniAnime[16498].Progress, aniAnime[16498].StartedAt, aniAnime[16498].FinishedAt = "COMPLETED", 25, "2024-01-01", "2024-02-01"
		malAnime[16498].ListStatus, malAnime[16498].Progress, malAnime[16498].StartedAt, malAnime[16498].FinishedAt = "completed", 25, "2024-01-01", "2024-02-01"
		mu.Unlock()
		sendPlexEp := func(ep int, at time.Time) {
			t.Helper()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			f, _ := mw.CreateFormField("payload")
			_, _ = fmt.Fprintf(f, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"aot-ep-%d","type":"episode","index":%d,"parentIndex":1,"title":"Ep","grandparentTitle":"Attack on Titan","grandparentRatingKey":"aot-s1","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, ep, ep, at.Unix())
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+"", &body)
			_ = req
		}
		_ = sendPlexEp
		// Retrieve exact secret we just saved.
		connsNow, _ := db.GetConnectionsByUserID(ctx, user.ID)
		plexSec := ""
		for _, cn := range connsNow {
			if cn.ID == "plex-rewatch-ext" {
				plexSec = cn.WebhookSecret
			}
		}
		triggerAOT := func(ep int, at time.Time) {
			t.Helper()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			f, _ := mw.CreateFormField("payload")
			_, _ = fmt.Fprintf(f, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"aot-ep-%d-%d","type":"episode","index":%d,"parentIndex":1,"title":"Ep","grandparentTitle":"Attack on Titan","grandparentRatingKey":"aot-s1","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, ep, at.Unix(), ep, at.Unix())
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+plexSec, &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("plex AOT ep %d failed: %d %s", ep, rec.Code, rec.Body.String())
			}
			dispatchUserPending()
		}

		triggerAOT(1, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
		triggerAOT(25, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
		mu.Lock()
		if aniAnime[16498].Repeat != 1 || malAnime[16498].Repeat != 1 || aniAnime[16498].StartedAt != "2024-01-01" || aniAnime[16498].FinishedAt != "2024-02-01" {
			mu.Unlock()
			t.Fatalf("default rewatch changed dates or missed +1 repeat: ani=%+v mal=%+v", aniAnime[16498], malAnime[16498])
		}
		mu.Unlock()

		// Enable rule_update_dates_on_rewatch + rule_update_dates_on_reread -> Cycle 2 updates dates AND repeats!
		setSyncOptions(map[string]any{"rule_update_dates_on_rewatch": true, "rule_update_dates_on_reread": true})
		triggerAOT(1, time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC))
		triggerAOT(25, time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		mu.Lock()
		if aniAnime[16498].Repeat != 2 || malAnime[16498].Repeat != 2 || aniAnime[16498].StartedAt != "2026-12-05" || aniAnime[16498].FinishedAt != "2026-12-07" || malAnime[16498].StartedAt != "2026-12-05" || malAnime[16498].FinishedAt != "2026-12-07" {
			mu.Unlock()
			t.Fatalf("opt-in rewatch did not update dates/repeat: ani=%+v mal=%+v", aniAnime[16498], malAnime[16498])
		}
		mu.Unlock()

		// Deactivate temporary Plex connection so Silo-only scan in Subtest 5 doesn't hit Plex.
		_ = db.UpsertConnection(ctx, &model.MediaConnection{
			ID: "plex-rewatch-ext", UserID: user.ID, ServerType: "plex", ServerURL: plexRewatch.URL,
			ServerToken: encTok, RemoteUserID: "u-rewatch", RemoteUsername: user.Username, WebhookSecret: plexSec, IsActive: false,
		})

		// Toggle private_adult_anime & private_adult_reading ON via API -> Makina-san & Reincarnation Coliseum private on AniList, skipped on MAL.
		setSyncOptions(map[string]any{"private_adult_anime": true, "private_adult_reading": true})
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "Makina-san's a Love Bot?!", "media_type": "anime", "season": 1, "episode": 2,
			"identifiers": map[string]any{"anilist_id": 177509, "mal_id": 58833}, "trackers": []string{"anilist", "myanimelist"},
		}, http.StatusAccepted)
		postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "Reincarnation Coliseum", "media_type": "manga", "chapter": 3,
			"identifiers": map[string]any{"anilist_id": 152284, "mal_id": 152415}, "trackers": []string{"anilist", "myanimelist"},
		}, http.StatusAccepted)
		dispatchUserPending()
		mu.Lock()
		if !aniAnime[177509].Private || malAnime[58833].Writes != 0 {
			mu.Unlock()
			t.Fatalf("adult anime policy failed: ani=%+v mal=%+v", aniAnime[177509], malAnime[58833])
		}
		if !aniReading[152284].Private || malReading[152415].Writes != 0 {
			mu.Unlock()
			t.Fatalf("adult reading policy failed: ani=%+v mal=%+v", aniReading[152284], malReading[152415])
		}
		mu.Unlock()

		// Toggle dry_run ON -> no tracker mutations; toggle OFF afterwards.
		setSyncOptions(map[string]any{"dry_run": true})
		beforeWrites := aniAnime[21087].Writes
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "One Punch Man", "media_type": "anime", "season": 1, "episode": 10,
			"identifiers": map[string]any{"anilist_id": 21087}, "trackers": []string{"anilist"},
		}, http.StatusAccepted)
		// Dry-run items are queued as status='simulated', not 'pending'.
		pending, _ := s.outboxRepo.FetchPending(ctx, 20)
		for _, it := range pending {
			if it.UserID == user.ID && it.SeriesTitle == "One Punch Man" && it.EpisodeNumber == 10 {
				t.Fatalf("dry_run item should be simulated, not pending: %+v", it)
			}
		}
		if aniAnime[21087].Writes != beforeWrites {
			t.Fatalf("dry_run mutated tracker")
		}
		setSyncOptions(map[string]any{"dry_run": false})
	})

	// 5. Silo exclusions (ExcludedTest + War & Politics + Makina-san), un-exclude via API, and unclear API rejections.
	t.Run("5_silo_exclusions_dynamic_toggle_and_unclear_api_rejection", func(t *testing.T) {
		setSyncOptions(map[string]any{
			"excluded_collections": []string{"ExcludedTest"},
			"excluded_genres":      []string{"War"},
			"private_adult_anime":  true,
		})
		siloToken, _ := crypto.Encrypt("sa_extensive_mock", s.encKey)
		siloServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/user/libraries":
				fmt.Fprint(w, `{"items":[{"id":"1","name":"Anime","type":"series"},{"id":"3","name":"Series","type":"series"}]}`)
			case "/api/v2/progress":
				switch r.URL.Query().Get("library_id") {
				case "1":
					fmt.Fprint(w, `{"items":[
						{"media_item_id":"ep-makina","completed":true,"updated_at":"2026-12-08T10:01:00Z"}
					],"page":{"has_more":false}}`)
				case "3":
					fmt.Fprint(w, `{"items":[
						{"media_item_id":"ep-shogun","completed":true,"updated_at":"2026-12-08T10:00:00Z"},
						{"media_item_id":"ep-cia","completed":true,"updated_at":"2026-12-08T10:02:00Z"},
						{"media_item_id":"ep-andor","completed":true,"updated_at":"2026-12-08T10:03:00Z"}
					],"page":{"has_more":false}}`)
				default:
					fmt.Fprint(w, `{"items":[],"page":{"has_more":false}}`)
				}
			case "/api/v2/catalog/items/ep-shogun":
				fmt.Fprint(w, `{"content_id":"ep-shogun","type":"episode","title":"Anjin","series_id":"s-shogun","season_number":1,"episode_number":5,"tvdb_id":"9001"}`)
			case "/api/v2/catalog/items/s-shogun":
				fmt.Fprint(w, `{"content_id":"s-shogun","type":"series","title":"Shōgun","year":2024,"tvdb_id":"392573","genres":["Drama","War & Politics"]}`)
			case "/api/v2/catalog/items/s-shogun/collections":
				fmt.Fprint(w, `{"items":[],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-makina":
				fmt.Fprint(w, `{"content_id":"ep-makina","type":"episode","title":"Ep 2","series_id":"s-makina","season_number":1,"episode_number":2,"tvdb_id":"9002"}`)
			case "/api/v2/catalog/items/s-makina":
				fmt.Fprint(w, `{"content_id":"s-makina","type":"series","title":"Makina-san's a Love Bot?!","year":2025,"tvdb_id":"449914","genres":["Animation","Anime"]}`)
			case "/api/v2/catalog/items/s-makina/collections":
				fmt.Fprint(w, `{"items":[{"title":"ExcludedTest"}],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-cia":
				fmt.Fprint(w, `{"content_id":"ep-cia","type":"episode","title":"Ep 1","series_id":"s-cia","season_number":1,"episode_number":1,"tvdb_id":"9003"}`)
			case "/api/v2/catalog/items/s-cia":
				fmt.Fprint(w, `{"content_id":"s-cia","type":"series","title":"CIA","year":2026,"tvdb_id":"462856","genres":["Drama","Crime"]}`)
			case "/api/v2/catalog/items/s-cia/collections":
				fmt.Fprint(w, `{"items":[{"title":"ExcludedTest"}],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-andor":
				fmt.Fprint(w, `{"content_id":"ep-andor","type":"episode","title":"Ep 1","series_id":"s-andor","season_number":1,"episode_number":1,"tvdb_id":"9004"}`)
			case "/api/v2/catalog/items/s-andor":
				fmt.Fprint(w, `{"content_id":"s-andor","type":"series","title":"Star Wars: Andor","year":2022,"tvdb_id":"390425","genres":["Sci-Fi & Fantasy"]}`)
			case "/api/v2/catalog/items/s-andor/collections":
				fmt.Fprint(w, `{"items":[{"title":"Sci-Fi"}],"page":{"has_more":false}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer siloServer.Close()

		if err := db.UpsertConnection(ctx, &model.MediaConnection{
			ID: "silo-extensive", UserID: user.ID, ServerType: "silo", ServerURL: siloServer.URL,
			ServerToken: siloToken, RemoteUserID: "prof-ext", RemoteUsername: user.Username, WebhookSecret: "silo-ext-" + uuid.NewString(), IsActive: true,
		}); err != nil {
			t.Fatal(err)
		}
		routeJSON, _ := json.Marshal(map[string][]string{
			model.LibraryRouteKey("silo", "silo-extensive", "1"): {"anilist", "myanimelist", "simkl", "trakt"},
			model.LibraryRouteKey("silo", "silo-extensive", "3"): {"simkl", "trakt"},
		})
		_ = db.SetSetting(ctx, "sync_routing_"+user.ID, string(routeJSON))

		scanRec := httptest.NewRecorder()
		s.ServeHTTP(scanRec, authenticatedRequest(http.MethodPost, "/api/v1/sync/full-scan?source=silo", rawSess, nil))
		if scanRec.Code != http.StatusOK {
			t.Fatalf("silo full scan failed: %d %s", scanRec.Code, scanRec.Body.String())
		}
		var scanResp map[string]any
		_ = json.Unmarshal(scanRec.Body.Bytes(), &scanResp)
		// 1 allowed item ("Star Wars: Andor" x 2 trackers = 2 queued tasks), 3 excluded items skipped.
		if scanResp["queued_tasks"] != float64(2) || scanResp["skipped_count"] != float64(3) {
			t.Fatalf("expected 2 queued tasks (Star Wars) and 3 skipped (Shogun/Makina/CIA), got %+v", scanResp)
		}

		// Verify top of Sync Timeline shows Shogun, Makina-san, CIA as SUPERSEDED.
		evRec := httptest.NewRecorder()
		s.ServeHTTP(evRec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=25", rawSess, nil))
		var events []map[string]any
		_ = json.Unmarshal(evRec.Body.Bytes(), &events)
		supersededTitles := map[string]string{}
		for _, ev := range events {
			if ev["status"] == "superseded" && ev["server"] == "Silo" {
				supersededTitles[fmt.Sprint(ev["series_title"])] = fmt.Sprint(ev["last_error"])
			}
		}
		if supersededTitles["Shōgun"] != "Excluded genre: War & Politics" ||
			supersededTitles["Makina-san's a Love Bot?!"] != "Excluded collection: ExcludedTest" ||
			supersededTitles["CIA"] != "Excluded collection: ExcludedTest" {
			t.Fatalf("missing expected superseded exclusions in timeline: %+v", supersededTitles)
		}

		// Clear exclusions via API -> next Silo scan must allow CIA/Shogun/Makina without being blocked by excluded: rows!
		setSyncOptions(map[string]any{"excluded_collections": []string{}, "excluded_genres": []string{}})
		scanRec2 := httptest.NewRecorder()
		s.ServeHTTP(scanRec2, authenticatedRequest(http.MethodPost, "/api/v1/sync/full-scan?source=silo", rawSess, nil))
		var scanResp2 map[string]any
		_ = json.Unmarshal(scanRec2.Body.Bytes(), &scanResp2)
		if scanResp2["queued_tasks"] == float64(0) {
			t.Fatalf("clearing exclusions via API did not allow previously excluded Silo items to queue: %+v", scanResp2)
		}

		// Reject unclear & ID-less scrobble requests.
		postScrobble("/api/v1/scrobble", map[string]any{"title": "Shōgun"}, http.StatusBadRequest)
		postScrobble("/api/v1/scrobble", map[string]any{"title": "Shōgun", "episode": 1}, http.StatusBadRequest)
		postScrobble("/api/v1/scrobble", map[string]any{"title": "Shōgun", "media_type": "show", "season": 1, "episode": 1}, http.StatusBadRequest)
		postScrobble("/api/v1/webhook/reading", map[string]any{"title": "Solo Leveling", "media_type": "manhwa", "chapter": 1}, http.StatusBadRequest)
	})
}
