package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestCanonicalRatingRejectsOlderTaskWhenManualEditQueuesNothing(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	aniID := 10
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Canonical rating", Status: "CURRENT", Progress: 1, AniListID: &aniID}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 3, "plex"); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "old-plex-rating", IdempotencyKey: "plex-rating:conn:item:old", UserID: user.ID, Tracker: "anilist", MediaType: "rate_anime", MediaItemID: "anilist:10", TargetMediaID: "anilist:10"}
	if err := db.SaveRatingChange(ctx, item.ID, 3, false); err != nil {
		t.Fatal(err)
	}
	before := 3.0
	if err := db.SaveLibraryRatingEdit(ctx, item.ID, "old-group", entry.ID, &before); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	// With no active tracker, the manual edit cannot create a newer task.
	response := httptest.NewRecorder()
	s.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"score":10}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("manual edit %d: %s", response.Code, response.Body.String())
	}
	if current, err := db.IsRatingChangeCurrent(ctx, item.ID); err != nil || current {
		t.Fatalf("Plex3 survived a manual10 edit without a new task: current=%t err=%v", current, err)
	}
}

func TestConcurrentFullScansDeduplicateCanonicalRatingsAndManualClearWins(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	plexWatchlistFixture(t, s, user)
	entry := serverRatedAnime(t, s, user.ID, "CURRENT")
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 10); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var group sync.WaitGroup
	for index := 0; index < 8; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
				t.Errorf("full scan: %v", err)
			}
		}()
	}
	close(start)
	group.Wait()
	events, err := db.GetOutboxEvents(ctx, user.ID, 100, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("no canonical tasks queued: %+v %v", events, err)
	}
	seen := map[string]bool{}
	for _, event := range events {
		if seen[event.Tracker] {
			t.Fatalf("concurrent full scans duplicated tracker %s", event.Tracker)
		}
		seen[event.Tracker] = true
		change, err := db.GetRatingChange(ctx, event.ID)
		if err != nil || change == nil || change.Score != 10 {
			t.Fatalf("wrong canonical score: %+v %v", change, err)
		}
		if current, err := db.IsRatingChangeCurrent(ctx, event.ID); err != nil || !current {
			t.Fatalf("same-score task for another tracker superseded %s: %t %v", event.Tracker, current, err)
		}
	}
	clear := httptest.NewRecorder()
	s.ServeHTTP(clear, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"score":0}`)))
	if clear.Code != http.StatusOK {
		t.Fatalf("manual clear: %d %s", clear.Code, clear.Body.String())
	}
	stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "source", UserID: user.ID, ServerType: "plex"}
	queued, err := s.syncServerRating(ctx, conn, "show", stored, 3, true, &model.SyncRules{UserRating: true}, []string{"anilist", "myanimelist", "simkl"})
	if err != nil || len(queued) != 0 {
		t.Fatalf("Plex replaced a manual clear: queued=%v err=%v", queued, err)
	}
	stored, err = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	owner, ownerErr := db.LibraryRatingSource(ctx, user.ID, entry.ID)
	if err != nil || ownerErr != nil || stored.Score != nil || owner != "dango" || stored.Status != "CURRENT" || stored.Progress != 6 {
		t.Fatalf("manual clear or playback changed: %+v owner=%q err=%v/%v", stored, owner, err, ownerErr)
	}
}
