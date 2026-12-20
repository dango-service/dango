package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

func TestLibraryProgressResubmitQueuesFreshCorrections(t *testing.T) {
	for _, mediaType := range []string{"anime", "manga"} {
		t.Run(mediaType, func(t *testing.T) {
			server, db, user, token := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			aniID, malID := 186541, 60948
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: mediaType, Title: "Space Mercenary", Progress: 7,
				Status: "CURRENT", AniListID: &aniID, MALID: &malID}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			for _, tracker := range []string{"anilist", "myanimelist", "simkl"} {
				configureReaderTestTracker(t, db, user.ID, tracker, true, true)
			}
			wantJobs := 3
			wantType := "edit_anime"
			if mediaType == "manga" {
				wantJobs, wantType = 2, "edit_manga"
			}
			for attempt := 0; attempt < 2; attempt++ {
				req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID,
					bytes.NewBufferString(`{"progress":6,"status":"CURRENT"}`))
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
				response := httptest.NewRecorder()
				server.ServeHTTP(response, req)
				if response.Code != http.StatusOK {
					t.Fatalf("save %d returned %d: %s", attempt, response.Code, response.Body.String())
				}
				var body struct {
					Changed bool     `json:"changed"`
					Queued  []string `json:"queued_trackers"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Changed != (attempt == 0) || len(body.Queued) != wantJobs {
					t.Fatalf("save %d response=%+v; want changed=%t and %d jobs", attempt, body, attempt == 0, wantJobs)
				}
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 2*wantJobs {
				t.Fatalf("correction events=%+v, err=%v", events, err)
			}
			groups := map[string]int{}
			keys := map[string]bool{}
			beforeCounts := map[int]int{}
			targets := map[string]string{"anilist": "anilist:186541", "myanimelist": "mal:60948", "simkl": "unmapped"}
			for _, event := range events {
				if event.MediaType != wantType || event.MediaItemID != "anilist:186541" || event.EpisodeNumber != 6 || event.Status != "pending" || !strings.HasPrefix(event.IdempotencyKey, "library-edit:") {
					t.Fatalf("invalid correction event: %+v", event)
				}
				if target, ok := targets[event.Tracker]; !ok || target != event.TargetMediaID || (mediaType == "manga" && event.Tracker == "simkl") {
					t.Fatalf("wrong correction destination: %+v", event)
				}
				if keys[event.IdempotencyKey] {
					t.Fatalf("resubmit reused idempotency key %q", event.IdempotencyKey)
				}
				keys[event.IdempotencyKey] = true
				var groupID, libraryID, desiredStatus string
				var beforeProgress int
				if err := db.SQLDB().QueryRowContext(ctx, `SELECT correction_group_id, library_entry_id, desired_status, before_progress
					FROM sync_manual_corrections WHERE event_id = ?`, event.ID).Scan(&groupID, &libraryID, &desiredStatus, &beforeProgress); err != nil {
					t.Fatal(err)
				}
				if libraryID != entry.ID || desiredStatus != "CURRENT" {
					t.Fatalf("wrong correction metadata for %+v", event)
				}
				groups[groupID]++
				beforeCounts[beforeProgress]++
			}
			if len(groups) != 2 || beforeCounts[7] != wantJobs || beforeCounts[6] != wantJobs {
				t.Fatalf("resubmit metadata groups=%v, previous progress=%v", groups, beforeCounts)
			}
			for group, count := range groups {
				if count != wantJobs {
					t.Fatalf("group %s has %d jobs; want %d", group, count, wantJobs)
				}
			}
			// A status-only request with no actual change remains a no-op.
			req := httptest.NewRequest(http.MethodPut, "/api/v1/library/"+entry.ID, bytes.NewBufferString(`{"status":"CURRENT"}`))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			if response.Code != http.StatusOK {
				t.Fatalf("unchanged status returned %d: %s", response.Code, response.Body.String())
			}
			after, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(after) != len(events) {
				t.Fatalf("unchanged status queued more jobs: %+v, err=%v", after, err)
			}
		})
	}
}
