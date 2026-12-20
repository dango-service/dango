package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestSourceRatingAdoptionKeepsOriginalUndoAndAvoidsTrackerDuplicates(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			configureReaderTestTracker(t, db, user.ID, "anilist", true, false)
			if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
				t.Fatal(err)
			}
			aniID, malID := 10, 20
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Imported before playback", AniListID: &aniID, MALID: &malID}
			conn := &model.MediaConnection{ID: "connection", UserID: user.ID, ServerType: provider}
			rules := &model.SyncRules{UserRating: true}
			queued, err := s.syncServerRating(ctx, conn, "series", entry, 8, false, rules, []string{"anilist"})
			if err != nil || len(queued) != 1 || queued[0] != "anilist" {
				t.Fatalf("initial source rating: queued=%v err=%v", queued, err)
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 1 {
				t.Fatalf("initial events=%+v err=%v", events, err)
			}
			original := events[0]
			var originalLibrary string
			if err := db.SQLDB().QueryRowContext(ctx, `SELECT library_entry_id FROM sync_rating_changes WHERE event_id=?`, original.ID).Scan(&originalLibrary); err != nil || originalLibrary != "" {
				t.Fatalf("the import unexpectedly had a local row: %q %v", originalLibrary, err)
			}
			// The first tracker applied the import while playback had not created
			// Dango's library row yet. Its real remote before-score was unrated.
			before, after := 0.0, 8.0
			if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: original.ID, TargetMediaID: original.TargetMediaID,
				Before: database.TrackerState{Exists: true, Status: "CURRENT", Progress: 6, Score: &before},
				After:  database.TrackerState{Exists: true, Status: "CURRENT", Progress: 6, Score: &after}}); err != nil {
				t.Fatal(err)
			}
			if err := s.outboxRepo.MarkCompleted(ctx, original.ID); err != nil {
				t.Fatal(err)
			}
			entry.Status, entry.Progress = "CURRENT", 6
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			queued, err = s.syncServerRating(ctx, conn, "series", entry, 8, false, rules, []string{"anilist"})
			if err != nil || len(queued) != 0 {
				t.Fatalf("unchanged import must adopt without requeueing: %v %v", queued, err)
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			owner, ownerErr := db.LibraryRatingSource(ctx, user.ID, entry.ID)
			if err != nil || stored.Score == nil || *stored.Score != 8 || ownerErr != nil || owner != provider {
				t.Fatalf("source score was not adopted: %+v owner=%q errors=%v/%v", stored, owner, err, ownerErr)
			}
			var attached, group, previousSource, afterSource string
			var beforeLocal sql.NullFloat64
			if err := db.SQLDB().QueryRowContext(ctx, `SELECT c.library_entry_id,c.correction_group_id,c.before_score,s.before_source,s.after_source
				FROM sync_rating_changes c JOIN sync_rating_sources s ON s.event_id=c.event_id WHERE c.event_id=?`, original.ID).
				Scan(&attached, &group, &beforeLocal, &previousSource, &afterSource); err != nil || attached != entry.ID || group == "" || beforeLocal.Valid || previousSource != "" || afterSource != provider {
				t.Fatalf("original task was not attached with its unrated baseline: local=%q group=%q before=%+v source=%q/%q err=%v", attached, group, beforeLocal, previousSource, afterSource, err)
			}
			configureReaderTestTracker(t, db, user.ID, "myanimelist", true, false)
			if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
				t.Fatal(err)
			}
			events, err = db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 2 {
				t.Fatalf("adopted rating duplicated the original tracker: %+v %v", events, err)
			}
			var copyID string
			for _, event := range events {
				if event.Tracker == "myanimelist" {
					copyID = event.ID
					change, err := db.GetRatingChange(ctx, event.ID)
					if err != nil || change == nil || change.Score != 8 {
						t.Fatalf("new tracker received the wrong source score: %+v %v", change, err)
					}
				}
			}
			if copyID == "" {
				t.Fatal("the newly enabled tracker did not receive the adopted score")
			}
			auth, err := db.GetTrackerAuth(ctx, user.ID, "anilist")
			if err != nil {
				t.Fatal(err)
			}
			auth.AccessToken, err = crypto.Encrypt("adoption-undo-token", s.encKey)
			if err != nil {
				t.Fatalf("configure Undo token: %v", err)
			}
			if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
				t.Fatal(err)
			}
			current, writes := 80, 0
			s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				if strings.Contains(body.Query, "Viewer") {
					return watchlistResponse(req, `{"data":{"Viewer":{"id":1}}}`), nil
				}
				if strings.Contains(body.Query, "SaveMediaListEntry") {
					writes++
					if len(body.Variables) != 2 || body.Variables["scoreRaw"] != float64(0) {
						t.Errorf("Undo must clear only the original rating: %+v", body.Variables)
					}
					current = 0
					return watchlistResponse(req, `{"data":{"SaveMediaListEntry":{"id":1,"status":"CURRENT","progress":6,"score":0}}}`), nil
				}
				return watchlistResponse(req, fmt.Sprintf(`{"data":{"MediaList":{"id":1,"status":"CURRENT","progress":6,"score":%d}}}`, current)), nil
			})})
			response := httptest.NewRecorder()
			s.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/events/"+original.ID+"/undo", session, nil))
			if response.Code != http.StatusOK || writes != 1 {
				t.Fatalf("adopted original Undo=%d writes=%d: %s", response.Code, writes, response.Body.String())
			}
			stored, err = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			owner, ownerErr = db.LibraryRatingSource(ctx, user.ID, entry.ID)
			if err != nil || stored.Score != nil || ownerErr != nil || owner != "" {
				t.Fatalf("Undo did not restore the original unrated local state: %+v owner=%q err=%v/%v", stored, owner, err, ownerErr)
			}
			queued, err = s.syncServerRating(ctx, conn, "series", stored, 8, false, rules, []string{"anilist", "myanimelist"})
			if err != nil || len(queued) != 0 {
				t.Fatalf("an unchanged source resurrected the undone rating: %v %v", queued, err)
			}
			stored, err = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored.Score != nil {
				t.Fatalf("same-score pull rehydrated an undone import: %+v %v", stored, err)
			}
			if current, err := db.IsRatingChangeCurrent(ctx, copyID); err != nil || current {
				t.Fatalf("a pending tracker copy survived Undo of its canonical rating: current=%t err=%v", current, err)
			}
		})
	}
}

