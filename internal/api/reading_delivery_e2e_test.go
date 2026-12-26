package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestFirstReadingReceiptDateSurvivesTrackerBridge(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	key := bytes.Repeat([]byte{7}, 32)
	token, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "mal-date", UserID: user.ID, Tracker: "myanimelist", AccessToken: token, ClientID: "fixture-client", IsEnabled: true, SyncManga: true}); err != nil {
		t.Fatal(err)
	}
	var gotDate string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/manga/113138":
			fmt.Fprint(w, `{"id":113138,"title":"Jujutsu Kaisen","media_type":"manga","num_chapters":271,"status":"finished"}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/manga/113138/my_list_status":
			gotDate = r.PostFormValue("start_date")
			fmt.Fprintf(w, `{"status":"reading","num_chapters_read":1,"start_date":%q}`, gotDate)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	post := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading", strings.NewReader(`{"title":"Jujutsu Kaisen","media_type":"manga","chapter":1,"identifiers":{"mal_id":113138}}`))
	post.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, post)
	if response.Code != http.StatusAccepted {
		t.Fatalf("reading webhook: %d %s", response.Code, response.Body.String())
	}
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %+v %v", items, err)
	}
	wantDate := items[0].CreatedAt.UTC().Format(time.DateOnly)
	dispatcher := trackersync.NewMultiDispatcher(db, key, remote.Client(), nil, []gomal.ClientOption{gomal.WithBaseURL(remote.URL)}, nil, nil)
	if err := dispatcher.Dispatch(ctx, &items[0]); err != nil {
		t.Fatal(err)
	}
	if gotDate != wantDate {
		t.Fatalf("MAL start date = %q, want %q", gotDate, wantDate)
	}
	snapshot, err := db.GetUndoSnapshot(ctx, items[0].ID)
	if err != nil || snapshot == nil || snapshot.After.StartedAt == nil || *snapshot.After.StartedAt != wantDate {
		t.Fatalf("confirmed date snapshot: %+v %v", snapshot, err)
	}
	states, err := db.GetEventStates(ctx, items[0].ID)
	if err != nil || states == nil || states.After.StartedAt == nil || *states.After.StartedAt != wantDate {
		t.Fatalf("confirmed timeline state: %+v %v", states, err)
	}
}

func TestFirstDirectAnimeReceiptDateReachesMALAcrossBridge(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	key := bytes.Repeat([]byte{7}, 32)
	token, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "mal-video-date", UserID: user.ID, Tracker: "myanimelist", AccessToken: token, ClientID: "fixture-client", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateOverride(ctx, &model.OverrideRule{ID: "mal-video-match", UserID: user.ID, SourceProvider: "mal", SourceID: "52991", TargetProvider: "mal", TargetID: "52991", SrcStart: 1, SrcEnd: 28, TargetRange: "1-28"}); err != nil {
		t.Fatal(err)
	}
	var gotDate string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/anime/52991":
			fmt.Fprint(w, `{"id":52991,"title":"Frieren","num_episodes":28,"status":"finished_airing"}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/anime/52991/my_list_status":
			gotDate = r.PostFormValue("start_date")
			fmt.Fprintf(w, `{"status":"watching","num_episodes_watched":1,"start_date":%q}`, gotDate)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	post := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", strings.NewReader(`{"title":"Frieren","media_type":"anime","episode":1,"identifiers":{"mal_id":52991},"trackers":["myanimelist"]}`))
	post.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, post)
	if response.Code != http.StatusAccepted {
		t.Fatalf("scrobble: %d %s", response.Code, response.Body.String())
	}
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %+v %v", items, err)
	}
	wantDate := items[0].CreatedAt.UTC().Format(time.DateOnly)
	dispatcher := trackersync.NewMultiDispatcher(db, key, remote.Client(), nil, []gomal.ClientOption{gomal.WithBaseURL(remote.URL)}, nil, nil)
	if err := dispatcher.Dispatch(ctx, &items[0]); err != nil {
		t.Fatal(err)
	}
	states, err := db.GetEventStates(ctx, items[0].ID)
	if gotDate != wantDate || err != nil || states == nil || states.After.StartedAt == nil || *states.After.StartedAt != wantDate {
		t.Fatalf("request date=%q want=%q state=%+v err=%v", gotDate, wantDate, states, err)
	}
}

