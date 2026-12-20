package api

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	trackersync "github.com/dango-service/dango/internal/sync"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestDetectiveConanS25E03MapsToAbsolute806AcrossAniListAndMAL(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0o755); err != nil {
		t.Fatal(err)
	}
	conanMapping := `{
		"anidb:266:R": {"tvdb_show:72454:s25": {"804-886": "1-83"}},
		"anilist:235": {"mal:235": {"1-1218": "1-1218"}, "tvdb_show:72454:s25": {"804-886": "1-83"}},
		"mal:235": {"anilist:235": {"1-1218": "1-1218"}, "tvdb_show:72454:s25": {"804-886": "1-83"}},
		"tvdb_show:72454:s25": {"anidb:266:R": {"1-83": "804-886"}, "anilist:235": {"1-83": "804-886"}, "mal:235": {"1-83": "804-886"}}
	}`
	if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(conanMapping), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist","myanimelist"]}`); err != nil {
		t.Fatal(err)
	}
	token, err := crypto.Encrypt("fixture-token", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, trk := range []string{"anilist", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: "auth-" + trk, UserID: user.ID, Tracker: trk, AccessToken: token, ClientID: "cid", IsEnabled: true, SyncAnime: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	plexServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/library/metadata/conan-show" {
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"conan-show","type":"show","title":"Detective Conan","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://72454"}]}]}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer plexServer.Close()

	if err := db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "plex-conan", UserID: user.ID, ServerType: "plex", ServerURL: plexServer.URL,
		ServerToken: token, RemoteUserID: "plex-u", RemoteUsername: user.Username, WebhookSecret: "conan-sec", IsActive: true,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var gotAniListMedia, gotAniListProgress, gotMALID, gotMALProgress int
	trackerRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Host, "anilist") || strings.HasPrefix(r.URL.Path, "/graphql"):
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "Viewer"):
				fmt.Fprint(w, `{"data":{"Viewer":{"id":1}}}`)
			case strings.Contains(req.Query, "SaveMediaListEntry"):
				gotAniListMedia = int(req.Variables["mediaId"].(float64))
				gotAniListProgress = int(req.Variables["progress"].(float64))
				fmt.Fprintf(w, `{"data":{"SaveMediaListEntry":{"id":1,"mediaId":%d,"status":"CURRENT","progress":%d}}}`, gotAniListMedia, gotAniListProgress)
			case strings.Contains(req.Query, "MediaList("):
				fmt.Fprint(w, `{"data":{"MediaList":{"id":1,"mediaId":235,"status":"CURRENT","progress":805}}}`)
			default:
				fmt.Fprint(w, `{"data":{"Media":{"id":235,"idMal":235,"title":{"romaji":"Meitantei Conan"},"format":"TV","status":"RELEASING","episodes":null}}}`)
			}
		default:
			if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/anime/235/my_list_status") {
				_ = r.ParseForm()
				gotMALID = 235
				_, _ = fmt.Sscan(r.PostForm.Get("num_watched_episodes"), &gotMALProgress)
				fmt.Fprintf(w, `{"status":"watching","num_episodes_watched":%d}`, gotMALProgress)
				return
			}
			if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/anime/235") {
				fmt.Fprint(w, `{"id":235,"title":"Detective Conan","num_episodes":0,"status":"currently_airing","my_list_status":{"status":"watching","num_episodes_watched":805}}`)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer trackerRemote.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	field, _ := mw.CreateFormField("payload")
	_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"ep-s25e03","type":"episode","index":3,"parentIndex":25,"title":"Episode 3","grandparentTitle":"Detective Conan","grandparentRatingKey":"conan-show","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Unix())
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/conan-sec", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("plex webhook failed: %d %s", rec.Code, rec.Body.String())
	}

	pending, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("expected 2 outbox tasks, got %+v err=%v", pending, err)
	}
	dispatcher := trackersync.NewMultiDispatcher(
		db, s.encKey, trackerRemote.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(trackerRemote.URL + "/graphql")},
		[]gomal.ClientOption{gomal.WithBaseURL(trackerRemote.URL)},
		nil, nil,
	)
	dispatcher.SetMappingsService(s.mappingsSvc)
	for i := range pending {
		if err := dispatcher.Dispatch(ctx, &pending[i]); err != nil {
			t.Fatalf("dispatch %s failed: %v", pending[i].Tracker, err)
		}
		_ = s.outboxRepo.MarkCompleted(ctx, pending[i].ID)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAniListMedia != 235 || gotAniListProgress != 806 {
		t.Fatalf("AniList Detective Conan S25E03 => media=%d progress=%d (want 235, 806)", gotAniListMedia, gotAniListProgress)
	}
	if gotMALID != 235 || gotMALProgress != 806 {
		t.Fatalf("MAL Detective Conan S25E03 => id=%d progress=%d (want 235, 806)", gotMALID, gotMALProgress)
	}
}

