package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestRatingUndoPreservesLaterPlaybackAndRefusesNewerScores(t *testing.T) {
	for _, scenario := range []string{"restore", "restore unrated", "remote changed", "local changed"} {
		t.Run(scenario, func(t *testing.T) {
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			before, after := 7.0, 8.0
			if scenario == "restore unrated" {
				before = 0
			}
			malID := 123
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Rated anime", MALID: &malID, Status: "COMPLETED", Progress: 12, Score: &after}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			encrypted, err := crypto.Encrypt("test-mal-token", srv.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "rating-auth", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, AccessToken: encrypted, ClientID: "client"}); err != nil {
				t.Fatal(err)
			}
			item := &model.OutboxItem{ID: "rating-event", IdempotencyKey: "rating:event", UserID: user.ID, Tracker: "myanimelist", MediaType: "rate_anime", TargetMediaID: "mal:123", MediaItemID: "mal:123", SeriesTitle: entry.Title}
			if err := db.SaveRatingChange(ctx, item.ID, after, false); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveLibraryRatingEdit(ctx, item.ID, "rating-group", entry.ID, &before); err != nil {
				t.Fatal(err)
			}
			if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID,
				Before: database.TrackerState{Exists: true, Status: "watching", Progress: 6, Score: &before},
				After:  database.TrackerState{Exists: true, Status: "watching", Progress: 6, Score: &after}}); err != nil {
				t.Fatal(err)
			}
			if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
			current, writes, requests := after, 0, 0
			if scenario == "remote changed" {
				current = 9
			}
			if scenario == "local changed" {
				if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 9); err != nil {
					t.Fatal(err)
				}
			}
			srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/my_list_status") {
					writes++
					if err := req.ParseForm(); err != nil || len(req.PostForm) != 1 || req.PostForm.Get("score") != fmt.Sprint(int(before)) {
						t.Fatalf("undo must change only score: %v, %v", req.PostForm, err)
					}
					current = before
					return watchlistResponse(req, fmt.Sprintf(`{"status":"completed","num_episodes_watched":12,"score":%d}`, int(current))), nil
				}
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected rating undo request: %s %s", req.Method, req.URL)
				}
				return watchlistResponse(req, fmt.Sprintf(`{"id":123,"my_list_status":{"status":"completed","num_episodes_watched":12,"score":%d}}`, int(current))), nil
			})})
			recorder := httptest.NewRecorder()
			srv.ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
			wantStatus := http.StatusOK
			if strings.HasSuffix(scenario, "changed") {
				wantStatus = http.StatusConflict
			}
			if recorder.Code != wantStatus {
				t.Fatalf("undo returned %d: %s", recorder.Code, recorder.Body.String())
			}
			if writes != map[bool]int{true: 1, false: 0}[wantStatus == http.StatusOK] || scenario == "local changed" && requests != 0 {
				t.Fatalf("unexpected writes=%d requests=%d", writes, requests)
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored.Status != "COMPLETED" || stored.Progress != 12 {
				t.Fatalf("undo changed later playback: %+v, %v", stored, err)
			}
			if wantStatus == http.StatusOK && (before == 0 && stored.Score != nil || before > 0 && (stored.Score == nil || *stored.Score != before)) {
				t.Fatalf("local score was not restored: %+v", stored.Score)
			}
		})
	}
}