func TestChapterOnlyReadingUsesUpdatedVolumeInTrackerWrite(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	const edition = `"type":"manga","title":"Jujutsu Kaisen","mal_id":113138,"anilist_id":101517`
	dir := filepath.Join(s.cfg.DataDir, "mappings")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "community_mapping.json"), []byte("[{"+edition+"}]"), 0600); err != nil {
		t.Fatal(err)
	}
	var downloads, writes atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/mapping.json":
			downloads.Add(1)
			fmt.Fprint(w, "[{"+edition+`,"volumes":{"21":190,"22":199}}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/manga/113138":
			fmt.Fprint(w, `{"id":113138,"title":"Jujutsu Kaisen","media_type":"manga","num_chapters":271,"my_list_status":{"status":"reading","num_chapters_read":193}}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/manga/113138/my_list_status":
			writes.Add(1)
			if r.PostFormValue("num_chapters_read") != "194" || r.PostFormValue("num_volumes_read") != "22" {
				t.Errorf("unexpected tracker write: %v", r.PostForm)
			}
			fmt.Fprint(w, `{"status":"reading","num_chapters_read":194,"num_volumes_read":22}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	settings, err := json.Marshal(mappingRefreshSettings{MangaURL: remote.URL + "/mapping.json"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, mappingRefreshSettingsKey, string(settings)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.PrepareReadingMappings(ctx); err != nil {
			t.Fatal(err)
		}
	}
	key := bytes.Repeat([]byte{7}, 32)
	token, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "mal-fixture", UserID: user.ID, Tracker: "myanimelist", AccessToken: token, ClientID: "fixture-client", IsEnabled: true, SyncManga: true}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading", strings.NewReader(`{"title":"Jujutsu Kaisen","media_type":"manga","chapter":194,"identifiers":{"mal_id":113138}}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var receipt struct {
		Volume int
		Source string `json:"volume_source"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &receipt) != nil || receipt.Volume != 22 || receipt.Source != "community_mapping" {
		t.Fatal(rec.Body.String())
	}
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending items: %v, %v", items, err)
	}
	dispatcher := trackersync.NewMultiDispatcher(db, key, remote.Client(), nil, []gomal.ClientOption{gomal.WithBaseURL(remote.URL)}, nil, nil)
	dispatcher.SetMappingsService(s.MappingsService())
	if err := dispatcher.Dispatch(ctx, &items[0]); err != nil {
		t.Fatal(err)
	}
	if downloads.Load() != 1 || writes.Load() != 1 {
		t.Fatalf("downloads=%d tracker writes=%d", downloads.Load(), writes.Load())
	}
}

func TestAdultReadingIsPrivateOnAniListAndSkippedOnMAL(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	rules, err := db.GetSyncRules(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules.PrivateAdultReading = true
	if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{7}, 32)
	token, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker + "-privacy", UserID: user.ID, Tracker: tracker, AccessToken: token, ClientID: "fixture-client", IsEnabled: true, SyncManga: true}); err != nil {
			t.Fatal(err)
		}
	}
	var privateWrites atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var query struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(query.Query, "Viewer"):
			fmt.Fprint(w, `{"data":{"Viewer":{"id":777,"name":"fixture"}}}`)
		case strings.Contains(query.Query, "SaveMediaListEntry"):
			if query.Variables["private"] != true {
				t.Error("mutation did not request private visibility")
			}
			privateWrites.Add(1)
			payload := map[string]any{
				"id":       1,
				"mediaId":  152284,
				"status":   "CURRENT",
				"progress": 3,
				"private":  true,
			}
			if startedAt, ok := query.Variables["startedAt"]; ok && startedAt != nil {
				payload["startedAt"] = startedAt
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"SaveMediaListEntry": payload},
			})
		case strings.Contains(query.Query, "MediaList("):
			fmt.Fprint(w, `{"data":{"MediaList":null}}`)
		default:
			fmt.Fprint(w, `{"data":{"Media":{"id":152284,"type":"MANGA","isAdult":true,"title":{"romaji":"Example"},"format":"MANGA","status":"RELEASING"}}}`)
		}
	}))
	defer remote.Close()
	post := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading", strings.NewReader(`{"title":"Example","media_type":"manga","chapter":3,"identifiers":{"anilist_id":152284}}`))
	post.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, post)
	if response.Code != http.StatusAccepted {
		t.Fatalf("webhook: %d %s", response.Code, response.Body.String())
	}
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("pending: %+v %v", items, err)
	}
	dispatcher := trackersync.NewMultiDispatcher(db, key, remote.Client(), []goanilist.ClientOption{goanilist.WithBaseURL(remote.URL)}, nil, nil, nil)
	for i := range items {
		err := dispatcher.Dispatch(ctx, &items[i])
		if items[i].Tracker == "anilist" && err != nil {
			t.Fatalf("AniList dispatch: %v", err)
		}
		if items[i].Tracker == "myanimelist" && !errors.Is(err, outbox.ErrSuperseded) {
			t.Fatalf("MAL dispatch should be skipped: %v", err)
		}
	}
	if privateWrites.Load() != 1 {
		t.Fatalf("private writes = %d", privateWrites.Load())
	}
}

func TestReadingWebhookSyncsMALWhileAniListIdentityNeedsVisibleReview(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		progress, volumes, writes int
		status                    string
		rereading, skipMissing    bool
	}{
		{"advance_after_stale_skip", 164, 8, 1, "completed", false, false},
		{"already_confirmed_by_MAL", 170, 8, 0, "completed", false, false},
		{"volume_only_change", 170, 7, 1, "completed", false, false},
		{"preserve_newer_remote_progress", 171, 8, 0, "superseded", false, false},
		{"preserve_newer_remote_volume", 170, 9, 0, "superseded", false, false},
		{"resume_completed_but_rereading", 366, 3, 1, "completed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			key := bytes.Repeat([]byte{7}, 32)
			token, err := crypto.Encrypt("fixture-token", key)
			if err != nil {
				t.Fatal(err)
			}
			for _, tracker := range []string{"anilist", "myanimelist"} {
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker + "-fixture", UserID: user.ID, Tracker: tracker, AccessToken: token, ClientID: "fixture-client", IsEnabled: true, SyncManga: true}); err != nil {
					t.Fatal(err)
				}
			}
			rules, err := db.GetSyncRules(ctx, user.ID)
			if err != nil {
				t.Fatal(err)
			}
			skipMissing := tc.skipMissing
			rules.NovelSkipMissingReview = skipMissing
			if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
				t.Fatal(err)
			}
			old := &model.OutboxItem{ID: "stale-MAL", IdempotencyKey: outbox.GenerateIdempotencyKey(user.ID, "novel", "Lord of the Mysteries", 1, 170), UserID: user.ID, Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Lord of the Mysteries", SeasonNumber: 1, EpisodeNumber: 170, Status: "superseded"}
			if err := s.outboxRepo.Enqueue(ctx, old); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_playback_plans(event_id,user_id,tracker,target_id,plan_json) VALUES(?,?,?,'manga:mal:162032','{"skip":true,"progress":170,"status":"CURRENT"}')`, old.ID, user.ID, old.Tracker); err != nil {
				t.Fatal(err)
			}
			if tc.rereading {
				// Both a retained outbox row and a pruned, timeline-only event
				// represent confirmed progress from the original reading.
				for i, chapter := range []int{365, 366} {
					past := *old
					past.ID = fmt.Sprintf("first-read-%d", chapter)
					past.IdempotencyKey = outbox.GenerateIdempotencyKey(user.ID, "novel", old.SeriesTitle, 1, chapter)
					past.EpisodeNumber = chapter
					past.Status = "completed"
					if err := s.outboxRepo.Enqueue(ctx, &past); err != nil {
						t.Fatal(err)
					}
					if err := s.outboxRepo.MarkCompleted(ctx, past.ID); err != nil {
						t.Fatal(err)
					}
					if i == 1 {
						if _, err := db.SQLDB().ExecContext(ctx, "DELETE FROM sync_outbox WHERE id=?", past.ID); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			var writes atomic.Int32
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/graphql" {
					w.WriteHeader(404)
					_, _ = w.Write([]byte(`{"errors":[{"status":404,"message":"Not Found."}],"data":{"Media":null}}`))
					return
				}
				if strings.Contains(r.URL.Path, "manga/162032") {
					if r.Header.Get("Authorization") != "Bearer fixture-token" {
						t.Error("MAL request must use the saved OAuth token")
					}
					if r.Method == http.MethodPatch {
						_ = r.ParseForm()
						if r.Form.Get("num_chapters_read") != "170" {
							t.Errorf("wrong MAL chapter: %s", r.Form.Encode())
						}
						if r.Form.Get("num_volumes_read") != "8" {
							t.Errorf("wrong MAL volume: %s", r.Form.Encode())
						}
						if tc.rereading && (r.Form.Get("status") != "reading" || r.Form.Get("is_rereading") == "false") {
							t.Errorf("active reread was not preserved: %s", r.Form.Encode())
						}
						writes.Add(1)
						_, _ = fmt.Fprintf(w, `{"status":"reading","num_chapters_read":170,"num_volumes_read":8,"is_rereading":%t}`, tc.rereading)
						return
					}
					remoteStatus := "reading"
					if tc.rereading {
						remoteStatus = "completed"
					}
					_, _ = fmt.Fprintf(w, `{"id":162032,"title":"Lord of Mysteries","media_type":"novel","num_chapters":366,"my_list_status":{"status":%q,"num_chapters_read":%d,"num_volumes_read":%d,"is_rereading":%t}}`, remoteStatus, tc.progress, tc.volumes, tc.rereading)
					return
				}
				t.Errorf("unexpected tracker request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(404)
			}))
			defer remote.Close()
			dispatcher := trackersync.NewMultiDispatcher(db, key, remote.Client(), []goanilist.ClientOption{goanilist.WithBaseURL(remote.URL + "/graphql")}, []gomal.ClientOption{gomal.WithBaseURL(remote.URL)}, nil, nil)
			post := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewBufferString(`{"title":"Lord of the Mysteries","media_type":"novel","chapter":170,"volume":8,"identifiers":{"mal_id":162032}}`))
			post.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response := httptest.NewRecorder()
			s.ServeHTTP(response, post)
			if response.Code != http.StatusAccepted {
				t.Fatal(response.Body.String())
			}
			engine := outbox.NewEngine(s.outboxRepo, dispatcher)
			engineCtx, cancel := context.WithCancel(ctx)
			engine.Start(engineCtx)
			defer func() { cancel(); engine.Stop() }()
			deadline := time.Now().Add(10 * time.Second)
			var status string
			var aniStatus string
			wantAniStatus := "review"
			if skipMissing {
				wantAniStatus = "superseded"
			}
			for time.Now().Before(deadline) {
				_ = db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id=? UNION ALL SELECT status FROM sync_timeline WHERE id=? LIMIT 1`, old.ID, old.ID).Scan(&status)
				_ = db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE user_id=? AND tracker='anilist'`, user.ID).Scan(&aniStatus)
				if status == tc.status && aniStatus == wantAniStatus {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if status != tc.status || int(writes.Load()) != tc.writes {
				t.Fatalf("MAL result: status=%s writes=%d, want %s/%d", status, writes.Load(), tc.status, tc.writes)
			}
			if tc.writes == 0 {
				var snapshots int
				_ = db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_undo_snapshots WHERE event_id=?`, old.ID).Scan(&snapshots)
				if snapshots != 0 {
					t.Fatal("a remote no-op must not offer undo")
				}
			}
			get := httptest.NewRequest(http.MethodGet, "/api/v1/review", nil)
			get.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response = httptest.NewRecorder()
			s.ServeHTTP(response, get)
			var reviews []model.ReviewItem
			_ = json.Unmarshal(response.Body.Bytes(), &reviews)
			if response.Code != http.StatusOK || (skipMissing && len(reviews) != 0) || (!skipMissing && (len(reviews) != 1 || reviews[0].TargetProvider != "anilist")) {
				t.Fatalf("unexpected AniList review: %d %s", response.Code, response.Body.String())
			}
			if !skipMissing {
				var scope struct {
					Volume int `json:"volume_number"`
				}
				if err := json.Unmarshal([]byte(reviews[0].SourceScope), &scope); err != nil || scope.Volume != 8 || reviews[0].CandidateTargetID != "" {
					t.Fatalf("unmatched reading lost its volume or acquired a candidate: %+v", reviews[0])
				}
			}
			get = httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
			get.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response = httptest.NewRecorder()
			s.ServeHTTP(response, get)
			var events []struct {
				Tracker, Status string
				Result          string                           `json:"sync_result"`
				LastError       string                           `json:"last_error"`
				Episode         int                              `json:"episode"`
				CanUndo         bool                             `json:"can_undo"`
				SyncAfter       *struct{ Progress, Volumes int } `json:"sync_after"`
			}
			_ = json.Unmarshal(response.Body.Bytes(), &events)
			visibleMAL, visibleAni := false, false
			visibleSkip := false
			for _, event := range events {
				if event.Tracker == "myanimelist" && event.Status == "superseded" {
					visibleSkip = true
					if event.LastError == "" || event.SyncAfter == nil || event.SyncAfter.Progress != tc.progress || event.SyncAfter.Volumes != tc.volumes {
						t.Fatalf("skipped remote state is missing: %+v", event)
					}
				}
				if event.Tracker == "myanimelist" && event.Status == "completed" && event.Episode == 170 {
					visibleMAL = true
					if tc.writes == 0 && (event.Result != "already_current" || event.CanUndo || event.SyncAfter == nil || event.SyncAfter.Progress != 170 || event.SyncAfter.Volumes != 8) {
						t.Fatalf("confirmed remote state was lost or offered undo: %+v", event)
					}
				}
				if event.Tracker == "anilist" && event.Status == wantAniStatus && event.Episode == 170 {
					visibleAni = true
				}
			}
			if visibleMAL != (tc.status == "completed") || !visibleAni {
				t.Fatalf("unexpected MAL or AniList result: %s", response.Body.String())
			}
			if visibleSkip != (tc.status == "superseded") {
				t.Fatalf("skipped MAL dispatch vanished from activity: %s", response.Body.String())
			}
		})
	}
}

func TestReadingWebhookReportsHeldMALTaskWithoutClaimingAnotherWasQueued(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	configureReaderTestTracker(t, db, user.ID, "myanimelist", false, true)
	payload := `{"title":"Lord of Mysteries","media_type":"novel","chapter":170,"identifiers":{"mal_id":162032}}`
	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble", bytes.NewBufferString(payload))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		response := httptest.NewRecorder()
		s.ServeHTTP(response, req)
		return response
	}
	if response := post(); response.Code != http.StatusAccepted {
		t.Fatal(response.Body.String())
	}
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("initial task: %+v %v", items, err)
	}
	if err := s.outboxRepo.MarkForReview(ctx, items[0].ID, nil); err != nil {
		t.Fatal(err)
	}
	response := post()
	var result struct {
		Queued    int                              `json:"queued_tasks"`
		Unchanged int                              `json:"unchanged_tasks"`
		Results   map[string]string                `json:"tracker_results"`
		Existing  map[string]outbox.EnqueueOutcome `json:"existing_tasks"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &result)
	if response.Code != http.StatusAccepted || result.Queued != 0 || result.Unchanged != 1 || result.Results["myanimelist"] != "already_review" || result.Existing["myanimelist"].EventID != items[0].ID {
		t.Fatalf("misleading queue acknowledgement: %d %s", response.Code, response.Body.String())
	}
}

func TestLatestReadingChapterRemainsVisibleWhenItsReviewWasCoalesced(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	rules, err := db.GetSyncRules(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules.NovelSkipMissingReview = true
	if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
		t.Fatal(err)
	}
	for i, chapter := range []int{170, 171} {
		id := []string{"older", "latest"}[i]
		if err := s.outboxRepo.Enqueue(ctx, &model.OutboxItem{ID: id, IdempotencyKey: id, UserID: user.ID, Tracker: "anilist", MediaType: "novel", MediaItemID: "mal:162032", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: chapter, Status: "review"}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateReview(ctx, &model.ReviewItem{UserID: user.ID, SeriesTitle: "Lord of Mysteries", SourceProvider: "mal", SourceID: "162032", SourceScope: `{"media_type":"novel","source_media_item_id":"mal:162032","idempotency_key":"older","identity_mismatch":"The supplied catalog IDs do not identify a confirmed edition"}`, Season: 1, Episode: chapter, TargetProvider: "anilist", ProposedSrcRange: "1-", TargetRange: "1-"}); err != nil {
			t.Fatal(err)
		}
	}
	get := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	get.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, get)
	var events []struct {
		ID      string `json:"id"`
		Episode int    `json:"episode"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &events)
	if response.Code != http.StatusOK || len(events) != 1 || events[0].ID != "latest" || events[0].Episode != 171 {
		t.Fatalf("latest mandatory reading review hidden: %d %s", response.Code, response.Body.String())
	}
}
