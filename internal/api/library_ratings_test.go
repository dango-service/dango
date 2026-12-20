package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func TestLibraryScoreOnlyQueuesRatingsAndPreservesPlayback(t *testing.T) {
	for _, fixture := range []struct {
		mediaType string
		wantType  string
		trackers  []string
	}{
		{"anime", "rate_anime", []string{"anilist", "myanimelist", "simkl", "trakt"}},
		{"manga", "rate_manga", []string{"anilist", "myanimelist"}},
		{"novel", "rate_manga", []string{"anilist", "myanimelist"}},
		{"show", "rate_show", []string{"simkl", "trakt"}},
		{"movie", "rate_movie", []string{"simkl", "trakt"}},
	} {
		t.Run(fixture.mediaType, func(t *testing.T) {
			server, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			aniID, malID, imdbID := 186541, 60948, "tt1234567"
			watchedAt := time.Date(2024, 3, 7, 12, 30, 0, 0, time.UTC)
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: fixture.mediaType, Title: "Personal rating test", Status: "PAUSED", Progress: 6,
				AniListID: &aniID, MALID: &malID, IMDBID: &imdbID, LastWatchedAt: &watchedAt}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			for _, tracker := range []string{"anilist", "myanimelist", "simkl", "trakt"} {
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker + "-rating-fixture", UserID: user.ID, Tracker: tracker,
					AccessToken: "fixture-access", ClientID: "fixture-client", IsEnabled: true, SyncAnime: true, SyncManga: true, SyncShows: true}); err != nil {
					t.Fatal(err)
				}
			}
			// Disabling server imports and requiring completion must not disable
			// an explicit manual score on an unfinished title.
			if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false, RatingRequiresCompleted: true}); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(`{"score":8.5}`))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			if response.Code != http.StatusOK {
				t.Fatalf("rating returned %d: %s", response.Code, response.Body.String())
			}
			var result struct {
				Changed bool     `json:"changed"`
				Queued  []string `json:"queued_trackers"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			sort.Strings(result.Queued)
			if !result.Changed || !reflect.DeepEqual(result.Queued, fixture.trackers) {
				t.Fatalf("unexpected rating result: %+v", result)
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored == nil || stored.Score == nil || *stored.Score != 8.5 || stored.Status != "PAUSED" || stored.Progress != 6 || stored.LastWatchedAt == nil || !stored.LastWatchedAt.Equal(watchedAt) {
				t.Fatalf("rating changed playback or lost score: %+v, %v", stored, err)
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
			if err != nil || len(events) != len(fixture.trackers) {
				t.Fatalf("rating tasks: %+v, %v", events, err)
			}
			for _, event := range events {
				if event.MediaType != fixture.wantType || event.EpisodeNumber != 0 || event.UserID != user.ID || !strings.HasPrefix(event.IdempotencyKey, "library-rating:") {
					t.Fatalf("score queued a playback correction: %+v", event)
				}
				change, err := db.GetRatingChange(ctx, event.ID)
				if err != nil || change == nil || change.Score != 8.5 || change.RequireCompleted {
					t.Fatalf("manual rating inherited automatic rules: %+v, %v", change, err)
				}
			}
		})
	}
}

func TestLibraryScoreRejectsInvalidValuesWithoutWrites(t *testing.T) {
	for _, raw := range []string{"-0.1", "10.1", "8.55", `"8"`, "1e309"} {
		t.Run(raw, func(t *testing.T) {
			server, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			score, aniID := 7.5, 42
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Keep my state", Status: "DROPPED", Progress: 7, Score: &score, AniListID: &aniID}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
			req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(`{"score":`+raw+`,"progress":0,"status":"PLANNING"}`))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("invalid rating returned %d: %s", response.Code, response.Body.String())
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored == nil || stored.Score == nil || *stored.Score != score || stored.Status != "DROPPED" || stored.Progress != 7 {
				t.Fatalf("invalid score mutated library: %+v, %v", stored, err)
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 0 {
				t.Fatalf("invalid score queued writes: %+v, %v", events, err)
			}
		})
	}
}

func TestLibraryScoreZeroClearsAndOmittedScoreIsPreserved(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	score, aniID := 9.0, 42
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Clear my rating", Status: "CURRENT", Progress: 6, Score: &score, AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
	for _, fixture := range []struct {
		body      string
		wantScore *float64
	}{
		{`{"status":"PAUSED"}`, &score},
		{`{"score":null}`, &score},
		{`{"score":0}`, nil},
	} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(fixture.body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		response := httptest.NewRecorder()
		server.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("request %s returned %d: %s", fixture.body, response.Code, response.Body.String())
		}
		stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
		if err != nil || stored == nil || !reflect.DeepEqual(stored.Score, fixture.wantScore) || stored.Progress != 6 || stored.Status != "PAUSED" {
			t.Fatalf("request %s returned state %+v, %v", fixture.body, stored, err)
		}
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("status edit and explicit clear should each queue once: %+v, %v", events, err)
	}
	var clears int
	for _, event := range events {
		if event.MediaType == "rate_anime" {
			change, err := db.GetRatingChange(ctx, event.ID)
			if err != nil || change == nil || change.Score != 0 {
				t.Fatalf("clear did not retain explicit zero: %+v, %v", change, err)
			}
			clears++
		}
	}
	if clears != 1 {
		t.Fatalf("expected one clear task, got %d", clears)
	}
}

func TestLibraryScoreDoesNotGuessIdentityAndIsolatesUsers(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Title alone is not identity", Status: "CURRENT", Progress: 1}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(`{"score":8}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("unmapped local rating returned %d: %s", response.Code, response.Body.String())
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 0 {
		t.Fatalf("unmapped title queued guessed identity: %+v, %v", events, err)
	}
	other := &model.User{ID: "another-rating-user", Username: "another-rating-user", Enabled: true, Role: "member"}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	score, aniID := 6.5, 42
	foreign := &model.LibraryEntry{UserID: other.ID, MediaType: "anime", Title: "Someone else's rating", Status: "CURRENT", Score: &score, AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPut, "/api/v1/library/"+foreign.ID, strings.NewReader(`{"score":0}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response = httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != http.StatusNotFound {
		t.Fatalf("cross-user rating returned %d: %s", response.Code, response.Body.String())
	}
	stored, err := db.GetLibraryEntryByID(ctx, other.ID, foreign.ID)
	if err != nil || stored == nil || stored.Score == nil || *stored.Score != score {
		t.Fatalf("foreign rating changed: %+v, %v", stored, err)
	}
}

func TestLibraryScoreResubmitQueuesFreshRatingWithoutPlayback(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	score, aniID := 8.5, 42
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Retry my rating", Status: "PAUSED", Progress: 6, Score: &score, AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
	for attempt := 0; attempt < 2; attempt++ {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(`{"score":8.5}`))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		response := httptest.NewRecorder()
		server.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("resubmit returned %d: %s", response.Code, response.Body.String())
		}
		var result struct {
			Changed bool     `json:"changed"`
			Queued  []string `json:"queued_trackers"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Changed || !reflect.DeepEqual(result.Queued, []string{"anilist"}) {
			t.Fatalf("resubmit should reconcile tracker even without local change: %+v", result)
		}
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 2 || events[0].IdempotencyKey == events[1].IdempotencyKey {
		t.Fatalf("resubmit did not create a fresh reconciliation: %+v, %v", events, err)
	}
	for _, event := range events {
		if event.MediaType != "rate_anime" || event.EpisodeNumber != 0 {
			t.Fatalf("resubmitting a score queued playback: %+v", event)
		}
	}
}

func TestLibraryScoreRejectsConflictingCatalogIDsWithoutWrites(t *testing.T) {
	for _, payload := range []string{`{"score":8.5}`, `{"score":8.5,"progress":0,"status":"PLANNING"}`} {
		t.Run(payload, func(t *testing.T) {
			server, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			server.SetMappingsService(loadTestAnimeMappings(t, `{"tvdb_show:100:s1":{"anilist:10":{"1-12":"1-12"},"mal:20":{"1-12":"1-12"}}}`))
			score, aniID, conflictingMAL := 7.0, 10, 30
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Conflicting identifiers", Status: "PAUSED", Progress: 6,
				Score: &score, AniListID: &aniID, MALID: &conflictingMAL}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			for _, tracker := range []string{"anilist", "myanimelist", "simkl"} {
				configureReaderTestTracker(t, db, user.ID, tracker, true, true)
			}
			req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(payload))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			if response.Code != http.StatusConflict {
				t.Fatalf("conflicting IDs returned %d: %s", response.Code, response.Body.String())
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored == nil || stored.Score == nil || *stored.Score != score || stored.Progress != 6 || stored.Status != "PAUSED" {
				t.Fatalf("rejected rating changed library state: %+v, %v", stored, err)
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 0 {
				t.Fatalf("rejected rating queued tracker writes: %+v, %v", events, err)
			}
			var changes int
			if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_rating_changes`).Scan(&changes); err != nil || changes != 0 {
				t.Fatalf("rejected rating saved sidecars: count=%d, %v", changes, err)
			}
		})
	}
}

func TestLibraryScoreUsesExactCommunityIDsWithoutEpisodeChanges(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	server.SetMappingsService(loadTestAnimeMappings(t, `{"tvdb_show:100:s1":{"anilist:10":{"1-12":"1-12"},"mal:20":{"1-12":"1-12"},"simkl:40":{"1-12":"1-12"}}}`))
	malID := 20
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Only MAL identity stored", Status: "PAUSED", Progress: 6, MALID: &malID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist", "simkl"} {
		configureReaderTestTracker(t, db, user.ID, tracker, true, true)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, strings.NewReader(`{"score":8.5}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("mapped rating returned %d: %s", response.Code, response.Body.String())
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 3 {
		t.Fatalf("mapped rating did not reach all anime trackers: %+v, %v", events, err)
	}
	for _, event := range events {
		want := map[string]string{"anilist": "anilist:10", "myanimelist": "mal:20", "simkl": "simkl:40"}[event.Tracker]
		if event.TargetMediaID != want || event.MediaItemID != "anilist:10" || event.MediaType != "rate_anime" || event.EpisodeNumber != 0 {
			t.Fatalf("rating did not use mapped catalog identity exclusively: %+v", event)
		}
	}
}

func TestLibraryManhwaManualRatingAbsentRemoteEntryRemainsActionableAndRetries(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	aniID, malID := 910001, 920001
	entry := &model.LibraryEntry{
		UserID: user.ID, MediaType: "manhwa", Title: "Manhwa Absent Remote Entry",
		Status: "CURRENT", Progress: 42, AniListID: &aniID, MALID: &malID,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	tok, err := crypto.Encrypt("fixture-tok", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, trk := range []string{"anilist", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: "auth-" + trk, UserID: user.ID, Tracker: trk, ClientID: "cid",
			AccessToken: tok, IsEnabled: true, SyncManga: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var entriesExist atomic.Bool
	var aniWrites, malWrites atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Host, "anilist"):
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			data := map[string]any{"Viewer": map[string]any{"id": 42}}
			if strings.Contains(body.Query, "MediaList(") {
				if entriesExist.Load() {
					data["MediaList"] = map[string]any{"id": 501, "status": "CURRENT", "progress": 42, "progressVolumes": 2, "score": 0}
				} else {
					data["MediaList"] = nil
				}
			} else if strings.Contains(body.Query, "mutation") {
				if !entriesExist.Load() {
					return nil, fmt.Errorf("unexpected mutation while entry absent")
				}
				if len(body.Variables) != 2 || body.Variables["mediaId"] != float64(aniID) || body.Variables["scoreRaw"] != float64(70) {
					t.Errorf("unexpected AniList rating payload: %+v", body.Variables)
				}
				aniWrites.Add(1)
				data = map[string]any{"SaveMediaListEntry": map[string]any{"id": 501, "status": "CURRENT", "progress": 42, "progressVolumes": 2, "score": 70}}
			}
			enc, _ := json.Marshal(map[string]any{"data": data})
			return watchlistResponse(req, string(enc)), nil
		case strings.Contains(req.URL.Host, "myanimelist"):
			state := map[string]any{"status": "reading", "score": 0, "num_chapters_read": 42, "num_volumes_read": 2}
			if req.Method == http.MethodGet {
				var list any
				if entriesExist.Load() {
					list = state
				}
				enc, _ := json.Marshal(map[string]any{"id": malID, "my_list_status": list})
				return watchlistResponse(req, string(enc)), nil
			}
			if !entriesExist.Load() {
				return nil, fmt.Errorf("unexpected PATCH while MAL entry absent")
			}
			if err := req.ParseForm(); err != nil {
				return nil, err
			}
			if len(req.PostForm) != 1 || req.PostForm.Get("score") != "7" {
				t.Errorf("unexpected MAL rating payload: %+v", req.PostForm)
			}
			malWrites.Add(1)
			state["score"] = 7
			enc, _ := json.Marshal(state)
			return watchlistResponse(req, string(enc)), nil
		}
		return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
	})}

	// 1. Save manual rating 7 while remote list entries do not exist yet.
	putRec := httptest.NewRecorder()
	s.ServeHTTP(putRec, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"score":7}`)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT score failed: code=%d body=%s", putRec.Code, putRec.Body.String())
	}

	// Run outbox engine until both tasks settle into actionable 'dead' (FAILED) state.
	dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, client, nil, nil, nil, nil)
	engine := outbox.NewEngine(s.outboxRepo, dispatcher)
	engine.Start(ctx)
	deadline := time.Now().Add(8 * time.Second)
	settled := false
	for time.Now().Before(deadline) {
		evs, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
		if err == nil && len(evs) == 2 && evs[0].Status == "dead" && evs[1].Status == "dead" {
			settled = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	engine.Stop()
	if !settled {
		evs, _ := db.GetOutboxEvents(ctx, user.ID, 20, 0)
		t.Fatalf("expected both manual ratings to remain visible as failed ('dead') instead of disappearing as superseded: %+v", evs)
	}
	if aniWrites.Load() != 0 || malWrites.Load() != 0 {
		t.Fatalf("expected 0 writes without creating missing tracker entries, got anilist=%d mal=%d", aniWrites.Load(), malWrites.Load())
	}

	// Verify /api/v1/events shows both FAILED events with actionable last_error, and progress stays untouched.
	evRec := httptest.NewRecorder()
	s.ServeHTTP(evRec, authenticatedRequest(http.MethodGet, "/api/v1/events", session, nil))
	var apiEvents []map[string]any
	if err := json.Unmarshal(evRec.Body.Bytes(), &apiEvents); err != nil || len(apiEvents) != 2 {
		t.Fatalf("expected 2 visible events via /api/v1/events, got err=%v events=%s", err, evRec.Body.String())
	}
	for _, ev := range apiEvents {
		if ev["outcome"] != "FAILED" || strings.TrimSpace(fmt.Sprint(ev["last_error"])) == "" {
			t.Fatalf("expected FAILED outcome with actionable last_error, got %+v", ev)
		}
		retryRec := httptest.NewRecorder()
		s.ServeHTTP(retryRec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+fmt.Sprint(ev["id"])+"/retry", session, nil))
		if retryRec.Code != http.StatusOK {
			t.Fatalf("retry returned %d: %s", retryRec.Code, retryRec.Body.String())
		}
	}

	// 2. Once user adds the manhwa to AniList/MAL without changing reading progress, retrying applies score 7.
	entriesExist.Store(true)
	engine2 := outbox.NewEngine(s.outboxRepo, dispatcher)
	engine2.Start(ctx)
	deadline = time.Now().Add(8 * time.Second)
	completed := false
	for time.Now().Before(deadline) {
		evs, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
		if err == nil && len(evs) == 2 && evs[0].Status == "completed" && evs[1].Status == "completed" {
			completed = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	engine2.Stop()
	if !completed {
		evs, _ := db.GetOutboxEvents(ctx, user.ID, 20, 0)
		t.Fatalf("expected retried ratings to complete once remote entries exist: %+v", evs)
	}
	if aniWrites.Load() != 1 || malWrites.Load() != 1 {
		t.Fatalf("expected 1 write per tracker after retry, got anilist=%d mal=%d", aniWrites.Load(), malWrites.Load())
	}
	stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil || stored == nil || stored.Progress != 42 || stored.Status != "CURRENT" || stored.Score == nil || *stored.Score != 7 {
		t.Fatalf("manual rating mutated reading progress/status: %+v err=%v", stored, err)
	}
}

func TestLibraryManhwaRatingDiagnosticsAndConcurrentProgressWrite(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	// Part A: structured diagnostics when SyncManga is disabled on MAL and ID missing on AniList.
	malID := 920002
	entry := &model.LibraryEntry{
		UserID: user.ID, MediaType: "manhwa", Title: "Diagnostics Manhwa",
		Status: "CURRENT", Progress: 10, MALID: &malID,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "a-1", UserID: user.ID, Tracker: "anilist", AccessToken: "t", IsEnabled: true, SyncManga: true})
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "m-1", UserID: user.ID, Tracker: "myanimelist", AccessToken: "t", IsEnabled: true, SyncManga: false})

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"score":8}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT score failed: %s", rec.Body.String())
	}
	var body struct {
		Queued      []string          `json:"queued_trackers"`
		Diagnostics map[string]string `json:"rating_diagnostics"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Queued) != 0 || body.Diagnostics["anilist"] != "missing_id" || body.Diagnostics["myanimelist"] != "reading_disabled" {
		t.Fatalf("expected structured rating diagnostics, got %+v", body)
	}

	// Part B: HasPendingEntryWrite keeps a manual rating retryable when a non-rating edit is pending.
	pendingWrite := &model.OutboxItem{
		ID: "pending-edit-1", IdempotencyKey: "library-edit:" + user.ID + ":1", UserID: user.ID,
		Tracker: "myanimelist", MediaType: "edit_manga", MediaItemID: "mal:920002", TargetMediaID: "mal:920002",
		SeriesTitle: "Diagnostics Manhwa", EpisodeNumber: 11, Status: "pending",
	}
	if err := s.outboxRepo.Enqueue(ctx, pendingWrite); err != nil {
		t.Fatal(err)
	}
	hasPending, err := db.HasPendingEntryWrite(ctx, user.ID, "myanimelist", "anilist:1", "mal:920002")
	if err != nil || !hasPending {
		t.Fatalf("expected HasPendingEntryWrite=true while non-rating edit is pending, got %t err=%v", hasPending, err)
	}
}
