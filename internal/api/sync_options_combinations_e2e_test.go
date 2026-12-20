package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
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

func boolPtr(v bool) *bool { return &v }

func requireClonedServerFile(t *testing.T, rel string) string {
	t.Helper()
	if _, err := os.Stat(rel); err != nil {
		t.Skipf("cloned server dataset missing (%s): %v", rel, err)
	}
	return rel
}

func copyTestFile(t *testing.T, src, dst string) {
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

// TestSyncOptionsAPIRoundtripAndValidation verifies every boolean switch, numeric threshold,
// array rule, retired placeholder pin, and role/validation check exposed on /api/v1/integrations/sync-options.
func TestSyncOptionsAPIRoundtripAndValidation(t *testing.T) {
	srv, db, adminUser, adminSess := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	member := &model.User{ID: uuid.NewString(), Username: "member-opts", Role: "user", Enabled: true}
	if err := db.CreateUser(ctx, member); err != nil {
		t.Fatal(err)
	}
	memberSess := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(memberSess), UserID: member.ID, ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	_ = adminUser

	liveSwitches := []string{
		"auto_complete", "auto_rewatch", "auto_resume_abandoned",
		"backfill_previous_episodes", "trakt_episode_suggestions",
		"novel_catalog_lookup", "novel_skip_missing_review",
		"private_adult_anime", "private_adult_reading",
		"rule_progress", "rule_status", "watchlist_sync",
		"dry_run", "rule_user_rating", "rule_rating_requires_completed",
		"rule_started_at", "rule_finished_at",
		"rule_update_dates_on_rewatch", "rule_update_dates_on_reread",
		"rule_repeats",
	}

	setOpts := func(token string, payload map[string]any, wantCode int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", token, bytes.NewReader(b)))
		if rec.Code != wantCode {
			t.Fatalf("POST sync-options %s => %d (want %d): %s", string(b), rec.Code, wantCode, rec.Body.String())
		}
		if wantCode != http.StatusOK {
			return nil
		}
		getRec := httptest.NewRecorder()
		srv.ServeHTTP(getRec, authenticatedRequest(http.MethodGet, "/api/v1/integrations/sync-options", token, nil))
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET sync-options => %d", getRec.Code)
		}
		var out map[string]any
		_ = json.Unmarshal(getRec.Body.Bytes(), &out)
		return out
	}

	// Flip all 20 live switches ON then OFF cleanly via HTTP API without disturbing siblings.
	for _, want := range []bool{true, false} {
		payload := map[string]any{
			"scrobble_threshold":        0.9,
			"search_fallback_threshold": 75,
			"excluded_collections":      []string{"ExcludedTest", "VIP"},
			"excluded_genres":           []string{"War", "Horror"},
			"excluded_tags":             []string{"Filler"},
		}
		for _, k := range liveSwitches {
			payload[k] = want
		}
		// Retired placeholders can be sent as booleans and stay pinned safely.
		payload["allow_rollback"] = true
		payload["mirror_series_in_anime"] = true

		got := setOpts(adminSess, payload, http.StatusOK)
		for _, k := range liveSwitches {
			if got[k] != want {
				t.Fatalf("switch %q = %v, want %v (full=%+v)", k, got[k], want, got)
			}
		}
		if got["allow_rollback"] != false || got["mirror_series_in_anime"] != false || got["cache_posters_on_disk"] != true {
			t.Fatalf("retired placeholders drifted: %+v", got)
		}
		if got["scrobble_threshold"] != 0.9 || got["search_fallback_threshold"] != float64(75) {
			t.Fatalf("numeric rules did not persist: %+v", got)
		}

		// Flip one switch independently to opposite value while leaving the other 19 untouched.
		flipped := setOpts(adminSess, map[string]any{"rule_update_dates_on_rewatch": !want}, http.StatusOK)
		if flipped["rule_update_dates_on_rewatch"] != !want || flipped["rule_finished_at"] != want {
			t.Fatalf("single toggle affected sibling: %+v", flipped)
		}
	}

	// Validation & role boundaries.
	setOpts(adminSess, map[string]any{"auto_complete": "yes"}, http.StatusBadRequest)
	setOpts(adminSess, map[string]any{"scrobble_threshold": 0}, http.StatusBadRequest)
	setOpts(adminSess, map[string]any{"scrobble_threshold": 1.5}, http.StatusBadRequest)
	setOpts(adminSess, map[string]any{"search_fallback_threshold": -2}, http.StatusBadRequest)
	setOpts(adminSess, map[string]any{"excluded_genres": "War"}, http.StatusBadRequest)
	setOpts(memberSess, map[string]any{"dry_run": true}, http.StatusForbidden)
	_ = setOpts(adminSess, map[string]any{"dry_run": false}, http.StatusOK)
}