func TestReadingCompletionAndFinishDateAcrossMangaAndNovels(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	token, err := crypto.Encrypt("fixture-token", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, trk := range []string{"anilist", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: "auth-" + trk, UserID: user.ID, Tracker: trk, AccessToken: token, ClientID: "cid", IsEnabled: true, SyncManga: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	type catalogEntry struct {
		format   string
		status   string
		chapters int
		volumes  int
	}
	catalog := map[int]catalogEntry{
		1001: {format: "MANGA", status: "FINISHED", chapters: 50, volumes: 5},
		1002: {format: "MANGA", status: "RELEASING", chapters: 100, volumes: 10},
		1003: {format: "NOVEL", status: "FINISHED", chapters: 0, volumes: 8},
		1004: {format: "NOVEL", status: "FINISHED", chapters: 366, volumes: 8},
	}

	var mu sync.Mutex
	malStates := map[int]map[string]any{}
	aniStates := map[int]map[string]any{}

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/graphql" {
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "Viewer"):
				fmt.Fprint(w, `{"data":{"Viewer":{"id":1}}}`)
			case strings.Contains(req.Query, "SaveMediaListEntry"):
				id := int(req.Variables["mediaId"].(float64))
				st := aniStates[id]
				if st == nil {
					st = map[string]any{"id": id, "mediaId": id, "status": "CURRENT", "progress": 0, "progressVolumes": 0}
					aniStates[id] = st
				}
				if v, ok := req.Variables["status"].(string); ok && v != "" {
					st["status"] = v
				}
				if v, ok := req.Variables["progress"].(float64); ok {
					st["progress"] = int(v)
				}
				if v, ok := req.Variables["progressVolumes"].(float64); ok {
					st["progressVolumes"] = int(v)
				}
				if v, ok := req.Variables["completedAt"]; ok {
					st["completedAt"] = v
				}
				if v, ok := req.Variables["startedAt"]; ok {
					st["startedAt"] = v
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": st}})
			case strings.Contains(req.Query, "MediaList("):
				id := int(req.Variables["mediaId"].(float64))
				if st := aniStates[id]; st != nil {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": st}})
					return
				}
				w.WriteHeader(404)
				fmt.Fprint(w, `{"errors":[{"message":"Not Found","status":404}]}`)
			default:
				id := int(req.Variables["id"].(float64))
				c := catalog[id]
				var chapPtr, volPtr *int
				if c.chapters > 0 {
					chapPtr = &c.chapters
				}
				if c.volumes > 0 {
					volPtr = &c.volumes
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{
					"id": id, "idMal": id, "type": "MANGA", "format": c.format, "status": c.status,
					"chapters": chapPtr, "volumes": volPtr, "title": map[string]any{"romaji": fmt.Sprintf("Work %d", id)},
				}}})
			}
			return
		}
		// MAL endpoints
		var id int
		if _, err := fmt.Sscanf(r.URL.Path, "/manga/%d", &id); err == nil {
			c := catalog[id]
			malStatus := "finished"
			if c.status == "RELEASING" {
				malStatus = "currently_publishing"
			}
			malFormat := "manga"
			if c.format == "NOVEL" {
				malFormat = "light_novel"
			}
			if r.Method == http.MethodPatch {
				_ = r.ParseForm()
				st := malStates[id]
				if st == nil {
					st = map[string]any{"status": "reading", "num_chapters_read": 0, "num_volumes_read": 0}
					malStates[id] = st
				}
				if v := r.PostForm.Get("status"); v != "" {
					st["status"] = v
				}
				if v := r.PostForm.Get("num_chapters_read"); v != "" {
					var n int
					_, _ = fmt.Sscan(v, &n)
					st["num_chapters_read"] = n
				}
				if v := r.PostForm.Get("num_volumes_read"); v != "" {
					var n int
					_, _ = fmt.Sscan(v, &n)
					st["num_volumes_read"] = n
				}
				if v, ok := r.PostForm["finish_date"]; ok && len(v) > 0 {
					st["finish_date"] = v[0]
				}
				if v, ok := r.PostForm["start_date"]; ok && len(v) > 0 {
					st["start_date"] = v[0]
				}
				_ = json.NewEncoder(w).Encode(st)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "title": fmt.Sprintf("Work %d", id), "media_type": malFormat,
				"num_chapters": c.chapters, "num_volumes": c.volumes, "status": malStatus,
				"my_list_status": malStates[id],
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer remote.Close()

	dispatcher := trackersync.NewMultiDispatcher(
		db, s.encKey, remote.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(remote.URL + "/graphql")},
		[]gomal.ClientOption{gomal.WithBaseURL(remote.URL)},
		nil, nil,
	)

	sendAndDispatch := func(payload string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading", strings.NewReader(payload))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("reading webhook %s => %d %s", payload, rec.Code, rec.Body.String())
		}
		items, err := s.outboxRepo.FetchPending(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		for i := range items {
			if err := dispatcher.Dispatch(ctx, &items[i]); err != nil {
				t.Fatalf("dispatch %s failed: %v", items[i].Tracker, err)
			}
			if err := s.outboxRepo.MarkCompleted(ctx, items[i].ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Finished Manga (1001, 50 chapters): ch 50 completes & sets finish_date on both MAL and AniList.
	sendAndDispatch(`{"title":"Work 1001","media_type":"manga","chapter":50,"identifiers":{"anilist_id":1001,"mal_id":1001}}`)
	// 2. Releasing Manga (1002, 100 chapters): ch 100 stays CURRENT / reading (must NOT complete).
	sendAndDispatch(`{"title":"Work 1002","media_type":"manga","chapter":100,"identifiers":{"anilist_id":1002,"mal_id":1002}}`)
	// 3. Finished Novel tracked by volumes (1003, 0 chapters, 8 volumes): volume 8 without chapter completes & sets finish_date!
	sendAndDispatch(`{"title":"Work 1003","media_type":"novel","volume":8,"identifiers":{"anilist_id":1003,"mal_id":1003}}`)
	// 4. Finished Novel with known chapters (1004, 366 chapters, 8 volumes): vol 8 + ch 350 stays CURRENT, then ch 366 completes!
	sendAndDispatch(`{"title":"Work 1004","media_type":"novel","chapter":350,"volume":8,"identifiers":{"anilist_id":1004,"mal_id":1004}}`)
	if malStates[1004]["status"] != "reading" || aniStates[1004]["status"] != "CURRENT" {
		t.Fatalf("novel 1004 completed early at ch 350/366: mal=%+v ani=%+v", malStates[1004], aniStates[1004])
	}
	sendAndDispatch(`{"title":"Work 1004","media_type":"novel","chapter":366,"volume":8,"identifiers":{"anilist_id":1004,"mal_id":1004}}`)

	wantDate := time.Now().UTC().Format(time.DateOnly)
	for _, finishedID := range []int{1001, 1003, 1004} {
		if malStates[finishedID]["status"] != "completed" || malStates[finishedID]["finish_date"] != wantDate {
			t.Fatalf("MAL work %d did not complete with finish_date %q: %+v", finishedID, wantDate, malStates[finishedID])
		}
		if aniStates[finishedID]["status"] != "COMPLETED" || aniStates[finishedID]["completedAt"] == nil {
			t.Fatalf("AniList work %d did not complete with completedAt: %+v", finishedID, aniStates[finishedID])
		}
	}
	if malStates[1002]["status"] != "reading" || malStates[1002]["finish_date"] != nil {
		t.Fatalf("releasing MAL manga 1002 must NOT complete: %+v", malStates[1002])
	}
	if aniStates[1002]["status"] != "CURRENT" || aniStates[1002]["completedAt"] != nil {
		t.Fatalf("releasing AniList manga 1002 must NOT complete: %+v", aniStates[1002])
	}

	// Verify GET /api/v1/events returns finished_at on completed reading events!
	evRec := httptest.NewRecorder()
	s.ServeHTTP(evRec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=30", session, nil))
	if evRec.Code != http.StatusOK {
		t.Fatalf("events fetch failed: %d", evRec.Code)
	}
	var events []map[string]any
	if err := json.Unmarshal(evRec.Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	foundFinished := 0
	for _, ev := range events {
		after, _ := ev["sync_after"].(map[string]any)
		if after != nil && after["status"] == "completed" || (after != nil && after["status"] == "COMPLETED") {
			if after["finished_at"] == wantDate {
				foundFinished++
			}
		}
	}
	if foundFinished < 6 {
		t.Fatalf("expected at least 6 completed reading events (3 works x 2 trackers) returning finished_at=%q, got %d", wantDate, foundFinished)
	}
}

func TestSeriesAndReadingRewatchDatesOptionAndRepeatCounterE2E(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	// 1. Verify defaults via GET /api/v1/integrations/sync-options: both rewatch/reread date flags must default to false.
	optRec := httptest.NewRecorder()
	s.ServeHTTP(optRec, authenticatedRequest(http.MethodGet, "/api/v1/integrations/sync-options", session, nil))
	if optRec.Code != http.StatusOK {
		t.Fatalf("get sync-options failed: %d %s", optRec.Code, optRec.Body.String())
	}
	var opts map[string]any
	if err := json.Unmarshal(optRec.Body.Bytes(), &opts); err != nil {
		t.Fatal(err)
	}
	if opts["rule_update_dates_on_rewatch"] != false || opts["rule_update_dates_on_reread"] != false {
		t.Fatalf("expected rewatch/reread date flags to default false, got %+v", opts)
	}

	// Setup anime & trackers (MAL + AniList) with existing completed entry + dates.
	token, _ := crypto.Encrypt("tok", s.encKey)
	for _, trk := range []string{"anilist", "myanimelist"} {
		_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: "auth-" + trk, UserID: user.ID, Tracker: trk, AccessToken: token, ClientID: "cid", IsEnabled: true, SyncAnime: true, SyncManga: true,
		})
	}
	if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:555:s1":{"anilist:555":{"1-12":"1-12"},"mal:555":{"1-12":"1-12"}}}`), 0o600)
	s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist","myanimelist"]}`)

	var mu sync.Mutex
	malAnime := map[string]any{"status": "completed", "num_episodes_watched": 12, "num_times_rewatched": 0, "is_rewatching": false, "start_date": "2024-01-01", "finish_date": "2024-01-12"}
	aniAnime := map[string]any{"id": 1, "mediaId": 555, "status": "COMPLETED", "progress": 12, "repeat": 0, "startedAt": map[string]int{"year": 2024, "month": 1, "day": 1}, "completedAt": map[string]int{"year": 2024, "month": 1, "day": 12}}

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/graphql" {
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "Viewer"):
				fmt.Fprint(w, `{"data":{"Viewer":{"id":1}}}`)
			case strings.Contains(req.Query, "MediaList("):
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": aniAnime}})
			case strings.Contains(req.Query, "SaveMediaListEntry"):
				if v, ok := req.Variables["status"].(string); ok {
					aniAnime["status"] = v
				}
				if v, ok := req.Variables["progress"].(float64); ok {
					aniAnime["progress"] = int(v)
				}
				if v, ok := req.Variables["repeat"].(float64); ok {
					aniAnime["repeat"] = int(v)
				}
				if v, ok := req.Variables["startedAt"]; ok {
					aniAnime["startedAt"] = v
				}
				if v, ok := req.Variables["completedAt"]; ok {
					aniAnime["completedAt"] = v
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": aniAnime}})
			default:
				fmt.Fprint(w, `{"data":{"Media":{"id":555,"idMal":555,"title":{"romaji":"Rewatch Test"},"format":"TV","status":"FINISHED","episodes":12}}}`)
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/anime/555") {
			if r.Method == http.MethodPatch {
				_ = r.ParseForm()
				if v := r.PostForm.Get("status"); v != "" {
					malAnime["status"] = v
				}
				if v := r.PostForm.Get("num_watched_episodes"); v != "" {
					var n int
					_, _ = fmt.Sscan(v, &n)
					malAnime["num_episodes_watched"] = n
				}
				if v := r.PostForm.Get("num_times_rewatched"); v != "" {
					var n int
					_, _ = fmt.Sscan(v, &n)
					malAnime["num_times_rewatched"] = n
				}
				if v := r.PostForm.Get("is_rewatching"); v != "" {
					malAnime["is_rewatching"] = v == "true"
				}
				if v, ok := r.PostForm["start_date"]; ok && len(v) > 0 {
					malAnime["start_date"] = v[0]
				}
				if v, ok := r.PostForm["finish_date"]; ok && len(v) > 0 {
					malAnime["finish_date"] = v[0]
				}
				_ = json.NewEncoder(w).Encode(malAnime)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 555, "title": "Rewatch Test", "num_episodes": 12, "status": "finished_airing", "my_list_status": malAnime})
			return
		}
		http.NotFound(w, r)
	}))
	defer remote.Close()

	plexRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"show555","type":"show","title":"Rewatch Test","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"tvdb://555"}]}]}}`)
	}))
	defer plexRemote.Close()
	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "plex-rw", UserID: user.ID, ServerType: "plex", ServerURL: plexRemote.URL,
		ServerToken: token, RemoteUserID: "u", RemoteUsername: user.Username, WebhookSecret: "rw-sec", IsActive: true,
	})

	dispatcher := trackersync.NewMultiDispatcher(
		db, s.encKey, remote.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(remote.URL + "/graphql")},
		[]gomal.ClientOption{gomal.WithBaseURL(remote.URL)},
		nil, nil,
	)
	dispatcher.SetMappingsService(s.mappingsSvc)

	triggerPlex := func(ep int, at time.Time) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		field, _ := mw.CreateFormField("payload")
		_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"ep%d","type":"episode","index":%d,"parentIndex":1,"title":"Ep","grandparentTitle":"Rewatch Test","grandparentRatingKey":"show555","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, ep, ep, at.Unix())
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/rw-sec", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("plex ep%d: %d %s", ep, rec.Code, rec.Body.String())
		}
		items, _ := s.outboxRepo.FetchPending(ctx, 10)
		for i := range items {
			if err := dispatcher.Dispatch(ctx, &items[i]); err != nil {
				t.Fatalf("dispatch %s ep%d: %v", items[i].Tracker, ep, err)
			}
			_ = s.outboxRepo.MarkCompleted(ctx, items[i].ID)
		}
	}

	// Cycle 1: default UpdateDatesOnRewatch == false -> preserves 2024-01-01 / 2024-01-12 while incrementing repeat counter from 0 to 1!
	triggerPlex(1, time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC))
	triggerPlex(12, time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC))

	mu.Lock()
	if malAnime["num_times_rewatched"] != 1 || malAnime["start_date"] != "2024-01-01" || malAnime["finish_date"] != "2024-01-12" {
		t.Fatalf("MAL default rewatch failed: %+v", malAnime)
	}
	if aniAnime["repeat"] != 1 {
		t.Fatalf("AniList default rewatch repeat count = %v, want 1", aniAnime["repeat"])
	}
	aniStarted, _ := aniAnime["startedAt"].(map[string]int)
	if aniStarted["year"] != 2024 {
		t.Fatalf("AniList default rewatch overwrote startedAt: %+v", aniAnime["startedAt"])
	}
	mu.Unlock()

	// Cycle 2: enable rule_update_dates_on_rewatch via API -> updates dates AND increments repeat counter from 1 to 2!
	saveRec := httptest.NewRecorder()
	s.ServeHTTP(saveRec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, strings.NewReader(`{"rule_update_dates_on_rewatch":true,"rule_update_dates_on_reread":true}`)))
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save sync-options failed: %d %s", saveRec.Code, saveRec.Body.String())
	}

	triggerPlex(1, time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC))
	triggerPlex(12, time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC))

	mu.Lock()
	if malAnime["num_times_rewatched"] != 2 || malAnime["start_date"] != "2026-12-06" || malAnime["finish_date"] != "2026-12-08" {
		t.Fatalf("MAL opt-in rewatch failed: %+v", malAnime)
	}
	if aniAnime["repeat"] != 2 {
		t.Fatalf("AniList opt-in rewatch repeat count = %v, want 2", aniAnime["repeat"])
	}
	// Note: SaveMediaListEntry encodes FuzzyDate with pointer ints; verify year 2026.
	b, _ := json.Marshal(aniAnime)
	if !strings.Contains(string(b), `"year":2026`) || !strings.Contains(string(b), `"day":8`) {
		t.Fatalf("AniList opt-in rewatch did not update dates to 2026-12-08: %s", string(b))
	}
	mu.Unlock()

	// Verify GET /api/v1/integrations reflects both persisted flags under sync.
	statusRec := httptest.NewRecorder()
	s.ServeHTTP(statusRec, authenticatedRequest(http.MethodGet, "/api/v1/integrations", session, nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("integrations failed: %d", statusRec.Code)
	}
	var statusBody struct {
		Sync map[string]any `json:"sync"`
	}
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusBody); err != nil {
		t.Fatal(err)
	}
	if statusBody.Sync["rule_update_dates_on_rewatch"] != true || statusBody.Sync["rule_update_dates_on_reread"] != true {
		t.Fatalf("integrations did not expose persisted rewatch/reread date flags: %+v", statusBody.Sync)
	}
	_ = io.Discard
}