func TestSourceRatingAdoptionRejectsWrongIdentityAndUndoneLatestGroup(t *testing.T) {
	for _, scenario := range []string{"wrong catalog", "different item prefix", "latest undone"} {
		t.Run(scenario, func(t *testing.T) {
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			configureReaderTestTracker(t, db, user.ID, "anilist", true, false)
			aniID := 10
			unattached := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Same title is not identity", AniListID: &aniID}
			conn := &model.MediaConnection{ID: "connection", UserID: user.ID, ServerType: "plex"}
			rules := &model.SyncRules{UserRating: true}
			if queued, err := s.syncServerRating(ctx, conn, "series", unattached, 8, false, rules, []string{"anilist"}); err != nil || len(queued) != 1 {
				t.Fatalf("initial import=%v %v", queued, err)
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 1 {
				t.Fatalf("initial import missing: %+v %v", events, err)
			}
			if scenario == "latest undone" {
				latest := &model.OutboxItem{ID: "latest-undone", IdempotencyKey: "plex-rating:connection:series:latest", UserID: user.ID,
					Tracker: "anilist", MediaType: "rate_anime", MediaItemID: "anilist:10", TargetMediaID: "anilist:10"}
				if err := db.SaveRatingChange(ctx, latest.ID, 8, false); err != nil {
					t.Fatal(err)
				}
				if err := s.outboxRepo.Enqueue(ctx, latest); err != nil {
					t.Fatal(err)
				}
				if err := db.MarkEventUndone(ctx, latest.ID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "wrong catalog" {
				aniID = 11
			}
			local := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: unattached.Title, AniListID: &aniID, Status: "CURRENT", Progress: 6}
			if err := db.UpsertLibraryEntry(ctx, local); err != nil {
				t.Fatal(err)
			}
			prefix := "plex-rating:connection:series:"
			if scenario == "different item prefix" {
				prefix = "plex-rating:connection:series-extra:"
			}
			adopted, err := db.AdoptSourceRating(ctx, user.ID, local, prefix, 8, "plex")
			if err != nil || adopted {
				t.Fatalf("unsafe %s was adopted: %t %v", scenario, adopted, err)
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, local.ID)
			if err != nil || stored.Score != nil {
				t.Fatalf("unsafe adoption changed the local score: %+v %v", stored, err)
			}
		})
	}
}