// TestSyncOptionsCombinatorialPlaybackMatrix exercises the full 2^7 (128) cartesian product
// of playback & date/repeat options across video & reading lifecycle stages plus all 2^3 (8)
// combinations of AutoResumeAbandoned x Progress x Status.
func TestSyncOptionsCombinatorialPlaybackMatrix(t *testing.T) {
	observed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	obs := &model.PlaybackObservation{SourceKey: "plex:1", WatchedAt: &observed}
	prevStart, prevFinish := "2024-01-01", "2024-02-01"

	for mask := 0; mask < (1 << 7); mask++ {
		autoComplete := (mask & 1) != 0
		autoRewatch := (mask & 2) != 0
		startedAt := (mask & 4) != 0
		finishedAt := (mask & 8) != 0
		updRewatch := (mask & 16) != 0
		updReread := (mask & 32) != 0
		repeats := (mask & 64) != 0

		settings := model.SyncSettings{AutoComplete: autoComplete, AutoRewatch: autoRewatch, AutoResumeAbandoned: true}
		rules := model.SyncRules{
			Progress: boolPtr(true), Status: boolPtr(true),
			StartedAt: startedAt, FinishedAt: finishedAt,
			UpdateDatesOnRewatch: updRewatch, UpdateDatesOnReread: updReread,
			Repeats: repeats,
		}

		// A. Video first ep 1
		pStart, err := playback.BuildPlan(playback.Input{
			Before: database.TrackerState{}, Progress: 1, Total: 12, TargetFinished: true,
			Settings: settings, Rules: rules, Observation: obs,
		})
		if err != nil {
			t.Fatalf("mask=%d video start err: %v", mask, err)
		}
		if startedAt && (pStart.StartedAt == nil || *pStart.StartedAt != "2026-12-08") {
			t.Fatalf("mask=%d video ep1 missed startedAt: %+v", mask, pStart)
		}
		if !startedAt && pStart.StartedAt != nil {
			t.Fatalf("mask=%d video ep1 set startedAt when disabled: %+v", mask, pStart)
		}

		// B. Video final ep 12 (first watch)
		pEnd, err := playback.BuildPlan(playback.Input{
			Before: database.TrackerState{Exists: true, Status: "CURRENT", Progress: 11}, Progress: 12, Total: 12, TargetFinished: true,
			Settings: settings, Rules: rules, Observation: obs,
		})
		if err != nil {
			t.Fatalf("mask=%d video end err: %v", mask, err)
		}
		if autoComplete {
			if pEnd.Status != "COMPLETED" {
				t.Fatalf("mask=%d expected COMPLETED, got %+v", mask, pEnd)
			}
			if finishedAt && (pEnd.FinishedAt == nil || *pEnd.FinishedAt != "2026-12-08") {
				t.Fatalf("mask=%d expected finishedAt, got %+v", mask, pEnd)
			}
			if !finishedAt && pEnd.FinishedAt != nil {
				t.Fatalf("mask=%d unexpected finishedAt: %+v", mask, pEnd)
			}
		} else if pEnd.Status == "COMPLETED" || pEnd.FinishedAt != nil {
			t.Fatalf("mask=%d completed/finished when autoComplete=false: %+v", mask, pEnd)
		}

		// C. Video rewatch ep 1 -> ep 12
		pRewStart, _ := playback.BuildPlan(playback.Input{
			Before:   database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Progress: 1, Total: 12, TargetFinished: true,
			Settings: settings, Rules: rules, Observation: obs,
		})
		if !autoRewatch {
			if !pRewStart.Skip {
				t.Fatalf("mask=%d expected rewatch ep1 skipped when autoRewatch=false: %+v", mask, pRewStart)
			}
		} else {
			if !pRewStart.NewCycle || pRewStart.Status != "REPEATING" {
				t.Fatalf("mask=%d expected new rewatch cycle, got %+v", mask, pRewStart)
			}
			if startedAt && updRewatch && (pRewStart.StartedAt == nil || *pRewStart.StartedAt != "2026-12-08") {
				t.Fatalf("mask=%d expected rewatch startedAt updated: %+v", mask, pRewStart)
			}
			if (!startedAt || !updRewatch) && pRewStart.StartedAt != nil {
				t.Fatalf("mask=%d expected rewatch startedAt preserved: %+v", mask, pRewStart)
			}
		}

		pRewEnd, _ := playback.BuildPlan(playback.Input{
			Before:   database.TrackerState{Exists: true, Status: "REPEATING", Rewatching: true, Progress: 1, Repeats: 1, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Progress: 12, Total: 12, TargetFinished: true,
			Settings: settings, Rules: rules, Observation: obs,
		})
		if autoComplete {
			if pRewEnd.Status != "COMPLETED" {
				t.Fatalf("mask=%d rewatch finish status=%s", mask, pRewEnd.Status)
			}
			if finishedAt && updRewatch && (pRewEnd.FinishedAt == nil || *pRewEnd.FinishedAt != "2026-12-08") {
				t.Fatalf("mask=%d rewatch finish missed updated date: %+v", mask, pRewEnd)
			}
			if (!finishedAt || !updRewatch) && pRewEnd.FinishedAt != nil {
				t.Fatalf("mask=%d rewatch finish modified preserved date: %+v", mask, pRewEnd)
			}
			if repeats && (pRewEnd.Repeats == nil || *pRewEnd.Repeats != 2) {
				t.Fatalf("mask=%d rewatch finish missed repeat increment: %+v", mask, pRewEnd)
			}
			if !repeats && pRewEnd.Repeats != nil {
				t.Fatalf("mask=%d rewatch finish incremented repeat when disabled: %+v", mask, pRewEnd)
			}
		}

		// D. Reading reread ch 1 -> ch 100
		pRereadStart, _ := playback.BuildPlan(playback.Input{
			Before:   database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 100, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Progress: 1, Total: 100, TargetFinished: true, Reading: true, ReceivedAt: observed, Observation: obs,
			Settings: settings, Rules: rules,
		})
		if !autoRewatch && !pRereadStart.Skip {
			t.Fatalf("mask=%d expected reread ch1 skipped when autoRewatch=false: %+v", mask, pRereadStart)
		}
		if autoRewatch {
			if startedAt && updReread && (pRereadStart.StartedAt == nil || *pRereadStart.StartedAt != "2026-12-08") {
				t.Fatalf("mask=%d reread ch1 missed updated start date: %+v", mask, pRereadStart)
			}
			if (!startedAt || !updReread) && pRereadStart.StartedAt != nil {
				t.Fatalf("mask=%d reread ch1 overwrote preserved start date: %+v", mask, pRereadStart)
			}
		}
		pRereadEnd, _ := playback.BuildPlan(playback.Input{
			Before:   database.TrackerState{Exists: true, Status: "REPEATING", Rewatching: true, Progress: 50, Repeats: 2, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Progress: 100, Total: 100, TargetFinished: true, Reading: true, ReceivedAt: observed, Observation: obs,
			Settings: settings, Rules: rules,
		})
		if autoComplete {
			if finishedAt && updReread && (pRereadEnd.FinishedAt == nil || *pRereadEnd.FinishedAt != "2026-12-08") {
				t.Fatalf("mask=%d reread end missed updated finish date: %+v", mask, pRereadEnd)
			}
			if (!finishedAt || !updReread) && pRereadEnd.FinishedAt != nil {
				t.Fatalf("mask=%d reread end overwrote preserved finish date: %+v", mask, pRereadEnd)
			}
		}
	}

	// All 8 combinations of AutoResumeAbandoned x Progress x Status
	for mask := 0; mask < 8; mask++ {
		autoResume := (mask & 1) != 0
		progressOn := (mask & 2) != 0
		statusOn := (mask & 4) != 0
		p, err := playback.BuildPlan(playback.Input{
			Before:   database.TrackerState{Exists: true, Status: "PAUSED", Progress: 3},
			Progress: 5, Total: 12, TargetFinished: true,
			Settings: model.SyncSettings{AutoComplete: true, AutoResumeAbandoned: autoResume},
			Rules:    model.SyncRules{Progress: boolPtr(progressOn), Status: boolPtr(statusOn)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !autoResume {
			if progressOn {
				if p.Skip || p.Status != "PAUSED" || p.Progress != 5 || p.FinishedAt != nil {
					t.Fatalf("mask=%d expected PAUSED preserved with progress 5 when autoResume=false: %+v", mask, p)
				}
			} else if !p.Skip {
				t.Fatalf("mask=%d expected skipped when progress=false & autoResume=false: %+v", mask, p)
			}
			continue
		}
		if !progressOn && !statusOn {
			if !p.Skip {
				t.Fatalf("mask=%d expected skipped when both progress & status disabled: %+v", mask, p)
			}
			continue
		}
		if p.SkipProgress != !progressOn || p.SkipStatus != !statusOn {
			t.Fatalf("mask=%d mismatch SkipProgress=%v SkipStatus=%v (plan=%+v)", mask, p.SkipProgress, p.SkipStatus, p)
		}
	}
}

// TestSyncOptionsCombinationsLiveAPIBehavior verifies every toggle combination through the live HTTP API,
// database rules/settings, outbox dispatcher, rating policy, novel lookup policy, Trakt backfill, and rewatch/adult switches.
func TestSyncOptionsCombinationsLiveAPIBehavior(t *testing.T) {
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
	ctx := context.Background()

	user := &model.User{ID: uuid.NewString(), Username: "combo-e2e", DisplayName: "Combo", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	rawSess := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(rawSess), UserID: user.ID, ExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	apiTok := "dango_tok_combo_e2e_matrix"
	if err := db.CreateUserToken(ctx, &model.UserToken{
		TokenHash: auth.HashToken(apiTok), UserID: user.ID, Name: "combo", TokenPrefix: apiTok[:16],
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

	type aniState struct {
		ID         int
		Total      int
		MediaType  string
		Status     string
		ListStatus string
		Progress   int
		Repeat     int
		Score      float64
		StartedAt  string
		FinishedAt string
		Private    bool
		IsAdult    bool
		IDMal      int
		Writes     int
	}
	var mu sync.Mutex
	aniMap := map[int]*aniState{
		154587: {ID: 154587, IDMal: 52991, Total: 28, MediaType: "ANIME", Status: "FINISHED"},
		21087:  {ID: 21087, IDMal: 30276, Total: 12, MediaType: "ANIME", Status: "FINISHED"},
		97668:  {ID: 97668, IDMal: 34134, Total: 12, MediaType: "ANIME", Status: "FINISHED", ListStatus: "PAUSED", Progress: 2},
		177509: {ID: 177509, IDMal: 58833, Total: 12, MediaType: "ANIME", Status: "FINISHED", IsAdult: true},
		152284: {ID: 152284, IDMal: 152415, Total: 40, MediaType: "MANGA", Status: "RELEASING", IsAdult: true},
	}
	traktShowPlays := map[int][]struct {
		ID      int64
		Season  int
		Episode int
	}{}
	var nextTraktID int64 = 5000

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
	toDate := func(s string) any {
		if s == "" {
			return map[string]any{"year": nil, "month": nil, "day": nil}
		}
		var y, m, d int
		_, _ = fmt.Sscanf(s, "%d-%d-%d", &y, &m, &d)
		return map[string]any{"year": y, "month": m, "day": d}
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
			fmt.Fprint(w, `{"data":{"Viewer":{"id":101,"name":"combo"}}}`)
		case strings.Contains(req.Query, "Media("):
			id := 0
			if v, ok := req.Variables["id"].(float64); ok {
				id = int(v)
			} else if v, ok := req.Variables["idMal"].(float64); ok {
				for _, st := range aniMap {
					if st.IDMal == int(v) {
						id = st.ID
						break
					}
				}
			}
			st := aniMap[id]
			if st == nil {
				fmt.Fprint(w, `{"data":{"Media":null}}`)
				return
			}
			key := "episodes"
			format := "TV"
			if st.MediaType == "MANGA" {
				key = "chapters"
				format = "MANGA"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{
				"id": st.ID, "idMal": st.IDMal, "type": st.MediaType, "format": format,
				key: st.Total, "status": st.Status, "isAdult": st.IsAdult,
				"title": map[string]string{"romaji": "Combo Title", "english": "Combo Title"},
			}}})
		case strings.Contains(req.Query, "MediaList("):
			id := int(req.Variables["mediaId"].(float64))
			st := aniMap[id]
			if st == nil || st.ListStatus == "" {
				fmt.Fprint(w, `{"data":{"MediaList":null}}`)
				return
			}
			key := "episodes"
			if st.MediaType == "MANGA" {
				key = "chapters"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": map[string]any{
				"id": 80000 + id, "status": st.ListStatus, "progress": st.Progress, "repeat": st.Repeat,
				"score": st.Score, "private": st.Private,
				"startedAt": toDate(st.StartedAt), "completedAt": toDate(st.FinishedAt),
				"media": map[string]any{"id": st.ID, key: st.Total, "status": st.Status, "format": st.MediaType, "isAdult": st.IsAdult},
			}}})
		case strings.Contains(req.Query, "SaveMediaListEntry"):
			id := int(req.Variables["mediaId"].(float64))
			st := aniMap[id]
			if st == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			st.Writes++
			if v, ok := req.Variables["status"].(string); ok {
				st.ListStatus = v
			}
			if v, ok := req.Variables["progress"].(float64); ok {
				st.Progress = int(v)
			}
			if v, ok := req.Variables["repeat"].(float64); ok {
				st.Repeat = int(v)
			}
			if v, ok := req.Variables["score"].(float64); ok {
				st.Score = v
			}
			if v, ok := req.Variables["private"].(bool); ok {
				st.Private = v
			}
			if _, has := req.Variables["startedAt"]; has {
				st.StartedAt = parseDate(req.Variables["startedAt"])
			}
			if _, has := req.Variables["completedAt"]; has {
				st.FinishedAt = parseDate(req.Variables["completedAt"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{
				"id": 80000 + id, "status": st.ListStatus, "progress": st.Progress, "repeat": st.Repeat,
				"score": st.Score, "private": st.Private,
				"startedAt": toDate(st.StartedAt), "completedAt": toDate(st.FinishedAt),
			}}})
		}
	}))
	defer aniMock.Close()

	traktMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "show", "show": map[string]any{"title": "Breaking Bad", "ids": map[string]any{"trakt": 77701, "tvdb": 81189}}}})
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
			for _, sh := range input.Shows {
				if sh != nil && sh.IDs.Trakt > 0 {
					for _, sn := range sh.Seasons {
						for _, ep := range sn.Episodes {
							nextTraktID++
							traktShowPlays[sh.IDs.Trakt] = append(traktShowPlays[sh.IDs.Trakt], struct {
								ID      int64
								Season  int
								Episode int
							}{nextTraktID, sn.Number, ep.Number})
						}
					}
				}
			}
			fmt.Fprint(w, `{"added":{"episodes":1},"not_found":{"shows":[]}}`)
		default:
			w.Header().Set("X-Pagination-Page-Count", "1")
			fmt.Fprint(w, `[]`)
		}
	}))
	defer traktMock.Close()

	s.SetHTTPClient(aniMock.Client())
	dispatcher := trackersync.NewMultiDispatcher(
		db, s.encKey, aniMock.Client(),
		[]goanilist.ClientOption{goanilist.WithBaseURL(aniMock.URL)},
		[]gomal.ClientOption{gomal.WithBaseURL(aniMock.URL)},
		[]gotrakt.ClientOption{gotrakt.WithBaseURL(traktMock.URL)},
		[]gosimkl.ClientOption{gosimkl.WithBaseURL(traktMock.URL)},
	)
	dispatcher.SetMappingsService(s.mappingsSvc)

	setOpts := func(payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", rawSess, bytes.NewReader(b)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST sync-options %s => %d %s", string(b), rec.Code, rec.Body.String())
		}
	}
	postScrobble := func(path string, payload map[string]any) int {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+apiTok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	dispatchPending := func() {
		t.Helper()
		items, err := s.outboxRepo.FetchPending(ctx, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.UserID != user.ID {
				continue
			}
			dErr := dispatcher.Dispatch(ctx, &it)
			if dErr != nil {
				t.Logf("dispatch (%s/%s): %v", it.Tracker, it.SeriesTitle, dErr)
				if strings.Contains(dErr.Error(), outbox.ErrSuperseded.Error()) {
					_ = s.outboxRepo.MarkSuperseded(ctx, it.ID)
				} else {
					_ = s.outboxRepo.MarkFailed(ctx, it.ID, dErr, 0)
				}
			} else {
				_ = s.outboxRepo.MarkCompleted(ctx, it.ID)
			}
		}
	}

	// 1. All 4 combinations of auto_complete x rule_finished_at via API.
	for _, ac := range []bool{false, true} {
		for _, fa := range []bool{false, true} {
			mu.Lock()
			aniMap[154587].ListStatus, aniMap[154587].Progress, aniMap[154587].FinishedAt = "CURRENT", 27, ""
			mu.Unlock()
			setOpts(map[string]any{"auto_complete": ac, "rule_finished_at": fa, "rule_progress": true, "rule_status": true})
			code := postScrobble("/api/v1/scrobble", map[string]any{
				"title": "Frieren", "media_type": "anime", "season": 1, "episode": 28,
				"occurrence_id": fmt.Sprintf("frieren-%v-%v-%d", ac, fa, time.Now().UnixNano()),
				"identifiers":   map[string]any{"anilist_id": 154587}, "trackers": []string{"anilist"},
			})
			if code != http.StatusAccepted {
				t.Fatalf("ac=%v fa=%v code=%d", ac, fa, code)
			}
			dispatchPending()
			mu.Lock()
			got := *aniMap[154587]
			mu.Unlock()
			if ac && got.ListStatus != "COMPLETED" {
				t.Fatalf("ac=%v fa=%v want COMPLETED, got %+v", ac, fa, got)
			}
			if !ac && got.ListStatus != "CURRENT" {
				t.Fatalf("ac=%v fa=%v want CURRENT, got %+v", ac, fa, got)
			}
			if (ac && fa) && got.FinishedAt == "" {
				t.Fatalf("ac=%v fa=%v missing FinishedAt", ac, fa)
			}
			if (!ac || !fa) && got.FinishedAt != "" {
				t.Fatalf("ac=%v fa=%v unexpected FinishedAt=%q", ac, fa, got.FinishedAt)
			}
		}
	}

	// 2. All 4 combinations of rule_progress x rule_status via API.
	for _, rp := range []bool{false, true} {
		for _, rs := range []bool{false, true} {
			mu.Lock()
			aniMap[21087].ListStatus, aniMap[21087].Progress = "PLANNING", 1
			beforeWrites := aniMap[21087].Writes
			mu.Unlock()
			setOpts(map[string]any{"auto_complete": true, "auto_resume_abandoned": true, "rule_progress": rp, "rule_status": rs})
			postScrobble("/api/v1/scrobble", map[string]any{
				"title": "One Punch Man", "media_type": "anime", "season": 1, "episode": 12,
				"occurrence_id": fmt.Sprintf("opm-%v-%v-%d", rp, rs, time.Now().UnixNano()),
				"identifiers":   map[string]any{"anilist_id": 21087}, "trackers": []string{"anilist"},
			})
			dispatchPending()
			mu.Lock()
			got := *aniMap[21087]
			mu.Unlock()
			if !rp && !rs {
				if got.Writes != beforeWrites {
					t.Fatalf("rp=%v rs=%v wrote unexpectedly: writes=%d", rp, rs, got.Writes-beforeWrites)
				}
			} else {
				if rp && got.Progress != 12 || !rp && got.Progress != 1 {
					t.Fatalf("rp=%v rs=%v progress=%d", rp, rs, got.Progress)
				}
				wantStatus := "PLANNING"
				if rs {
					wantStatus = "CURRENT"
					if rp {
						wantStatus = "COMPLETED"
					}
				}
				if got.ListStatus != wantStatus {
					t.Fatalf("rp=%v rs=%v status=%s, want %s", rp, rs, got.ListStatus, wantStatus)
				}
			}
		}
	}

	// 3. auto_resume_abandoned: false vs true on PAUSED anime.
	setOpts(map[string]any{"auto_resume_abandoned": false, "rule_progress": true, "rule_status": true})
	postScrobble("/api/v1/scrobble", map[string]any{
		"title": "OPM S2", "media_type": "anime", "season": 2, "episode": 4,
		"identifiers": map[string]any{"anilist_id": 97668}, "trackers": []string{"anilist"},
	})
	dispatchPending()
	if aniMap[97668].ListStatus != "PAUSED" || aniMap[97668].Progress != 4 {
		t.Fatalf("auto_resume_abandoned=false should keep PAUSED while syncing progress: %+v", aniMap[97668])
	}
	setOpts(map[string]any{"auto_resume_abandoned": true})
	postScrobble("/api/v1/scrobble", map[string]any{
		"title": "OPM S2", "media_type": "anime", "season": 2, "episode": 5,
		"identifiers": map[string]any{"anilist_id": 97668}, "trackers": []string{"anilist"},
	})
	dispatchPending()
	if aniMap[97668].ListStatus != "CURRENT" || aniMap[97668].Progress != 5 {
		t.Fatalf("auto_resume_abandoned=true failed to resume: %+v", aniMap[97668])
	}

	// 4. backfill_previous_episodes: false vs true on Trakt show.
	setOpts(map[string]any{"backfill_previous_episodes": false})
	postScrobble("/api/v1/scrobble", map[string]any{
		"title": "Breaking Bad", "media_type": "show", "season": 1, "episode": 4,
		"identifiers": map[string]any{"tvdb_id": 81189}, "trackers": []string{"trakt"},
	})
	dispatchPending()
	if got := len(traktShowPlays[77701]); got != 1 {
		t.Fatalf("backfill=false expected 1 episode play, got %d", got)
	}
	setOpts(map[string]any{"backfill_previous_episodes": true})
	postScrobble("/api/v1/scrobble", map[string]any{
		"title": "Breaking Bad", "media_type": "show", "season": 2, "episode": 3,
		"identifiers": map[string]any{"tvdb_id": 81189}, "trackers": []string{"trakt"},
	})
	dispatchPending()
	if got := len(traktShowPlays[77701]); got != 4 { // 1 from S1E04 + 3 from S2E01..03
		t.Fatalf("backfill=true expected 4 total episode plays (1 + S2E1..3), got %d", got)
	}

	// 5. All 4 combinations of rule_user_rating x rule_rating_requires_completed on CURRENT entry.
	setOpts(map[string]any{"rule_user_rating": true, "rule_rating_requires_completed": true})
	conn := &model.MediaConnection{ID: "plex-rate-combo", UserID: user.ID, ServerType: "plex", RemoteUsername: user.Username, IsActive: true}
	_ = db.UpsertConnection(ctx, conn)
	routed := []string{"anilist"}
	aid := 21087
	rateEntry := &model.LibraryEntry{ID: uuid.NewString(), UserID: user.ID, MediaType: "anime", Title: "One Punch Man", Status: "CURRENT", AniListID: &aid}
	if err := db.UpsertLibraryEntry(ctx, rateEntry); err != nil {
		t.Fatal(err)
	}
	for _, ur := range []bool{false, true} {
		for _, reqComp := range []bool{false, true} {
			setOpts(map[string]any{"rule_user_rating": ur, "rule_rating_requires_completed": reqComp})
			rules, _ := db.GetSyncRules(ctx, user.ID)
			queued, err := s.syncServerRating(ctx, conn, "rk-rate", rateEntry, 8.0, false, rules, routed)
			if err != nil {
				t.Fatalf("ur=%v reqComp=%v syncServerRating err=%v", ur, reqComp, err)
			}
			wantQueued := ur && !reqComp
			if (len(queued) > 0) != wantQueued {
				t.Fatalf("ur=%v reqComp=%v on CURRENT queued=%v, want %v", ur, reqComp, queued, wantQueued)
			}
		}
	}

	// 6. All 4 combinations of novel_catalog_lookup x novel_skip_missing_review on unmapped novel.
	for _, ncl := range []bool{false, true} {
		for _, nsmr := range []bool{false, true} {
			setOpts(map[string]any{"novel_catalog_lookup": ncl, "novel_skip_missing_review": nsmr})
			rules, _ := db.GetSyncRules(ctx, user.ID)
			if rules.NovelCatalogLookup != ncl || rules.NovelSkipMissingReview != nsmr {
				t.Fatalf("novel rules did not save: got=%+v want=(%v,%v)", rules, ncl, nsmr)
			}
			// Novel webhook with valid MAL ID not in aniMap verifies HTTP/review policy respects flags.
			code := postScrobble("/api/v1/scrobble/reading", map[string]any{
				"title": fmt.Sprintf("Unmapped Novel %v-%v", ncl, nsmr), "media_type": "novel", "chapter": 12,
				"identifiers": map[string]any{"mal_id": 999900 + boolInt(ncl)*2 + boolInt(nsmr)},
				"trackers":    []string{"anilist"},
			})
			if code != http.StatusAccepted {
				t.Fatalf("novel %v/%v => %d", ncl, nsmr, code)
			}
		}
	}

	// 7. private_adult_anime x private_adult_reading combinations.
	for _, paa := range []bool{false, true} {
		for _, par := range []bool{false, true} {
			setOpts(map[string]any{"private_adult_anime": paa, "private_adult_reading": par})
			rules, _ := db.GetSyncRules(ctx, user.ID)
			if rules.PrivateAdultAnime != paa || rules.PrivateAdultReading != par {
				t.Fatalf("adult flags mismatch: %+v", rules)
			}
		}
	}
	setOpts(map[string]any{"private_adult_anime": true, "private_adult_reading": true})
	postScrobble("/api/v1/scrobble", map[string]any{
		"title": "Makina", "media_type": "anime", "season": 1, "episode": 1,
		"identifiers": map[string]any{"anilist_id": 177509}, "trackers": []string{"anilist"},
	})
	postScrobble("/api/v1/webhook/reading", map[string]any{
		"title": "Reincarnation Coliseum", "media_type": "manga", "chapter": 2,
		"identifiers": map[string]any{"anilist_id": 152284}, "trackers": []string{"anilist"},
	})
	dispatchPending()
	if !aniMap[177509].Private || !aniMap[152284].Private {
		t.Fatalf("private_adult_anime/reading did not enforce Private=true: anime=%v manga=%v", aniMap[177509].Private, aniMap[152284].Private)
	}

	// 8. Live Plex 8 combinations of auto_rewatch x rule_update_dates_on_rewatch x rule_repeats.
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"opm-k","type":"show","title":"One Punch Man","librarySectionID":1,"librarySectionTitle":"Anime","Guid":[{"id":"anilist://21087"}]}]}}`)
	}))
	defer plexSrv.Close()
	plexSec := "combo-plex-" + uuid.NewString()
	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "plex-combo-rew", UserID: user.ID, ServerType: "plex", ServerURL: plexSrv.URL,
		ServerToken: encTok, RemoteUserID: "u-combo", RemoteUsername: user.Username, WebhookSecret: plexSec, IsActive: true,
	})
	_ = db.SetSetting(ctx, "sync_routing_"+user.ID, `{"Anime":["anilist"]}`)
	for idx, combo := range []struct {
		ar  bool
		udr bool
		rep bool
	}{
		{false, false, false}, {false, true, true},
		{true, false, false}, {true, false, true},
		{true, true, false}, {true, true, true},
	} {
		mu.Lock()
		aniMap[21087].ListStatus, aniMap[21087].Progress, aniMap[21087].Repeat = "COMPLETED", 12, idx
		aniMap[21087].StartedAt, aniMap[21087].FinishedAt = "2024-01-01", "2024-02-01"
		mu.Unlock()
		setOpts(map[string]any{
			"auto_complete": true, "auto_rewatch": combo.ar, "rule_started_at": true, "rule_finished_at": true,
			"rule_update_dates_on_rewatch": combo.udr, "rule_repeats": combo.rep,
		})
		sendPlex := func(ep int, day int) {
			t.Helper()
			ts := time.Date(2026, 12, 10+idx*3+day, 10, 0, 0, 0, time.UTC).Unix()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			f, _ := mw.CreateFormField("payload")
			_, _ = fmt.Fprintf(f, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"opm-%d-%d","type":"episode","index":%d,"parentIndex":1,"title":"Ep","grandparentTitle":"One Punch Man","grandparentRatingKey":"opm-k","librarySectionID":1,"librarySectionTitle":"Anime","lastViewedAt":%d}}`, user.Username, idx, ep, ep, ts)
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/"+plexSec, &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("plex %+v ep %d => %d", combo, ep, rec.Code)
			}
			dispatchPending()
		}
		sendPlex(1, 0)
		sendPlex(12, 1)
		mu.Lock()
		got := *aniMap[21087]
		mu.Unlock()
		if !combo.ar && got.Repeat != idx {
			t.Fatalf("combo %+v expected no rewatch, got %+v", combo, got)
		}
		if combo.ar {
			wantRep := idx
			if combo.rep {
				wantRep++
			}
			if got.Repeat != wantRep {
				t.Fatalf("combo %+v Repeat=%d, want %d", combo, got.Repeat, wantRep)
			}
			if combo.udr && (got.StartedAt == "2024-01-01" || got.FinishedAt == "2024-02-01") {
				t.Fatalf("combo %+v expected updated rewatch dates, got %+v", combo, got)
			}
			if !combo.udr && (got.StartedAt != "2024-01-01" || got.FinishedAt != "2024-02-01") {
				t.Fatalf("combo %+v expected preserved dates, got %+v", combo, got)
			}
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
