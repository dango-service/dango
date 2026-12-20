package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func TestPost01_ManualEditsIncreasingDecreasingStatusAndRestartRecovery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initial       int
		initialStatus string
		edits         []string
		wantWrites    []int
		wantStatuses  []string
		wantFinal     int
		wantStatus    string
		simulateCrash bool
	}{
		{
			name:          "decreasing_8_then_2",
			initial:       6,
			initialStatus: "CURRENT",
			edits:         []string{`{"progress":8}`, `{"progress":2}`},
			wantWrites:    []int{8, 2},
			wantStatuses:  []string{"reading", "reading"},
			wantFinal:     2,
			wantStatus:    "CURRENT",
		},
		{
			name:          "increasing_2_then_8",
			initial:       2,
			initialStatus: "CURRENT",
			edits:         []string{`{"progress":4}`, `{"progress":8}`},
			wantWrites:    []int{4, 8},
			wantStatuses:  []string{"reading", "reading"},
			wantFinal:     8,
			wantStatus:    "CURRENT",
		},
		{
			name:          "status_and_progress_change_with_crash_restart",
			initial:       6,
			initialStatus: "CURRENT",
			edits:         []string{`{"progress":8,"status":"PAUSED"}`, `{"progress":2,"status":"CURRENT"}`},
			wantWrites:    []int{8, 2},
			wantStatuses:  []string{"on_hold", "reading"},
			wantFinal:     2,
			wantStatus:    "CURRENT",
			simulateCrash: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			token, err := crypto.Encrypt("fixture-access", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
				ID: "mal-auth", UserID: user.ID, Tracker: "myanimelist",
				AccessToken: token, IsEnabled: true, SyncManga: true,
			}); err != nil {
				t.Fatal(err)
			}
			malID := 188109
			entry := &model.LibraryEntry{
				UserID: user.ID, Title: "Manual edit chronology", MediaType: "manga",
				Status: tc.initialStatus, Progress: tc.initial, MALID: &malID,
			}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for i, body := range tc.edits {
				rr := httptest.NewRecorder()
				s.ServeHTTP(rr, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(body)))
				if rr.Code != http.StatusOK {
					t.Fatalf("edit %d failed: %d %s", i, rr.Code, rr.Body.String())
				}
				var id string
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT id FROM sync_outbox WHERE user_id=? ORDER BY rowid DESC LIMIT 1`, user.ID).Scan(&id); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			if tc.simulateCrash {
				// Simulate first task left in 'processing' from a crashed worker before restart.
				if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET status='processing' WHERE id=?`, ids[0]); err != nil {
					t.Fatal(err)
				}
			}

			var mu sync.Mutex
			remote := tc.initial
			remoteStatus := "reading"
			var writes []int
			var statusWrites []string
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				state := map[string]any{"status": remoteStatus, "num_chapters_read": remote, "num_volumes_read": 1, "score": 7}
				if req.Method == http.MethodGet {
					data, _ := json.Marshal(map[string]any{"id": malID, "title": "Fixture", "my_list_status": state})
					return watchlistResponse(req, string(data)), nil
				}
				if err := req.ParseForm(); err != nil {
					return nil, err
				}
				n, err := strconv.Atoi(req.PostForm.Get("num_chapters_read"))
				if err != nil {
					return nil, err
				}
				st := req.PostForm.Get("status")
				writes = append(writes, n)
				statusWrites = append(statusWrites, st)
				remote = n
				remoteStatus = st
				state["num_chapters_read"] = n
				state["status"] = st
				data, _ := json.Marshal(state)
				return watchlistResponse(req, string(data)), nil
			})}
			dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, client, nil, nil, nil, nil)
			engine := outbox.NewEngine(s.outboxRepo, dispatcher)
			engine.Start(ctx)
			defer engine.Stop()

			deadline := time.Now().Add(8 * time.Second)
			for time.Now().Before(deadline) {
				var done int
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE id IN (?,?) AND status='completed'`, ids[0], ids[1]).Scan(&done); err != nil {
					t.Fatal(err)
				}
				if done == 2 {
					mu.Lock()
					defer mu.Unlock()
					local, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(writes, tc.wantWrites) || !reflect.DeepEqual(statusWrites, tc.wantStatuses) {
						t.Fatalf("writes=%v (want %v), statuses=%v (want %v)", writes, tc.wantWrites, statusWrites, tc.wantStatuses)
					}
					if remote != tc.wantFinal || local.Progress != tc.wantFinal || local.Status != tc.wantStatus {
						t.Fatalf("remote=%d local=%d status=%s; want final=%d status=%s", remote, local.Progress, local.Status, tc.wantFinal, tc.wantStatus)
					}
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("manual edits did not complete within deadline")
		})
	}
}

func TestPost02_ScopedMappingsResolveCollidingMALIDsWithoutTextSimilarity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		localType    string
		wantAniList  int
		wantMAL      int
		wantRejected int
	}{
		{name: "manga_uses_manga_collision", localType: "manga", wantAniList: 999888, wantMAL: 52991, wantRejected: 154587},
		{name: "manhwa_uses_manga_collision", localType: "manhwa", wantAniList: 999888, wantMAL: 52991, wantRejected: 154587},
		{name: "novel_uses_novel_collision", localType: "novel", wantAniList: 777666, wantMAL: 52991, wantRejected: 999888},
		{name: "anime_uses_anime_collision", localType: "anime", wantAniList: 154587, wantMAL: 52991, wantRejected: 999888},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			configureReaderTestTracker(t, db, user.ID, "anilist", true, true)

			malID := tc.wantMAL
			entry := &model.LibraryEntry{
				UserID: user.ID, MediaType: tc.localType, Title: "Completely Localized Unrelated Name",
				Progress: 4, Status: "CURRENT", MALID: &malID,
			}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(s.cfg.DataDir, "mappings")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			animeData, _ := json.Marshal([]map[string]any{{"title": "Anime Title Alpha", "type": "anime", "mal_id": malID, "anilist_id": 154587}})
			mangaData, _ := json.Marshal([]map[string]any{{"title": "Manga Title Beta", "type": "manga", "mal_id": malID, "anilist_id": 999888}, {"title": "Novel Title Gamma", "type": "novel", "mal_id": malID, "anilist_id": 777666}})
			if err := os.WriteFile(filepath.Join(dir, "anime_mapping.json"), animeData, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "manga_mapping.json"), mangaData, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.mappingsSvc.LoadFromDisk(); err != nil {
				t.Fatal(err)
			}

			// Test status + progress + rating edit with colliding MAL IDs
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"progress":5,"status":"PAUSED","score":8}`)))
			if rr.Code != http.StatusOK {
				t.Fatalf("HTTP %d %s", rr.Code, rr.Body.String())
			}

			tasks, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(tasks) != 2 {
				t.Fatalf("expected edit + rating tasks, got %d: %+v", len(tasks), tasks)
			}
			wantTarget := fmt.Sprintf("anilist:%d", tc.wantAniList)
			rejectedTarget := fmt.Sprintf("anilist:%d", tc.wantRejected)
			for _, task := range tasks {
				if task.TargetMediaID == rejectedTarget {
					t.Fatalf("task %s borrowed opposite catalog ID %s", task.MediaType, task.TargetMediaID)
				}
				if task.TargetMediaID != wantTarget {
					t.Fatalf("task %s target=%s, want %s", task.MediaType, task.TargetMediaID, wantTarget)
				}
			}
		})
	}
}

