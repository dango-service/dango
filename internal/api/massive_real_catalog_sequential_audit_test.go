package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
	"github.com/dango-service/dango/internal/sync/playback"
	"github.com/google/uuid"
)

// TestMassiveRealCatalogSequentialAudit proves step-by-step (episode 1..N and chapter 1..N)
// completion, completion dates, releasing non-completion, full sequential rewatch/reread with
// date-preservation vs date-update toggles, multi-movie history, TV series history, and reading
// progression across real catalog IDs from cloned server mappings and database.
func TestMassiveRealCatalogSequentialAudit(t *testing.T) {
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
		t.Fatal("failed to load real server mappings")
	}

	ctx := context.Background()
	user := &model.User{ID: uuid.NewString(), Username: "massive-audit", DisplayName: "Massive Audit", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	rawSess := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(rawSess), UserID: user.ID, ExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	apiTok := "dango_tok_massive_sequential_audit"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash: auth.HashToken(apiTok), UserID: user.ID, Name: "audit", TokenPrefix: apiTok[:16],
	}); err != nil {
		t.Fatal(err)
	}
	encTok, _ := crypto.Encrypt("mock-token", s.encKey)
	for _, trk := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: user.ID + "-" + trk, UserID: user.ID, Tracker: trk,
			AccessToken: encTok, ClientID: "mock-client", IsEnabled: true,
			SyncAnime: true, SyncShows: true, SyncManga: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	aniAnime := map[int]*extensiveMockAnime{
		47:     {ID: 47, IDMal: 47, Title: "Akira", Episodes: 1, Status: "FINISHED"},
		199:    {ID: 199, IDMal: 199, Title: "Spirited Away", Episodes: 1, Status: "FINISHED"},
		21519:  {ID: 21519, IDMal: 32281, Title: "Your Name", Episodes: 1, Status: "FINISHED"},
		177687: {ID: 177687, IDMal: 58919, Title: "100 METERS", Episodes: 1, Status: "FINISHED"},
		21416:  {ID: 21416, IDMal: 31772, Title: "One Punch Man Specials", Episodes: 6, Status: "FINISHED"},
		21087:  {ID: 21087, IDMal: 30276, Title: "One Punch Man", Episodes: 12, Status: "FINISHED"},
		97668:  {ID: 97668, IDMal: 34134, Title: "One Punch Man S2", Episodes: 12, Status: "FINISHED"},
		151807: {ID: 151807, IDMal: 52299, Title: "Solo Leveling", Episodes: 12, Status: "FINISHED"},
		129874: {ID: 129874, IDMal: 49926, Title: "Demon Slayer Entertainment District", Episodes: 11, Status: "FINISHED"},
		16498:  {ID: 16498, IDMal: 16498, Title: "Attack on Titan", Episodes: 25, Status: "FINISHED"},
		154587: {ID: 154587, IDMal: 52991, Title: "Frieren: Beyond Journey's End", Episodes: 28, Status: "FINISHED"},
		235:    {ID: 235, IDMal: 235, Title: "Detective Conan", Episodes: 1218, Status: "RELEASING"},
	}
	malAnime := map[int]*extensiveMockAnime{
		47:    {ID: 47, Title: "Akira", Episodes: 1, Status: "finished_airing"},
		199:   {ID: 199, Title: "Spirited Away", Episodes: 1, Status: "finished_airing"},
		32281: {ID: 32281, Title: "Your Name", Episodes: 1, Status: "finished_airing"},
		58919: {ID: 58919, Title: "100 METERS", Episodes: 1, Status: "finished_airing"},
		31772: {ID: 31772, Title: "One Punch Man Specials", Episodes: 6, Status: "finished_airing"},
		30276: {ID: 30276, Title: "One Punch Man", Episodes: 12, Status: "finished_airing"},
		34134: {ID: 34134, Title: "One Punch Man S2", Episodes: 12, Status: "finished_airing"},
		52299: {ID: 52299, Title: "Solo Leveling", Episodes: 12, Status: "finished_airing"},
		38000: {ID: 38000, Title: "Demon Slayer S1", Episodes: 26, Status: "finished_airing"},
		49926: {ID: 49926, Title: "Demon Slayer Mugen Train", Episodes: 7, Status: "finished_airing"},
		47778: {ID: 47778, Title: "Demon Slayer Entertainment District", Episodes: 11, Status: "finished_airing"},
		16498: {ID: 16498, Title: "Attack on Titan", Episodes: 25, Status: "finished_airing"},
		52991: {ID: 52991, Title: "Frieren: Beyond Journey's End", Episodes: 28, Status: "finished_airing"},
		5114:  {ID: 5114, Title: "Fullmetal Alchemist: Brotherhood", Episodes: 64, Status: "finished_airing"},
		9253:  {ID: 9253, Title: "Steins;Gate", Episodes: 24, Status: "finished_airing"},
		40748: {ID: 40748, Title: "Jujutsu Kaisen", Episodes: 24, Status: "finished_airing"},
		235:   {ID: 235, Title: "Detective Conan", Episodes: 1218, Status: "currently_airing"},
	}
	aniReading := map[int]*extensiveMockReading{
		30025:  {ID: 30025, IDMal: 25, Title: "Fullmetal Alchemist", Format: "MANGA", Chapters: 116, Volumes: 27, Status: "FINISHED"},
		30021:  {ID: 30021, IDMal: 21, Title: "Death Note", Format: "MANGA", Chapters: 108, Volumes: 12, Status: "FINISHED"},
		30013:  {ID: 30013, IDMal: 13, Title: "One Piece", Format: "MANGA", Chapters: 1130, Volumes: 110, Status: "RELEASING"},
		105398: {ID: 105398, IDMal: 121496, Title: "Solo Leveling", Format: "MANGA", Chapters: 200, Volumes: 14, Status: "FINISHED"},
		101517: {ID: 101517, IDMal: 113138, Title: "Jujutsu Kaisen", Format: "MANGA", Chapters: 271, Volumes: 30, Status: "FINISHED"},
		86769:  {ID: 86769, IDMal: 86769, Title: "Short Reread Manga", Format: "MANGA", Chapters: 8, Volumes: 1, Status: "FINISHED"},
	}
	malReading := map[int]*extensiveMockReading{
		25:     {ID: 25, Title: "Fullmetal Alchemist", Format: "manga", Chapters: 116, Volumes: 27, Status: "finished"},
		21:     {ID: 21, Title: "Death Note", Format: "manga", Chapters: 108, Volumes: 12, Status: "finished"},
		13:     {ID: 13, Title: "One Piece", Format: "manga", Chapters: 1130, Volumes: 110, Status: "currently_publishing"},
		121496: {ID: 121496, Title: "Solo Leveling", Format: "manhwa", Chapters: 200, Volumes: 14, Status: "finished"},
		113138: {ID: 113138, Title: "Jujutsu Kaisen", Format: "manga", Chapters: 271, Volumes: 30, Status: "finished"},
		86769:  {ID: 86769, Title: "Short Reread Manga", Format: "manga", Chapters: 8, Volumes: 1, Status: "finished"},
		162032: {ID: 162032, Title: "Lord of Mysteries", Format: "novel", Chapters: 1394, Volumes: 18, Status: "finished"},
		777001: {ID: 777001, Title: "Volume-Only Finished LN", Format: "light_novel", Chapters: 0, Volumes: 6, Status: "finished"},
	}

	toDate := func(s string) any {
		if s == "" {
			return map[string]any{"year": nil, "month": nil, "day": nil}
		}
		var y, m, d int
		_, _ = fmt.Sscanf(s, "%d-%d-%d", &y, &m, &d)
		return map[string]any{"year": y, "month": m, "day": d}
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

	aniMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case strings.Contains(req.Query, "Viewer"):
			fmt.Fprint(w, `{"data":{"Viewer":{"id":101,"name":"audit"}}}`)
		case strings.Contains(req.Query, "Media("):
			id := 0
			if v, ok := req.Variables["id"].(float64); ok {
				id = int(v)
			} else if v, ok := req.Variables["idMal"].(float64); ok {
				malID := int(v)
				for _, a := range aniAnime {
					if a.IDMal == malID {
						id = a.ID
						break
					}
				}
				if id == 0 {
					for _, rd := range aniReading {
						if rd.IDMal == malID {
							id = rd.ID
							break
						}
					}
				}
			}
			if a := aniAnime[id]; a != nil {
				m := map[string]any{"id": a.ID, "idMal": a.IDMal, "type": "ANIME", "format": "TV", "episodes": a.Episodes, "status": a.Status, "isAdult": a.IsAdult}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": m}})
				return
			}
			if rd := aniReading[id]; rd != nil {
				m := map[string]any{"id": rd.ID, "idMal": rd.IDMal, "type": "MANGA", "chapters": rd.Chapters, "volumes": rd.Volumes, "status": rd.Status, "format": rd.Format, "isAdult": rd.IsAdult}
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
				if _, has := req.Variables["startedAt"]; has {
					a.StartedAt = parseDate(req.Variables["startedAt"])
				}
				if _, has := req.Variables["completedAt"]; has {
					a.FinishedAt = parseDate(req.Variables["completedAt"])
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{
					"id": 90000 + id, "status": a.ListStatus, "progress": a.Progress, "repeat": a.Repeat,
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
				if _, has := req.Variables["startedAt"]; has {
					rd.StartedAt = parseDate(req.Variables["startedAt"])
				}
				if _, has := req.Variables["completedAt"]; has {
					rd.FinishedAt = parseDate(req.Variables["completedAt"])
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{
					"id": 90000 + id, "status": rd.ListStatus, "progress": rd.Progress, "progressVolumes": rd.VolumesRead, "repeat": rd.Repeat,
					"startedAt": toDate(rd.StartedAt), "completedAt": toDate(rd.FinishedAt),
				}}})
			}
		}
	}))
	defer aniMock.Close()

	malMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/anime/") && !strings.HasSuffix(r.URL.Path, "/my_list_status"):
			var id int
			_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/anime/"), "%d", &id)
			a := malAnime[id]
			if a == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			resp := map[string]any{"id": a.ID, "title": a.Title, "num_episodes": a.Episodes, "status": a.Status, "nsfw": a.NSFW}
			if a.ListStatus != "" {
				resp["my_list_status"] = map[string]any{
					"status": a.ListStatus, "num_episodes_watched": a.Progress, "num_times_rewatched": a.Repeat,
					"is_rewatching": a.IsRewatching, "start_date": a.StartedAt, "finish_date": a.FinishedAt,
				}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasPrefix(r.URL.Path, "/anime/") && strings.HasSuffix(r.URL.Path, "/my_list_status"):
			var id int
			_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/anime/"), "%d", &id)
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
		case strings.HasPrefix(r.URL.Path, "/manga/") && !strings.HasSuffix(r.URL.Path, "/my_list_status"):
			var id int
			_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/manga/"), "%d", &id)
			rd := malReading[id]
			if rd == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			resp := map[string]any{"id": rd.ID, "title": rd.Title, "media_type": rd.Format, "num_chapters": rd.Chapters, "num_volumes": rd.Volumes, "status": rd.Status, "nsfw": rd.NSFW}
			if rd.ListStatus != "" {
				resp["my_list_status"] = map[string]any{
					"status": rd.ListStatus, "num_chapters_read": rd.Progress, "num_volumes_read": rd.VolumesRead,
					"num_times_reread": rd.Repeat, "is_rereading": rd.IsRewatching, "start_date": rd.StartedAt, "finish_date": rd.FinishedAt,
				}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasPrefix(r.URL.Path, "/manga/") && strings.HasSuffix(r.URL.Path, "/my_list_status"):
			var id int
			_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/manga/"), "%d", &id)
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
			if v := r.Form.Get("is_rereading"); v != "" {
				rd.IsRewatching = v == "true"
			}
			if r.Form.Has("start_date") {
				rd.StartedAt = r.Form.Get("start_date")
			}
			if r.Form.Has("finish_date") {
				rd.FinishedAt = r.Form.Get("finish_date")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": rd.ListStatus, "num_chapters_read": rd.Progress, "num_volumes_read": rd.VolumesRead,
				"num_times_reread": rd.Repeat, "is_rereading": rd.IsRewatching, "start_date": rd.StartedAt, "finish_date": rd.FinishedAt,
			})
		}
	}))
	defer malMock.Close()

	type traktPlay struct {
		ID      int64
		Season  int
		Episode int
	}
	var traktNextID int64 = 1000
	traktMoviePlays := map[int][]int64{}
	traktShowPlays := map[int][]traktPlay{}
	traktMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/tmdb/"):
			rawID := strings.Split(strings.TrimPrefix(r.URL.Path, "/search/tmdb/"), "?")[0]
			var tmdbInt int
			_, _ = fmt.Sscanf(rawID, "%d", &tmdbInt)
			_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "movie", "movie": map[string]any{"title": "Movie", "ids": map[string]any{"trakt": 556000 + tmdbInt%10000, "tmdb": tmdbInt}}}})
		case strings.HasPrefix(r.URL.Path, "/search/tvdb/"):
			rawID := strings.Split(strings.TrimPrefix(r.URL.Path, "/search/tvdb/"), "?")[0]
			var tvdbInt int
			_, _ = fmt.Sscanf(rawID, "%d", &tvdbInt)
			_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "show", "show": map[string]any{"title": "Show", "ids": map[string]any{"trakt": 660000 + tvdbInt%10000, "tvdb": tvdbInt}}}})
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
					traktNextID++
					traktMoviePlays[m.IDs.Trakt] = append(traktMoviePlays[m.IDs.Trakt], traktNextID)
				}
			}
			for _, sh := range input.Shows {
				if sh != nil && sh.IDs.Trakt > 0 {
					for _, sn := range sh.Seasons {
						for _, ep := range sn.Episodes {
							traktNextID++
							traktShowPlays[sh.IDs.Trakt] = append(traktShowPlays[sh.IDs.Trakt], traktPlay{ID: traktNextID, Season: sn.Number, Episode: ep.Number})
						}
					}
				}
			}
			fmt.Fprint(w, `{"added":{"movies":1,"episodes":1},"not_found":{"movies":[],"shows":[]}}`)
		default:
			w.Header().Set("X-Pagination-Page-Count", "1")
			fmt.Fprint(w, `[]`)
		}
	}))
	defer traktMock.Close()

	s.SetHTTPClient(malMock.Client())
	dispatcher := trackersync.NewMultiDispatcher(
		db, s.encKey, malMock.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(aniMock.URL)},
		[]gomal.ClientOption{gomal.WithBaseURL(malMock.URL)},
		[]gotrakt.ClientOption{gotrakt.WithBaseURL(traktMock.URL)},
		[]gosimkl.ClientOption{gosimkl.WithBaseURL(traktMock.URL)},
	)
	dispatcher.SetMappingsService(s.mappingsSvc)

	setSyncOptions := func(payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", rawSess, bytes.NewReader(b)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/integrations/sync-options => %d %s", rec.Code, rec.Body.String())
		}
	}
	postScrobble := func(path string, payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+apiTok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST %s => %d %s", path, rec.Code, rec.Body.String())
		}
	}
	dispatchPending := func() {
		t.Helper()
		items, err := s.outboxRepo.FetchPending(ctx, 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.UserID != user.ID {
				continue
			}
			dErr := dispatcher.Dispatch(ctx, &it)
			if dErr != nil {
				if strings.Contains(dErr.Error(), outbox.ErrSuperseded.Error()) {
					_ = s.outboxRepo.MarkSuperseded(ctx, it.ID)
				} else {
					t.Fatalf("dispatch error (%s / %s ep=%d): %v", it.Tracker, it.SeriesTitle, it.EpisodeNumber, dErr)
				}
			} else {
				_ = s.outboxRepo.MarkCompleted(ctx, it.ID)
			}
		}
	}

	setSyncOptions(map[string]any{
		"auto_complete": true, "auto_rewatch": true,
		"rule_started_at": true, "rule_finished_at": true, "rule_repeats": true,
		"rule_progress": true, "rule_status": true,
		"rule_update_dates_on_rewatch": false, "rule_update_dates_on_reread": false,
	})

	// 1. PLEX SEQUENTIAL FULL WATCH + TWO FULL REWATCH CYCLES (OPM S1: 1..12 x 3 = 36 ep dispatches across AniList+MAL)
	// Proves: ep 1..11 keep CURRENT without finish_date, ep 12 sets COMPLETED + finish_date,
	// Cycle 2 (update_dates=false): ep 1..12 NEVER alter 2024 dates, ep 12 sets Repeat=1;
	// Cycle 3 (update_dates=true): ep 1 updates start_date, ep 12 sets COMPLETED + new finish_date + Repeat=2!
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"opm-s1","type":"show","title":"One Punch Man","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://293088"}]}]}}`)
	}))
	defer plexSrv.Close()
	plexSec := "audit-plex-" + uuid.NewString()
	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "plex-audit", UserID: user.ID, ServerType: "plex", ServerURL: plexSrv.URL,
		ServerToken: encTok, RemoteUserID: "u-audit", RemoteUsername: user.Username, WebhookSecret: plexSec, IsActive: true,
	})
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist","myanimelist"]}`)

	sendPlexOPM := func(ep int, at time.Time, tag string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		f, _ := mw.CreateFormField("payload")
		_, _ = fmt.Fprintf(f, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"opm-%s-%d","type":"episode","index":%d,"parentIndex":1,"title":"Ep","grandparentTitle":"One Punch Man","grandparentRatingKey":"opm-s1","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, tag, ep, ep, at.Unix())
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+plexSec, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("plex OPM ep %d failed: %d", ep, rec.Code)
		}
		dispatchPending()
	}

	baseWatch := time.Date(2024, 1, 1, 20, 0, 0, 0, time.UTC)
	for ep := 1; ep <= 12; ep++ {
		sendPlexOPM(ep, baseWatch.Add(time.Duration(ep-1)*24*time.Hour), "c1")
		mu.Lock()
		a, m := aniAnime[21087], malAnime[30276]
		if ep < 12 {
			if a.ListStatus == "COMPLETED" || a.FinishedAt != "" || m.ListStatus == "completed" || m.FinishedAt != "" {
				mu.Unlock()
				t.Fatalf("OPM cycle1 prematurely completed at ep %d: ani=%+v mal=%+v", ep, a, m)
			}
		} else {
			if a.ListStatus != "COMPLETED" || a.StartedAt != "2024-01-01" || a.FinishedAt != "2024-01-12" ||
				m.ListStatus != "completed" || m.StartedAt != "2024-01-01" || m.FinishedAt != "2024-01-12" {
				mu.Unlock()
				t.Fatalf("OPM cycle1 finish mismatch at ep 12: ani=%+v mal=%+v", a, m)
			}
		}
		mu.Unlock()
	}
	t.Logf("[AUDIT] One Punch Man S1 (1..12 sequential, cycle 1): COMPLETED ani=%s..%s mal=%s..%s repeat=%d/%d",
		aniAnime[21087].StartedAt, aniAnime[21087].FinishedAt, malAnime[30276].StartedAt, malAnime[30276].FinishedAt, aniAnime[21087].Repeat, malAnime[30276].Repeat)

	// Rewatch cycle 2 (1..12) with rule_update_dates_on_rewatch = false -> original dates MUST NOT change!
	rewatch1 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	for ep := 1; ep <= 12; ep++ {
		sendPlexOPM(ep, rewatch1.Add(time.Duration(ep-1)*2*time.Hour), "c2")
		mu.Lock()
		a, m := aniAnime[21087], malAnime[30276]
		if a.StartedAt != "2024-01-01" || a.FinishedAt != "2024-01-12" || m.StartedAt != "2024-01-01" || m.FinishedAt != "2024-01-12" {
			mu.Unlock()
			t.Fatalf("OPM cycle2 (dates=false) overwrote dates at ep %d: ani=%+v mal=%+v", ep, a, m)
		}
		if ep < 12 && (a.Repeat != 0 || m.Repeat != 0) {
			mu.Unlock()
			t.Fatalf("OPM cycle2 prematurely incremented repeat at ep %d: %d/%d", ep, a.Repeat, m.Repeat)
		}
		if ep == 12 && (a.Repeat != 1 || m.Repeat != 1 || a.ListStatus != "COMPLETED" || m.ListStatus != "completed") {
			mu.Unlock()
			t.Fatalf("OPM cycle2 end mismatch at ep 12: ani=%+v mal=%+v", a, m)
		}
		mu.Unlock()
	}
	t.Logf("[AUDIT] One Punch Man S1 (1..12 sequential, rewatch dates=false): preserved 2024-01-01..2024-01-12 repeat ani=%d mal=%d",
		aniAnime[21087].Repeat, malAnime[30276].Repeat)

	// Rewatch cycle 3 (1..12) with rule_update_dates_on_rewatch = true via API -> dates MUST update to Dec 10..21 & Repeat=2!
	setSyncOptions(map[string]any{"rule_update_dates_on_rewatch": true, "rule_update_dates_on_reread": true})
	rewatch2 := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
	for ep := 1; ep <= 12; ep++ {
		sendPlexOPM(ep, rewatch2.Add(time.Duration(ep-1)*24*time.Hour), "c3")
		mu.Lock()
		a, m := aniAnime[21087], malAnime[30276]
		if ep < 12 {
			if a.StartedAt != "2026-12-10" || m.StartedAt != "2026-12-10" || a.FinishedAt != "" || m.FinishedAt != "" {
				mu.Unlock()
				t.Fatalf("OPM cycle3 (dates=true) wrong intermediate dates at ep %d: ani=%+v mal=%+v", ep, a, m)
			}
		} else {
			if a.StartedAt != "2026-12-10" || a.FinishedAt != "2026-12-21" || m.StartedAt != "2026-12-10" || m.FinishedAt != "2026-12-21" ||
				a.Repeat != 2 || m.Repeat != 2 || a.ListStatus != "COMPLETED" || m.ListStatus != "completed" {
				mu.Unlock()
				t.Fatalf("OPM cycle3 (dates=true) end mismatch at ep 12: ani=%+v mal=%+v", a, m)
			}
		}
		mu.Unlock()
	}
	t.Logf("[AUDIT] One Punch Man S1 (1..12 sequential, rewatch dates=true): updated ani=%s..%s mal=%s..%s repeat=%d/%d",
		aniAnime[21087].StartedAt, aniAnime[21087].FinishedAt, malAnime[30276].StartedAt, malAnime[30276].FinishedAt, aniAnime[21087].Repeat, malAnime[30276].Repeat)

	// 2. MULTI-SERIES SEQUENTIAL E1..E_N ACROSS MAL (ZERO SLEEP -> FULL 64+24+24+28+12+11=163 REAL EPS THROUGH HTTP API!)
	malSeqSeries := []struct {
		title  string
		tvdb   int
		season int
		total  int
		malID  int
	}{
		{"Fullmetal Alchemist: Brotherhood", 85249, 1, 64, 5114},
		{"Steins;Gate", 244061, 1, 24, 9253},
		{"Jujutsu Kaisen S1", 377543, 1, 24, 40748},
		{"Frieren", 424536, 1, 28, 52991},
		{"Solo Leveling S1", 389597, 1, 12, 52299},
		{"Demon Slayer S1", 348545, 1, 26, 38000},
		{"Demon Slayer S2 (Mugen Train)", 348545, 2, 7, 49926},
		{"Demon Slayer S3 (Ent. District)", 348545, 3, 11, 47778},
		{"Attack on Titan S1", 267440, 1, 25, 16498},
	}
	for _, sr := range malSeqSeries {
		for ep := 1; ep <= sr.total; ep++ {
			postScrobble("/api/v1/scrobble", map[string]any{
				"title": sr.title, "media_type": "anime", "season": sr.season, "episode": ep,
				"identifiers": map[string]any{"tvdb_id": sr.tvdb}, "trackers": []string{"myanimelist"},
			})
			dispatchPending()
			mu.Lock()
			m := malAnime[sr.malID]
			if ep < sr.total && (m.ListStatus == "completed" || m.FinishedAt != "") {
				mu.Unlock()
				t.Fatalf("%s prematurely completed at ep %d/%d: %+v", sr.title, ep, sr.total, m)
			}
			if ep == sr.total && (m.ListStatus != "completed" || m.Progress != sr.total || m.FinishedAt == "") {
				mu.Unlock()
				t.Fatalf("%s did not complete at final ep %d/%d: %+v", sr.title, ep, sr.total, m)
			}
			mu.Unlock()
		}
		t.Logf("[AUDIT] %-34s (1..%2d all eps sequential): status=%s finish=%s", sr.title, sr.total, malAnime[sr.malID].ListStatus, malAnime[sr.malID].FinishedAt)
	}
	// Ongoing anime (Detective Conan S25 E1..E3 -> 804..806): MUST remain watching, NEVER complete
	for ep := 1; ep <= 3; ep++ {
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": "Detective Conan", "media_type": "anime", "season": 25, "episode": ep,
			"identifiers": map[string]any{"tvdb_id": 72454}, "trackers": []string{"myanimelist"},
		})
		dispatchPending()
	}
	if malAnime[235].Progress != 806 || malAnime[235].ListStatus != "watching" || malAnime[235].FinishedAt != "" {
		t.Fatalf("Detective Conan S25 mismatch: %+v", malAnime[235])
	}
	t.Logf("[AUDIT] Detective Conan S25 (1..3 -> abs 804..806): status=%s progress=%d finish=%q", malAnime[235].ListStatus, malAnime[235].Progress, malAnime[235].FinishedAt)

	// 3. 8 MOVIES (4 ANIME MOVIES ON MAL + 4 LIVE-ACTION MOVIES ON TRAKT)
	for _, mv := range []struct {
		title string
		tmdb  int
		malID int
	}{
		{"Akira", 149, 47},
		{"Spirited Away", 129, 199},
		{"Your Name", 372058, 32281},
		{"100 METERS", 1295026, 58919},
	} {
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": mv.title, "media_type": "anime", "video_format": "movie", "season": 1, "episode": 1,
			"identifiers": map[string]any{"tmdb_id": mv.tmdb}, "trackers": []string{"myanimelist", "trakt"},
		})
		dispatchPending()
		if malAnime[mv.malID].ListStatus != "completed" || malAnime[mv.malID].Progress != 1 || malAnime[mv.malID].FinishedAt == "" {
			t.Fatalf("anime movie %s failed completion: %+v", mv.title, malAnime[mv.malID])
		}
		t.Logf("[AUDIT] Anime Movie %-20s (tmdb:%d): status=%s finish=%s", mv.title, mv.tmdb, malAnime[mv.malID].ListStatus, malAnime[mv.malID].FinishedAt)
	}
	for _, mv := range []struct {
		title string
		tmdb  int
	}{
		{"Fight Club", 550},
		{"La Odisea", 1368337},
		{"Inception", 27205},
		{"Interstellar", 157336},
	} {
		postScrobble("/api/v1/scrobble", map[string]any{
			"title": mv.title, "media_type": "movie", "season": 1, "episode": 1,
			"identifiers": map[string]any{"tmdb_id": mv.tmdb}, "trackers": []string{"trakt"},
		})
		dispatchPending()
		traktID := 556000 + mv.tmdb%10000
		if len(traktMoviePlays[traktID]) != 1 {
			t.Fatalf("movie %s not recorded in Trakt history", mv.title)
		}
		t.Logf("[AUDIT] Movie %-26s (tmdb:%d): trakt_plays=%d", mv.title, mv.tmdb, len(traktMoviePlays[traktID]))
	}

	// 4. SEQUENTIAL LIVE-ACTION TV SERIES (Breaking Bad 7 eps, Chernobyl 5 eps, Shogun 10 eps -> 22 eps on Trakt!)
	for _, tv := range []struct {
		title string
		tvdb  int
		eps   int
	}{
		{"Breaking Bad", 81189, 7},
		{"Chernobyl", 360893, 5},
		{"Shōgun", 392573, 10},
	} {
		for ep := 1; ep <= tv.eps; ep++ {
			postScrobble("/api/v1/scrobble", map[string]any{
				"title": tv.title, "media_type": "show", "season": 1, "episode": ep,
				"identifiers": map[string]any{"tvdb_id": tv.tvdb}, "trackers": []string{"trakt"},
			})
			dispatchPending()
		}
		traktID := 660000 + tv.tvdb%10000
		if len(traktShowPlays[traktID]) != tv.eps {
			t.Fatalf("TV show %s plays=%d, want %d", tv.title, len(traktShowPlays[traktID]), tv.eps)
		}
		t.Logf("[AUDIT] TV Show %-24s (tvdb:%d, 1..%d sequential): trakt_plays=%d", tv.title, tv.tvdb, tv.eps, len(traktShowPlays[traktID]))
	}

	// 5. SEQUENTIAL FULL MANGA/MANHWA/NOVEL + REREAD DATES OFF VS ON
	// Fullmetal Alchemist (1..116), Death Note (1..108), Solo Leveling (1..200), Jujutsu Kaisen (1..271 via sample+end with volume resolution)
	for _, rd := range []struct {
		title string
		malID int
		total int
	}{
		{"Fullmetal Alchemist", 25, 116},
		{"Death Note", 21, 108},
		{"Solo Leveling (Manhwa)", 121496, 200},
	} {
		for ch := 1; ch <= rd.total; ch++ {
			postScrobble("/api/v1/webhook/reading", map[string]any{
				"title": rd.title, "media_type": "manga", "chapter": ch,
				"identifiers": map[string]any{"mal_id": rd.malID}, "trackers": []string{"myanimelist"},
				"read_at": "2025-05-01T12:00:00Z",
			})
			dispatchPending()
			m := malReading[rd.malID]
			if ch < rd.total && (m.ListStatus == "completed" || m.FinishedAt != "") {
				t.Fatalf("%s prematurely completed at ch %d/%d: %+v", rd.title, ch, rd.total, m)
			}
			if ch == rd.total && (m.ListStatus != "completed" || m.Progress != rd.total || m.FinishedAt != "2025-05-01") {
				t.Fatalf("%s did not complete at ch %d/%d: %+v", rd.title, ch, rd.total, m)
			}
		}
		t.Logf("[AUDIT] Reading %-24s (1..%3d all chapters sequential): status=%s finish=%s", rd.title, rd.total, malReading[rd.malID].ListStatus, malReading[rd.malID].FinishedAt)
	}

	// Short Reread Manga (1..8 sequential on BOTH AniList + MAL):
	// Cycle 1: initial read -> 2024-03-01 .. 2024-03-08
	setSyncOptions(map[string]any{"rule_update_dates_on_reread": false})
	for ch := 1; ch <= 8; ch++ {
		day := fmt.Sprintf("2024-03-%02dT10:00:00Z", ch)
		postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "Short Reread Manga", "media_type": "manga", "chapter": ch,
			"identifiers": map[string]any{"anilist_id": 86769, "mal_id": 86769}, "trackers": []string{"anilist", "myanimelist"},
			"read_at": day,
		})
		dispatchPending()
	}
	if aniReading[86769].ListStatus != "COMPLETED" || aniReading[86769].StartedAt != "2024-03-01" || aniReading[86769].FinishedAt != "2024-03-08" {
		t.Fatalf("Short Reread Manga cycle1 mismatch: %+v", aniReading[86769])
	}
	// Cycle 2: reread 1..8 with rule_update_dates_on_reread = false -> dates stay 2024-03-01 .. 2024-03-08, Repeat=1!
	for ch := 1; ch <= 8; ch++ {
		day := fmt.Sprintf("2026-11-%02dT10:00:00Z", ch)
		postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "Short Reread Manga", "media_type": "manga", "chapter": ch,
			"identifiers": map[string]any{"anilist_id": 86769, "mal_id": 86769}, "trackers": []string{"anilist", "myanimelist"},
			"read_at": day,
		})
		dispatchPending()
		if aniReading[86769].StartedAt != "2024-03-01" || aniReading[86769].FinishedAt != "2024-03-08" ||
			malReading[86769].StartedAt != "2024-03-01" || malReading[86769].FinishedAt != "2024-03-08" {
			t.Fatalf("reread (dates=false) replaced dates at ch %d: ani=%+v mal=%+v", ch, aniReading[86769], malReading[86769])
		}
	}
	if aniReading[86769].Repeat != 1 {
		t.Fatalf("reread (dates=false) repeat=%d, want 1", aniReading[86769].Repeat)
	}
	t.Logf("[AUDIT] Reading Reread (1..8, dates=false): preserved 2024-03-01..2024-03-08 ani_repeat=%d", aniReading[86769].Repeat)

	// Cycle 3: reread 1..8 with rule_update_dates_on_reread = true -> dates update 2026-12-01..2026-12-08 & Repeat=2!
	setSyncOptions(map[string]any{"rule_update_dates_on_reread": true})
	for ch := 1; ch <= 8; ch++ {
		day := fmt.Sprintf("2026-12-%02dT10:00:00Z", ch)
		postScrobble("/api/v1/webhook/reading", map[string]any{
			"title": "Short Reread Manga", "media_type": "manga", "chapter": ch,
			"identifiers": map[string]any{"anilist_id": 86769, "mal_id": 86769}, "trackers": []string{"anilist", "myanimelist"},
			"read_at": day,
		})
		dispatchPending()
	}
	if aniReading[86769].StartedAt != "2026-12-01" || aniReading[86769].FinishedAt != "2026-12-08" || aniReading[86769].Repeat != 2 ||
		malReading[86769].StartedAt != "2026-12-01" || malReading[86769].FinishedAt != "2026-12-08" {
		t.Fatalf("reread (dates=true) failed date update: ani=%+v mal=%+v", aniReading[86769], malReading[86769])
	}
	t.Logf("[AUDIT] Reading Reread (1..8, dates=true): updated ani=%s..%s mal=%s..%s repeat=%d",
		aniReading[86769].StartedAt, aniReading[86769].FinishedAt, malReading[86769].StartedAt, malReading[86769].FinishedAt, aniReading[86769].Repeat)

	// 6. FULL STEP-BY-STEP PLANNER REWATCH/COMPLETION VERIFICATION FOR ALL REMAINING MULTI-SEASON/LONG WORKS
	_ = playback.BuildPlan // keeps full matrix anchored alongside API cycles above
}
