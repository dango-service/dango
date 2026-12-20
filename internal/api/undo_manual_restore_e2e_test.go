package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestManualRestoreConfirmationAndPosteriorTimelineBlocking(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist", "simkl"} {
		t.Run(tracker, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()

			token, err := crypto.Encrypt("secret-token", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
				ID: "auth-" + tracker, UserID: user.ID, Tracker: tracker,
				AccessToken: token, ClientID: "client-id", IsEnabled: true, SyncAnime: true,
			}); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			remoteProgress := 3
			remoteStatus := "CURRENT"
			if tracker != "anilist" {
				remoteStatus = "watching"
			}
			simklEpisodes := []database.TrackerEpisode{{Season: 0, Number: 1}, {Season: 0, Number: 2}, {Season: 0, Number: 3}}

			s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				host := strings.ToLower(r.URL.Host)
				switch {
				case strings.Contains(host, "anilist"):
					var req struct {
						Query     string         `json:"query"`
						Variables map[string]any `json:"variables"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					switch {
					case strings.Contains(req.Query, "Viewer"):
						return watchlistResponse(r, `{"data":{"Viewer":{"id":1}}}`), nil
					case strings.Contains(req.Query, "SaveMediaListEntry"):
						if v, ok := req.Variables["progress"].(float64); ok {
							remoteProgress = int(v)
						}
						if v, ok := req.Variables["status"].(string); ok && v != "" {
							remoteStatus = v
						}
						return watchlistResponse(r, fmt.Sprintf(`{"data":{"SaveMediaListEntry":{"id":1,"mediaId":100,"status":%q,"progress":%d}}}`, remoteStatus, remoteProgress)), nil
					case strings.Contains(req.Query, "MediaList("):
						return watchlistResponse(r, fmt.Sprintf(`{"data":{"MediaList":{"id":1,"mediaId":100,"status":%q,"progress":%d}}}`, remoteStatus, remoteProgress)), nil
					default:
						return watchlistResponse(r, `{}`), nil
					}
				case strings.Contains(host, "myanimelist"):
					if r.Method == http.MethodPatch {
						_ = r.ParseForm()
						if v := r.PostForm.Get("num_watched_episodes"); v != "" {
							_, _ = fmt.Sscan(v, &remoteProgress)
						}
						if v := r.PostForm.Get("status"); v != "" {
							remoteStatus = v
						}
						return watchlistResponse(r, fmt.Sprintf(`{"status":%q,"num_episodes_watched":%d}`, remoteStatus, remoteProgress)), nil
					}
					return watchlistResponse(r, fmt.Sprintf(`{"id":100,"title":"Test Anime","my_list_status":{"status":%q,"num_episodes_watched":%d}}`, remoteStatus, remoteProgress)), nil
				case strings.Contains(host, "simkl"):
					if r.Method == http.MethodPost && r.URL.Path == "/sync/history/remove" {
						var body struct {
							Anime []struct {
								Episodes []struct {
									Number int `json:"number"`
								} `json:"episodes"`
							} `json:"anime"`
						}
						_ = json.NewDecoder(r.Body).Decode(&body)
						removeSet := map[int]bool{}
						for _, a := range body.Anime {
							for _, ep := range a.Episodes {
								removeSet[ep.Number] = true
							}
						}
						kept := simklEpisodes[:0]
						for _, ep := range simklEpisodes {
							if !removeSet[ep.Number] {
								kept = append(kept, ep)
							}
						}
						simklEpisodes = kept
						remoteProgress = len(simklEpisodes)
						return watchlistResponse(r, fmt.Sprintf(`{"deleted":{"episodes":%d}}`, len(removeSet))), nil
					}
					if r.Method == http.MethodPost && r.URL.Path == "/sync/add-to-list" {
						var body struct {
							To string `json:"to"`
						}
						_ = json.NewDecoder(r.Body).Decode(&body)
						if body.To != "" {
							remoteStatus = body.To
						}
						return watchlistResponse(r, `{}`), nil
					}
					var eps []map[string]any
					for _, ep := range simklEpisodes {
						eps = append(eps, map[string]any{"number": ep.Number})
					}
					payload, _ := json.Marshal(map[string]any{
						"anime": []any{map[string]any{
							"status":                 remoteStatus,
							"watched_episodes_count": len(simklEpisodes),
							"show":                   map[string]any{"ids": map[string]int{"simkl": 100}},
							"seasons":                []any{map[string]any{"number": 1, "episodes": eps}},
						}},
					})
					return watchlistResponse(r, string(payload)), nil
				default:
					return watchlistResponse(r, `{}`), nil
				}
			})})

			targetID := tracker + ":100"
			if tracker == "myanimelist" {
				targetID = "mal:100"
			}
			baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

			seedCompleted := func(id string, ep int, offset time.Duration) {
				t.Helper()
				created := baseTime.Add(offset)
				it := &model.OutboxItem{
					ID:             id,
					IdempotencyKey: "key-" + id,
					UserID:         user.ID,
					Tracker:        tracker,
					MediaType:      "anime",
					MediaItemID:    "tvdb:100",
					TargetMediaID:  targetID,
					SeriesTitle:    "Test Anime",
					SeasonNumber:   1,
					EpisodeNumber:  ep,
					Status:         "pending",
					MaxRetries:     5,
					CreatedAt:      created,
					UpdatedAt:      created,
				}
				if err := s.outboxRepo.Enqueue(ctx, it); err != nil {
					t.Fatal(err)
				}
				if err := s.outboxRepo.MarkCompleted(ctx, id); err != nil {
					t.Fatal(err)
				}
				before := database.TrackerState{Exists: true, Status: remoteStatus, Progress: ep - 1, WatchStateComplete: true}
				after := database.TrackerState{Exists: true, Status: remoteStatus, Progress: ep, WatchStateComplete: true}
				if tracker == "simkl" {
					for i := 1; i <= ep-1; i++ {
						before.Episodes = append(before.Episodes, database.TrackerEpisode{Season: 0, Number: i})
					}
					for i := 1; i <= ep; i++ {
						after.Episodes = append(after.Episodes, database.TrackerEpisode{Season: 0, Number: i})
					}
				}
				if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
					EventID: id, TargetMediaID: targetID, Before: before, After: after,
				}); err != nil {
					t.Fatal(err)
				}
			}

			// Seed Ep 1, Ep 2, Ep 3 in order.
			seedCompleted("ev-ep1", 1, 0)
			seedCompleted("ev-ep2", 2, time.Minute)
			seedCompleted("ev-ep3", 3, 2*time.Minute)

			// Seed an unrelated title & same-ID manga that must NOT be blocked when anime Ep 1 is restored.
			unrelated := &model.OutboxItem{
				ID: "ev-other", IdempotencyKey: "key-other", UserID: user.ID, Tracker: tracker,
				MediaType: "anime", MediaItemID: "tvdb:999", TargetMediaID: strings.Replace(targetID, "100", "999", 1),
				SeriesTitle: "Other Anime", SeasonNumber: 1, EpisodeNumber: 2, Status: "pending", MaxRetries: 5,
				CreatedAt: baseTime.Add(3 * time.Minute), UpdatedAt: baseTime.Add(3 * time.Minute),
			}
			if err := s.outboxRepo.Enqueue(ctx, unrelated); err != nil {
				t.Fatal(err)
			}
			_ = s.outboxRepo.MarkCompleted(ctx, unrelated.ID)
			_ = db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
				EventID: unrelated.ID, TargetMediaID: unrelated.TargetMediaID,
				Before: database.TrackerState{Exists: true, Status: remoteStatus, Progress: 1, WatchStateComplete: true},
				After:  database.TrackerState{Exists: true, Status: remoteStatus, Progress: 2, WatchStateComplete: true},
			})

			if tracker != "simkl" {
				id := 100
				entry := &model.LibraryEntry{UserID: user.ID, Title: "Test Anime", MediaType: "anime", Progress: 3, Status: "CURRENT"}
				if tracker == "anilist" {
					entry.AniListID = &id
				} else {
					entry.MALID = &id
				}
				if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
					t.Fatal(err)
				}
			}
			// 1. Attempting to undo Ep 1 without confirmation must return 409 with requires_confirmation + current/before progress.
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/ev-ep1/undo", session, nil))
			if rec.Code != http.StatusConflict {
				t.Fatalf("expected 409 confirmation prompt for ev-ep1, got %d %s", rec.Code, rec.Body.String())
			}
			var conflictResp struct {
				RequiresConfirmation bool                  `json:"requires_confirmation"`
				Confirmation         string                `json:"confirmation"`
				CurrentState         database.TrackerState `json:"current_state"`
				BeforeState          database.TrackerState `json:"before_state"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &conflictResp); err != nil {
				t.Fatal(err)
			}
			if !conflictResp.RequiresConfirmation || conflictResp.Confirmation == "" || conflictResp.CurrentState.Progress != 3 || conflictResp.BeforeState.Progress != 0 {
				t.Fatalf("invalid confirmation payload: %+v body=%s", conflictResp, rec.Body.String())
			}

			// 2. Wrong confirmation must fail without mutating tracker.
			recWrong := httptest.NewRecorder()
			s.ServeHTTP(recWrong, authenticatedRequest(http.MethodPost, "/api/v1/events/ev-ep1/undo", session, strings.NewReader(`{"confirmation":"bad-token"}`)))
			if recWrong.Code != http.StatusConflict {
				t.Fatalf("expected 409 for wrong confirmation, got %d %s", recWrong.Code, recWrong.Body.String())
			}

			// 3. Valid confirmation restores tracker back to progress=0 and marks ev-ep1 undone.
			recConfirm := httptest.NewRecorder()
			s.ServeHTTP(recConfirm, authenticatedRequest(http.MethodPost, "/api/v1/events/ev-ep1/undo", session, strings.NewReader(fmt.Sprintf(`{"confirmation":%q}`, conflictResp.Confirmation))))
			if recConfirm.Code != http.StatusOK {
				t.Fatalf("confirmed manual restore failed: %d %s", recConfirm.Code, recConfirm.Body.String())
			}
			mu.Lock()
			gotProgress := remoteProgress
			mu.Unlock()
			if gotProgress != 0 {
				t.Fatalf("tracker progress after manual restore of Ep1 = %d, want 0", gotProgress)
			}

			if tracker != "simkl" {
				var progress int
				if err := db.SQLDB().QueryRowContext(ctx, "SELECT progress FROM library_entries WHERE user_id=? AND title='Test Anime'", user.ID).Scan(&progress); err != nil || progress != 0 {
					t.Fatalf("local library differs from restored tracker: progress=%d error=%v", progress, err)
				}
			}
			// 4. Posterior tasks (ev-ep2, ev-ep3) stay in timeline marked as superseded, with can_undo=false and undo_blocked=true.
			listRec := httptest.NewRecorder()
			s.ServeHTTP(listRec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=20", session, nil))
			if listRec.Code != http.StatusOK {
				t.Fatalf("events list failed: %d %s", listRec.Code, listRec.Body.String())
			}
			var events []map[string]any
			if err := json.Unmarshal(listRec.Body.Bytes(), &events); err != nil {
				t.Fatal(err)
			}
			byID := map[string]map[string]any{}
			for _, ev := range events {
				byID[fmt.Sprint(ev["id"])] = ev
			}
			if byID["ev-ep1"]["status"] != "undone" {
				t.Fatalf("ev-ep1 should be undone, got %+v", byID["ev-ep1"])
			}
			for _, laterID := range []string{"ev-ep2", "ev-ep3"} {
				ev := byID[laterID]
				if ev == nil || ev["status"] != "superseded" || ev["can_undo"] != false || ev["undo_blocked"] != true || ev["last_error"] != "Superseded by manual restore of an earlier event" {
					t.Fatalf("%s should be marked superseded in timeline with can_undo=false and undo_blocked=true: %+v", laterID, ev)
				}
				// Direct POST undo on blocked later event must be refused with 409!
				blockedRec := httptest.NewRecorder()
				s.ServeHTTP(blockedRec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+laterID+"/undo", session, nil))
				if blockedRec.Code != http.StatusConflict {
					t.Fatalf("blocked event %s undo returned %d, want 409: %s", laterID, blockedRec.Code, blockedRec.Body.String())
				}
			}

			// Unrelated series must remain undoable.
			if byID["ev-other"]["can_undo"] != true || byID["ev-other"]["undo_blocked"] != false {
				t.Fatalf("unrelated title should remain undoable: %+v", byID["ev-other"])
			}

			// 5. A new sync for episode 4 created AFTER the manual restore must NOT be blocked.
			seedCompleted("ev-ep4-after", 4, 5*time.Minute)
			listRec2 := httptest.NewRecorder()
			s.ServeHTTP(listRec2, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=20", session, nil))
			var events2 []map[string]any
			if err := json.Unmarshal(listRec2.Body.Bytes(), &events2); err != nil {
				t.Fatal(err)
			}
			for _, ev := range events2 {
				if ev["id"] == "ev-ep4-after" {
					if ev["can_undo"] != true || ev["undo_blocked"] != false {
						t.Fatalf("new sync after manual restore must be undoable: %+v", ev)
					}
				}
			}
		})
	}
}

