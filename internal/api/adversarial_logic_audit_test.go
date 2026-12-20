package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestAdversarialScrobbleValidationAndBoundsE2E(t *testing.T) {
	server, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	// Create API token for scrobble endpoints.
	tokReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens", bytes.NewBufferString(`{"name":"adv"}`))
	tokReq.AddCookie(&http.Cookie{Name: "dango_session", Value: sessionToken})
	tokRec := httptest.NewRecorder()
	server.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("create token failed: %d %s", tokRec.Code, tokRec.Body.String())
	}
	var tokResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(tokRec.Body.Bytes(), &tokResp)

	// Load tiny mapping with volume boundaries for reading link conflict check.
	mapDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(mapDir, "mappings"), 0o755)
	_ = os.WriteFile(filepath.Join(mapDir, "mappings", "manga_mapping.json"), []byte(`[
		{"title":"Link Conflict Work","type":"manga","anilist_id":10,"mal_id":30,"volumes":{"1":1,"2":5}}
	]`), 0o600)
	_ = os.WriteFile(filepath.Join(mapDir, "mappings", "anime_mapping.json"), []byte(`[]`), 0o600)
	mapSvc := mappings.NewService(mapDir, nil)
	server.mappingsSvc = mapSvc

	// Seed existing verified link (anilist:10 <-> mal:20) BEFORE mocking dispatchers.
	if err := db.ConfirmReadingIDPair(ctx, user.ID, "manga", 10, 20); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	malWrites := 0
	aniWrites := 0
	malChapters := 365
	malStatus := "reading"
	aniProgress := 115
	aniStatus := "CURRENT"

	mockTracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/manga/162032":
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":           162032,
					"title":        "Guimi Zhi Zhu",
					"media_type":   "novel",
					"status":       "finished",
					"num_chapters": 366,
					"num_volumes":  18,
					"my_list_status": map[string]any{
						"status":            malStatus,
						"num_chapters_read": malChapters,
						"num_volumes_read":  18,
					},
				})
				return
			}
			_ = r.ParseForm()
			malWrites++
			malStatus = r.Form.Get("status")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": malStatus, "num_chapters_read": 366, "num_volumes_read": 18, "finish_date": "2026-12-08"})

		case r.URL.Path == "/manga/13" || r.URL.Path == "/manga/13/my_list_status":
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":           13,
					"title":        "One Piece",
					"media_type":   "manga",
					"status":       "currently_publishing",
					"num_chapters": 1130,
					"num_volumes":  110,
					"my_list_status": map[string]any{
						"status":            "reading",
						"num_chapters_read": 1130,
						"num_volumes_read":  110,
					},
				})
				return
			}
			_ = r.ParseForm()
			malWrites++
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "reading", "num_chapters_read": 1131, "num_volumes_read": 110})

		case r.URL.Path == "/graphql":
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch {
			case containsAny(body.Query, "Viewer"):
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Viewer": map[string]any{"id": 1, "name": "test"}}})
			case containsAny(body.Query, "SaveMediaListEntry"):
				aniWrites++
				aniStatus = "COMPLETED"
				aniProgress = 116
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{"id": 99, "status": aniStatus, "progress": aniProgress, "progressVolumes": 27}}})
			case containsAny(body.Query, "MediaList"):
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": map[string]any{"id": 99, "status": aniStatus, "progress": aniProgress, "progressVolumes": 27}}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{
					"id":       30025,
					"type":     "MANGA",
					"format":   "MANGA",
					"status":   "FINISHED",
					"chapters": 116,
					"volumes":  27,
					"title":    map[string]any{"romaji": "Fullmetal Alchemist"},
				}}})
			}
		}
	}))
	defer mockTracker.Close()

	tokMAL, _ := crypto.Encrypt("mal-tok", server.encKey)
	tokAni, _ := crypto.Encrypt("ani-tok", server.encKey)
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "mal-a", UserID: user.ID, Tracker: "myanimelist", AccessToken: tokMAL, IsEnabled: true, SyncAnime: true, SyncManga: true})
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "ani-a", UserID: user.ID, Tracker: "anilist", AccessToken: tokAni, IsEnabled: true, SyncAnime: true, SyncManga: true})
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-a", UserID: user.ID, Tracker: "trakt", AccessToken: tokMAL, IsEnabled: true, SyncAnime: true})

	multi := trackersync.NewMultiDispatcher(db, server.encKey, mockTracker.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(mockTracker.URL + "/graphql")},
		[]gomal.ClientOption{gomal.WithBaseURL(mockTracker.URL)},
		[]gotrakt.ClientOption{gotrakt.WithBaseURL(mockTracker.URL)},
		[]gosimkl.ClientOption{gosimkl.WithBaseURL(mockTracker.URL)},
	)
	multi.SetMappingsService(mapSvc)

	post := func(path string, payload map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tokResp.Token)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		return rr
	}

	// 1. Input hygiene checks
	if rr := post("/api/v1/scrobble", map[string]any{"title": "Frieren", "media_type": "anime", "season": 1, "episode": 0, "identifiers": map[string]any{"mal_id": 52991}}); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("episode 0 on anime must return 422, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := post("/api/v1/scrobble", map[string]any{"title": "Frieren", "media_type": "anime", "season": 1, "episode": 1, "chapter": 5, "identifiers": map[string]any{"mal_id": 52991}}); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("chapter field on explicit anime must return 422, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := post("/api/v1/scrobble/reading", map[string]any{"title": "Some Manga", "media_type": "manga", "chapter": 0, "identifiers": map[string]any{"mal_id": 162032}}); rr.Code != http.StatusBadRequest {
		t.Fatalf("chapter 0 with no volume must return 400, got %d: %s", rr.Code, rr.Body.String())
	}

	// 2. Conflicted reading link must NOT calculate volume from rejected community mapping
	rrConflict := post("/api/v1/scrobble/reading", map[string]any{
		"title": "Link Conflict Work", "media_type": "manga", "chapter": 5,
		"identifiers": map[string]any{"anilist_id": 10, "mal_id": 30}, "trackers": []string{"myanimelist"},
	})
	if rrConflict.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for review-gated pair, got %d: %s", rrConflict.Code, rrConflict.Body.String())
	}
	var conflictBody map[string]any
	_ = json.Unmarshal(rrConflict.Body.Bytes(), &conflictBody)
	if conflictBody["volume"] != nil || conflictBody["volume_source"] != "unknown" {
		t.Fatalf("conflicted link inherited volume from rejected mapping: %+v", conflictBody)
	}

	// Drain outbox repo directly for bounds verification
	repo := server.outboxRepo
	process := func(item *model.OutboxItem) error {
		return multi.Dispatch(ctx, item)
	}

	// 3. MAL finished novel (366 ch, 18 vol): chapter 367 and volume 19 are superseded with 0 MAL writes!
	vol18 := 18
	if err := process(&model.OutboxItem{ID: "mal-over-ch", UserID: user.ID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Guimi Zhi Zhu", EpisodeNumber: 367, VolumeNumber: &vol18}); !isErr(err, outbox.ErrSuperseded) {
		t.Fatalf("chapter 367 > 366 expected ErrSuperseded, got %v", err)
	}
	vol19 := 19
	if err := process(&model.OutboxItem{ID: "mal-over-vol", UserID: user.ID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Guimi Zhi Zhu", EpisodeNumber: 0, VolumeNumber: &vol19}); !isErr(err, outbox.ErrSuperseded) {
		t.Fatalf("volume 19 > 18 expected ErrSuperseded, got %v", err)
	}
	if malWrites != 0 {
		t.Fatalf("out-of-bounds reading calls mutated MAL: writes=%d", malWrites)
	}

	// 4. AniList finished manga (116 ch, 27 vol): chapter 117 and volume 28 are superseded with 0 AniList writes!
	vol27 := 27
	if err := process(&model.OutboxItem{ID: "ani-over-ch", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:30025", SeriesTitle: "Fullmetal Alchemist", EpisodeNumber: 117, VolumeNumber: &vol27}); !isErr(err, outbox.ErrSuperseded) {
		t.Fatalf("AniList chapter 117 > 116 expected ErrSuperseded, got %v", err)
	}
	vol28 := 28
	if err := process(&model.OutboxItem{ID: "ani-over-vol", UserID: user.ID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:30025", SeriesTitle: "Fullmetal Alchemist", EpisodeNumber: 0, VolumeNumber: &vol28}); !isErr(err, outbox.ErrSuperseded) {
		t.Fatalf("AniList volume 28 > 27 expected ErrSuperseded, got %v", err)
	}
	if aniWrites != 0 {
		t.Fatalf("out-of-bounds reading calls mutated AniList: writes=%d", aniWrites)
	}

	// 5. Releasing manga (One Piece, status="currently_publishing"): chapter 1131 > stale 1130 IS allowed!
	if err := process(&model.OutboxItem{ID: "mal-releasing-next", UserID: user.ID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:13", SeriesTitle: "One Piece", EpisodeNumber: 1131}); err != nil {
		t.Fatalf("releasing manga ch 1131 should advance, got err=%v", err)
	}
	if malWrites != 1 {
		t.Fatalf("expected 1 MAL write for releasing manga, got %d", malWrites)
	}
	_ = repo
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && bytes.Contains([]byte(s), []byte(sub)) {
			return true
		}
	}
	return false
}

func isErr(err, target error) bool {
	if err == nil {
		return false
	}
	for e := err; e != nil; {
		if e == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := e.(unwrapper)
		if !ok {
			break
		}
		e = u.Unwrap()
	}
	return false
}