func TestPost02_OppositeOnlyMappingNeverBorrowsIdentityEvenOnStatusOrRating(t *testing.T) {
	for _, tc := range []struct {
		localType  string
		mappedType string
	}{
		{"manga", "anime"},
		{"novel", "anime"},
		{"novel", "manga"},
		{"manga", "novel"},
		{"anime", "manga"},
		{"anime", "novel"},
	} {
		t.Run(tc.localType+"_vs_"+tc.mappedType, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
			configureReaderTestTracker(t, db, user.ID, "myanimelist", true, true)

			malID := 52991
			entry := &model.LibraryEntry{
				UserID: user.ID, MediaType: tc.localType, Title: "Localized Title",
				Progress: 3, Status: "CURRENT", MALID: &malID,
			}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(s.cfg.DataDir, "mappings")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal([]map[string]any{{"title": "Other Catalog", "type": tc.mappedType, "mal_id": malID, "anilist_id": 154587}})
			if err := os.WriteFile(filepath.Join(dir, "community_mapping.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.mappingsSvc.LoadFromDisk(); err != nil {
				t.Fatal(err)
			}

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"status":"PAUSED","score":9}`)))
			if rr.Code != http.StatusOK {
				t.Fatalf("HTTP %d %s", rr.Code, rr.Body.String())
			}

			tasks, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			// Only MAL should be queued; AniList must NOT receive borrowed ID 154587
			if len(tasks) != 2 {
				t.Fatalf("expected only MAL edit+rating (2 tasks), got %d: %+v", len(tasks), tasks)
			}
			for _, task := range tasks {
				if task.Tracker == "anilist" || strings.Contains(task.TargetMediaID, "154587") {
					t.Fatalf("borrowed opposite AniList ID in task: %+v", task)
				}
				if task.Tracker != "myanimelist" || task.TargetMediaID != "mal:52991" {
					t.Fatalf("unexpected task: %+v", task)
				}
			}
		})
	}
}

func TestPost01_DatabaseReopenPreservesChronologyOnLegacyDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reopen.db")
	db1, err := database.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db1.CreateUser(ctx, &model.User{ID: "u1", Username: "u1", DisplayName: "u1", Role: "member", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Inject legacy Go-bound timestamps with earlier=8 and later=2
	if _, err := db1.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox
		(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status, created_at, updated_at)
		VALUES
		('e8', 'k8', 'u1', 'mal', 'edit_manga', 'mal:10', 'mal:10', 'Work', 1, 8, 'pending', '2026-11-25 17:00:00 +0000 UTC', '2026-11-25 17:00:00 +0000 UTC'),
		('e2', 'k2', 'u1', 'myanimelist', 'edit_manga', 'mal:10', 'mal:10', 'Work', 1, 2, 'pending', '2026-11-25 17:01:00 +0000 UTC', '2026-11-25 17:01:00 +0000 UTC')`); err != nil {
		t.Fatal(err)
	}
	if err := db1.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := database.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	repo := outbox.NewRepository(db2.SQLDB())
	batch, err := repo.FetchPending(ctx, 10)
	if err != nil || len(batch) != 2 || batch[0].ID != "e8" || batch[1].ID != "e2" {
		t.Fatalf("after reopen migration, order=%+v err=%v; want [e8 e2]", batch, err)
	}
}