func TestNormalLIFOUndoRemainsUnblocked(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	token, err := crypto.Encrypt("secret-token", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "auth-al", UserID: user.ID, Tracker: "anilist",
		AccessToken: token, IsEnabled: true, SyncAnime: true,
	}); err != nil {
		t.Fatal(err)
	}

	remoteProgress := 2
	s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case strings.Contains(req.Query, "Viewer"):
			return watchlistResponse(r, `{"data":{"Viewer":{"id":1}}}`), nil
		case strings.Contains(req.Query, "SaveMediaListEntry"):
			remoteProgress = int(req.Variables["progress"].(float64))
			return watchlistResponse(r, fmt.Sprintf(`{"data":{"SaveMediaListEntry":{"id":1,"mediaId":100,"status":"CURRENT","progress":%d}}}`, remoteProgress)), nil
		case strings.Contains(req.Query, "MediaList("):
			return watchlistResponse(r, fmt.Sprintf(`{"data":{"MediaList":{"id":1,"mediaId":100,"status":"CURRENT","progress":%d}}}`, remoteProgress)), nil
		default:
			return watchlistResponse(r, `{}`), nil
		}
	})})

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i := 1; i <= 2; i++ {
		id := fmt.Sprintf("lifo-%d", i)
		created := base.Add(time.Duration(i) * time.Minute)
		_ = s.outboxRepo.Enqueue(ctx, &model.OutboxItem{
			ID: id, IdempotencyKey: "k-" + id, UserID: user.ID, Tracker: "anilist",
			MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "anilist:100",
			SeriesTitle: "LIFO Show", SeasonNumber: 1, EpisodeNumber: i, Status: "pending", MaxRetries: 5,
			CreatedAt: created, UpdatedAt: created,
		})
		_ = s.outboxRepo.MarkCompleted(ctx, id)
		_ = db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
			EventID: id, TargetMediaID: "anilist:100",
			Before: database.TrackerState{Exists: true, Status: "CURRENT", Progress: i - 1},
			After:  database.TrackerState{Exists: true, Status: "CURRENT", Progress: i},
		})
	}

	// Undo latest (ep 2) -> succeeds with no confirmation and leaves ep 1 unblocked!
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, authenticatedRequest(http.MethodPost, "/api/v1/events/lifo-2/undo", session, nil))
	if rec2.Code != http.StatusOK || remoteProgress != 1 {
		t.Fatalf("normal LIFO undo ep2 failed: %d %s progress=%d", rec2.Code, rec2.Body.String(), remoteProgress)
	}

	rec1 := httptest.NewRecorder()
	s.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, "/api/v1/events/lifo-1/undo", session, nil))
	if rec1.Code != http.StatusOK || remoteProgress != 0 {
		t.Fatalf("normal LIFO undo ep1 after ep2 failed: %d %s progress=%d", rec1.Code, rec1.Body.String(), remoteProgress)
	}
}
