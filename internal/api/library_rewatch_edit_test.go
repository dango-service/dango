package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestLibraryRewatchEditsPreserveStatusAndKeepRatingsIndependent(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantType string
		progress             int
	}{
		{"rating only", `{"score":8.5}`, "rate_anime", 1},
		{"progress", `{"progress":2,"status":"REPEATING"}`, "edit_anime", 2},
		{"resubmit", `{"progress":1,"status":"REPEATING"}`, "edit_anime", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			aniID, score := 10, 7.0
			entry := &model.LibraryEntry{UserID: user.ID, Title: "Active rewatch", MediaType: "anime", Status: "REPEATING", Progress: 1, Score: &score, AniListID: &aniID}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			configureReaderTestTracker(t, db, user.ID, "anilist", true, true)
			res := httptest.NewRecorder()
			s.ServeHTTP(res, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(tc.body)))
			if res.Code != http.StatusOK {
				t.Fatalf("edit returned %d: %s", res.Code, res.Body.String())
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored == nil || stored.Status != "REPEATING" || stored.Progress != tc.progress {
				t.Fatalf("edit lost the active rewatch: %+v %v", stored, err)
			}
			if tc.wantType == "rate_anime" && (stored.Score == nil || *stored.Score != 8.5) {
				t.Fatalf("rating was not saved: %+v", stored)
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 1 || events[0].MediaType != tc.wantType {
				t.Fatalf("edit queued the wrong operation: %+v %v", events, err)
			}
		})
	}
}
