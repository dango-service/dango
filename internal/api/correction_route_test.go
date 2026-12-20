package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func TestLibraryCorrectionRouteMatchesWorker(t *testing.T) {
	for _, tc := range []struct {
		name, kind, tracker, routing          string
		enabled, anime, wantQueued, wantError bool
	}{
		{name: "anime_disabled", kind: "anime", tracker: "myanimelist", enabled: true},
		{name: "anime_enabled", kind: "anime", tracker: "myanimelist", enabled: true, anime: true, wantQueued: true},
		{name: "reader_default", kind: "manga", tracker: "myanimelist", enabled: true, wantQueued: true},
		{name: "reader_mal_alias", kind: "manhwa", tracker: "mal", enabled: true, routing: `{"__manga_reading__":["MAL"]}`, wantQueued: true},
		{name: "reader_disabled", kind: "manga", tracker: "myanimelist", enabled: true, routing: `{"__manga_reading__":[]}`},
		{name: "account_disabled", kind: "manga", tracker: "myanimelist"},
		{name: "invalid_routes", kind: "manga", tracker: "myanimelist", enabled: true, routing: `{`, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			configureReaderTestTracker(t, db, user.ID, tc.tracker, tc.anime, false)
			account, err := db.GetTrackerAuth(ctx, user.ID, tc.tracker)
			if err != nil {
				t.Fatal(err)
			}
			account.IsEnabled = tc.enabled
			if err := db.UpsertTrackerAuth(ctx, account); err != nil {
				t.Fatal(err)
			}
			if tc.routing != "" {
				if err := db.SetSetting(ctx, "sync_routing_"+user.ID, tc.routing); err != nil {
					t.Fatal(err)
				}
			}
			malID := 188109
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: tc.kind, Title: "Correction route", Status: "CURRENT", Progress: 29, MALID: &malID}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"progress":30}`)))
			if tc.wantError {
				if rr.Code != http.StatusInternalServerError {
					t.Fatalf("status=%d %s", rr.Code, rr.Body.String())
				}
			} else if rr.Code != http.StatusOK {
				t.Fatalf("status=%d %s", rr.Code, rr.Body.String())
			}
			items, err := s.outboxRepo.FetchPending(ctx, 10)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantQueued {
				if len(items) != 1 {
					t.Fatalf("queued=%v response=%s", items, rr.Body.String())
				}
				dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, http.DefaultClient, nil, nil, nil, nil)
				eligible, err := dispatcher.IsEligible(ctx, &items[0])
				if err != nil || !eligible {
					t.Fatalf("eligible=%v err=%v", eligible, err)
				}
			} else {
				if len(items) != 0 {
					t.Fatalf("ineligible corrections enqueued: %v", items)
				}
				if !tc.wantError {
					var response struct {
						Queued      []string          `json:"queued_trackers"`
						Diagnostics map[string]string `json:"correction_diagnostics"`
					}
					if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					if len(response.Queued) != 0 || len(response.Diagnostics) != 1 {
						t.Fatalf("missing correction diagnosis: %s", rr.Body.String())
					}
				}
			}
		})
	}
}

func TestReadingCorrectionPrecedesNextChapterIncludingLegacyPending(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy_%v", legacy), func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			secret, err := crypto.Encrypt("fixture-access", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			authTracker := "myanimelist"
			if legacy {
				authTracker = "mal"
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "reader-auth", UserID: user.ID, Tracker: authTracker, AccessToken: secret, IsEnabled: true, SyncManga: false}); err != nil {
				t.Fatal(err)
			}
			malID := 188109
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "manga", Title: "Ordered reader correction", Status: "CURRENT", Progress: 28, MALID: &malID}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			var correction model.OutboxItem
			if legacy {
				correction = model.OutboxItem{ID: "old-correction", IdempotencyKey: "library-edit:legacy", UserID: user.ID, Tracker: "myanimelist", MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109", SeriesTitle: entry.Title, SeasonNumber: 1, EpisodeNumber: 29}
				if err := db.SaveManualCorrection(ctx, correction.ID, "legacy-group", entry.ID, "PAUSED", "CURRENT", 28); err != nil {
					t.Fatal(err)
				}
				if err := s.outboxRepo.Enqueue(ctx, &correction); err != nil {
					t.Fatal(err)
				}
			} else {
				rr := httptest.NewRecorder()
				s.ServeHTTP(rr, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"progress":29,"status":"PAUSED"}`)))
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d %s", rr.Code, rr.Body.String())
				}
				items, err := s.outboxRepo.FetchPending(ctx, 10)
				if err != nil || len(items) != 1 {
					t.Fatalf("items=%v err=%v", items, err)
				}
				correction = items[0]
			}
			if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET created_at=?,updated_at=? WHERE id=?`, time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(-time.Hour), correction.ID); err != nil {
				t.Fatal(err)
			}
			chapter := &model.OutboxItem{ID: "next-chapter", IdempotencyKey: "reader-next", UserID: user.ID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:188109", SeriesTitle: entry.Title, SeasonNumber: 1, EpisodeNumber: 30}
			if err := s.outboxRepo.Enqueue(ctx, chapter); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET updated_at=? WHERE id=?`, time.Now().UTC().Add(-time.Minute), chapter.ID); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var progressWrites []int
			var statusWrites []string
			remote := map[string]any{"status": "reading", "num_chapters_read": 28, "num_volumes_read": 2, "score": 6, "start_date": "2026-11-01"}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				if !strings.Contains(req.URL.Host, "myanimelist") {
					return nil, fmt.Errorf("unexpected provider %s", req.URL.Host)
				}
				if req.Method == http.MethodGet {
					data, _ := json.Marshal(map[string]any{"id": 188109, "title": "Fixture", "num_chapters": 100, "my_list_status": remote})
					return watchlistResponse(req, string(data)), nil
				}
				if req.Method != http.MethodPatch {
					return nil, fmt.Errorf("unexpected method %s", req.Method)
				}
				if err := req.ParseForm(); err != nil {
					return nil, err
				}
				n, err := strconv.Atoi(req.PostForm.Get("num_chapters_read"))
				if err != nil {
					return nil, err
				}
				remote["num_chapters_read"] = n
				remote["status"] = req.PostForm.Get("status")
				progressWrites = append(progressWrites, n)
				statusWrites = append(statusWrites, req.PostForm.Get("status"))
				data, _ := json.Marshal(remote)
				return watchlistResponse(req, string(data)), nil
			})}
			dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, client, nil, nil, nil, nil)
			engine := outbox.NewEngine(s.outboxRepo, dispatcher)
			engine.Start(ctx)
			defer engine.Stop()
			deadline := time.Now().Add(8 * time.Second)
			for time.Now().Before(deadline) {
				var done int
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE id IN (?,?) AND status='completed'`, correction.ID, chapter.ID).Scan(&done); err != nil {
					t.Fatal(err)
				}
				if done == 2 {
					mu.Lock()
					defer mu.Unlock()
					if !reflect.DeepEqual(progressWrites, []int{29, 30}) || !reflect.DeepEqual(statusWrites, []string{"on_hold", "reading"}) {
						t.Fatalf("writes=%v statuses=%v", progressWrites, statusWrites)
					}
					if remote["num_volumes_read"] != 2 || remote["score"] != 6 {
						t.Fatalf("unrelated fields changed: %v", remote)
					}
					before, err := db.GetUndoSnapshot(ctx, correction.ID)
					if err != nil || before == nil || before.Before.Progress != 28 || before.After.Progress != 29 || before.TargetMediaID != "mal:188109" {
						t.Fatalf("correction snapshot=%+v err=%v", before, err)
					}
					after, err := db.GetUndoSnapshot(ctx, chapter.ID)
					if err != nil || after == nil || after.Before.Progress != 29 || after.After.Progress != 30 {
						t.Fatalf("chapter snapshot=%+v err=%v", after, err)
					}
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("correction or next chapter remained pending")
		})
	}
}
