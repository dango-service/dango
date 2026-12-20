package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestLibraryStartsNovelRereadAndSubsequentWebhookAdvancesIt(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	key := bytes.Repeat([]byte{7}, 32)
	token, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "MAL", UserID: user.ID, Tracker: "myanimelist", AccessToken: token, ClientID: "fixture-client", IsEnabled: true, SyncManga: true}); err != nil {
		t.Fatal(err)
	}
	malID := 162032
	entry := &model.LibraryEntry{UserID: user.ID, Title: "Lord of the Mysteries", MediaType: "novel", MALID: &malID, Status: "CURRENT", Progress: 170}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	progress, volumes, status, rereading, writes := 366, 3, "completed", false, 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(r.URL.Path, "manga/162032") {
			t.Errorf("wrong identity: %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("request did not use the stored OAuth connection")
		}
		if r.Method == http.MethodPatch {
			_ = r.ParseForm()
			writes++
			_, _ = fmt.Sscan(r.Form.Get("num_chapters_read"), &progress)
			if value := r.Form.Get("num_volumes_read"); value != "" {
				_, _ = fmt.Sscan(value, &volumes)
			}
			if value := r.Form.Get("status"); value != "" {
				status = value
			}
			if value := r.Form.Get("is_rereading"); value != "" {
				rereading = value == "true"
			}
			for _, field := range []string{"start_date", "finish_date", "num_times_reread"} {
				if r.Form.Has(field) {
					t.Errorf("reread changed completed history: %s", field)
				}
			}
			_, _ = fmt.Fprintf(w, `{"status":%q,"num_chapters_read":%d,"num_volumes_read":%d,"is_rereading":%t,"start_date":"2025-01-01","finish_date":"2025-12-01"}`, status, progress, volumes, rereading)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":162032,"title":"Lord of the Mysteries","media_type":"novel","num_chapters":366,"my_list_status":{"status":%q,"num_chapters_read":%d,"num_volumes_read":%d,"is_rereading":%t,"start_date":"2025-01-01","finish_date":"2025-12-01"}}`, status, progress, volumes, rereading)
	}))
	defer remote.Close()
	request := func(method, path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		return res
	}
	scrobble := func(chapter int) {
		res := request(http.MethodPost, "/api/v1/scrobble", fmt.Sprintf(`{"title":"Lord of the Mysteries","media_type":"novel","chapter":%d,"volume":8,"identifiers":{"mal_id":162032}}`, chapter))
		if res.Code != http.StatusAccepted {
			t.Fatal(res.Body.String())
		}
	}
	scrobble(170)
	dispatcher := trackersync.NewMultiDispatcher(db, key, remote.Client(), nil, []gomal.ClientOption{gomal.WithBaseURL(remote.URL)}, nil, nil)
	engine := outbox.NewEngine(s.outboxRepo, dispatcher)
	engineCtx, cancel := context.WithCancel(ctx)
	engine.Start(engineCtx)
	defer func() { cancel(); engine.Stop() }()
	waitFor := func(kind string, chapter int, want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var got string
			_ = db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE user_id=? AND media_type=? AND episode_number=? ORDER BY updated_at DESC LIMIT 1`, user.ID, kind, chapter).Scan(&got)
			if got == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s chapter %d never reached %s", kind, chapter, want)
	}
	waitFor("novel", 170, "superseded")
	res := request(http.MethodGet, "/api/v1/events", "")
	var events []struct {
		Status    string
		LastError string `json:"last_error"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Status != "superseded" || !strings.Contains(events[0].LastError, "366") {
		t.Fatalf("the blocked reread vanished: %s", res.Body.String())
	}
	mu.Lock()
	initialWrites := writes
	mu.Unlock()
	if initialWrites != 0 {
		t.Fatal("a webhook silently started a reread")
	}
	res = request(http.MethodPut, "/api/v1/library/"+entry.ID, `{"status":"REPEATING","progress":170}`)
	if res.Code != http.StatusOK {
		t.Fatal(res.Body.String())
	}
	waitFor("edit_manga", 170, "completed")
	mu.Lock()
	valid := progress == 170 && rereading && status == "reading" && writes == 1
	mu.Unlock()
	if !valid {
		t.Fatal("the explicit library edit did not start a reread at chapter 170")
	}
	stale := request(http.MethodPost, "/api/v1/scrobble", `{"title":"Lord of the Mysteries","media_type":"novel","chapter":250,"volume":8,"identifiers":{"mal_id":162032},"read_at":"2020-01-15T12:00:00Z"}`)
	if stale.Code != http.StatusAccepted {
		t.Fatal(stale.Body.String())
	}
	waitFor("novel", 250, "superseded")
	var localProgress int
	if err := db.SQLDB().QueryRowContext(ctx, "SELECT progress FROM library_entries WHERE id=?", entry.ID).Scan(&localProgress); err != nil || localProgress != 170 {
		t.Fatalf("delayed delivery replaced the manual library correction: progress=%d err=%v", localProgress, err)
	}
	scrobble(171)
	waitFor("novel", 171, "completed")
	mu.Lock()
	defer mu.Unlock()
	if progress != 171 || volumes != 8 || !rereading || status != "reading" || writes != 2 {
		t.Fatalf("the next chapter did not advance the reread: chapter=%d volumes=%d rereading=%t status=%s writes=%d", progress, volumes, rereading, status, writes)
	}
}
