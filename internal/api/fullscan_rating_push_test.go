package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestFullScanPushesLocalRatingToTrackers(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	plexWatchlistFixture(t, s, user)

	// Configure trackers
	for _, name := range []string{"anilist", "myanimelist"} {
		auth, _ := db.GetTrackerAuth(ctx, user.ID, name)
		auth.SyncAnime = true
		auth.IsEnabled = true
		if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
		t.Fatal(err)
	}

	aniID, malID := 101, 202
	score := 8.5
	entry := &model.LibraryEntry{
		UserID:    user.ID,
		Title:     "Rated Anime",
		MediaType: "anime",
		Status:    "COMPLETED",
		AniListID: &aniID,
		MALID:     &malID,
		Score:     &score,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}

	if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
		t.Fatalf("pushDangoRatingsToTrackers failed: %v", err)
	}

	events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 2 {
		t.Fatalf("expected at least 2 rating events, got %d: %+v", len(events), events)
	}

	for _, event := range events {
		if event.MediaType != "rate_anime" {
			t.Errorf("expected MediaType rate_anime, got %s", event.MediaType)
		}
		change, err := db.GetRatingChange(ctx, event.ID)
		if err != nil {
			t.Fatalf("failed to get rating change: %v", err)
		}
		if change == nil || change.Score != 8.5 {
			t.Errorf("expected rating score 8.5, got %+v", change)
		}
	}
}

func TestFullScanSkipsRatingWhenScoreIsNil(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	plexWatchlistFixture(t, s, user)

	auth, _ := db.GetTrackerAuth(ctx, user.ID, "anilist")
	auth.SyncAnime = true
	auth.IsEnabled = true
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatal(err)
	}

	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
		t.Fatal(err)
	}

	aniID := 303
	entry := &model.LibraryEntry{
		UserID:    user.ID,
		Title:     "Unrated Anime",
		MediaType: "anime",
		Status:    "COMPLETED",
		AniListID: &aniID,
		Score:     nil, // unrated
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}

	if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
		t.Fatalf("pushDangoRatingsToTrackers failed: %v", err)
	}

	events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 events for unrated entry, got %d", len(events))
	}
}

func TestFullScanPushesDangoRatingWhenSourceRatingImportDisabled(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	plexWatchlistFixture(t, s, user)

	auth, _ := db.GetTrackerAuth(ctx, user.ID, "anilist")
	auth.SyncAnime = true
	auth.IsEnabled = true
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatal(err)
	}

	// UserRating controls importing Plex/Jellyfin scores, while local manual
	// scores still propagate to tracker destinations.
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false}); err != nil {
		t.Fatal(err)
	}

	aniID := 404
	score := 9.0
	entry := &model.LibraryEntry{
		UserID:    user.ID,
		Title:     "Anime with score but disabled rule",
		MediaType: "anime",
		Status:    "COMPLETED",
		AniListID: &aniID,
		Score:     &score,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}

	if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
		t.Fatalf("pushDangoRatingsToTrackers failed: %v", err)
	}

	events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("the manual Dango score must propagate when source import is disabled")
	}
	for _, event := range events {
		change, err := db.GetRatingChange(ctx, event.ID)
		if err != nil || change == nil || change.Score != score || event.MediaType != "rate_anime" {
			t.Fatalf("wrong Dango rating task: %+v change=%+v err=%v", event, change, err)
		}
	}
}

func TestFullScanPushesRatingViaJellyfinFullScan(t *testing.T) {
	s, db, user, sessionToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	plexWatchlistFixture(t, s, user)

	auth, _ := db.GetTrackerAuth(ctx, user.ID, "anilist")
	auth.SyncAnime = true
	auth.IsEnabled = true
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatal(err)
	}

	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
		t.Fatal(err)
	}

	aniID := 505
	score := 7.5
	entry := &model.LibraryEntry{
		UserID:    user.ID,
		Title:     "Jellyfin Scan Anime",
		MediaType: "anime",
		Status:    "COMPLETED",
		AniListID: &aniID,
		Score:     &score,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}

	jfServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Empty library for playback scan
		_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
	}))
	defer jfServer.Close()

	token, _ := crypto.Encrypt("test-jf-token", s.encKey)
	conn := &model.MediaConnection{
		ID:             "jf-conn-1",
		UserID:         user.ID,
		ServerType:     "jellyfin",
		ServerURL:      jfServer.URL,
		ServerToken:    token,
		RemoteUserID:   "jf-remote-user",
		RemoteUsername: "jfuser",
		IsActive:       true,
		AllowedLibs:    `["anime"]`,
	}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}

	// Trigger full scan with source=jellyfin
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/full-scan?source=jellyfin", nil)
	req.Header.Set("Authorization", "Bearer "+sessionToken)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("full scan failed: code %d, body: %s", w.Code, w.Body.String())
	}

	// Verify ratings were pushed during full scan
	events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.MediaType == "rate_anime" {
			found = true
			change, _ := db.GetRatingChange(ctx, event.ID)
			if change == nil || change.Score != 7.5 {
				t.Errorf("expected score 7.5, got %+v", change)
			}
		}
	}
	if !found {
		t.Fatalf("expected rating event from full scan push, found none in %+v", events)
	}
}

func TestPlaybackSyncPushesRatingToNewlyAddedTracker(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	plexWatchlistFixture(t, s, user)

	// Step 1: Initial state - user has anime with score 9.0 in Dango,
	// and AniList already has the rating recorded.
	aniID, malID := 606, 707
	score := 9.0
	entry := &model.LibraryEntry{
		UserID:    user.ID,
		Title:     "Rated Show",
		MediaType: "anime",
		Status:    "CURRENT",
		Progress:  4,
		AniListID: &aniID,
		MALID:     &malID,
		Score:     &score,
	}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}

	// Record that AniList already has the rating in timeline
	anilistEventID := "al-rating-event-1"
	if err := db.SaveRatingChange(ctx, anilistEventID, score, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryRatingEdit(ctx, anilistEventID, "grp-1", entry.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_timeline
		(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, episode_number, status)
		VALUES (?, ?, ?, 'anilist', 'rate_anime', 'anilist:606', 'anilist:606', 'Rated Show', 0, 'completed')`,
		anilistEventID, anilistEventID, user.ID); err != nil {
		t.Fatal(err)
	}

	// Step 2: User adds MAL tracker
	malAuth, _ := db.GetTrackerAuth(ctx, user.ID, "myanimelist")
	malAuth.SyncAnime = true
	malAuth.IsEnabled = true
	if err := db.UpsertTrackerAuth(ctx, malAuth); err != nil {
		t.Fatal(err)
	}

	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
		t.Fatal(err)
	}

	// Step 3: User watches Episode 5, and playback triggers pushEntryRatingToMissingTrackers
	entry.Progress = 5
	if err := s.pushEntryRatingToMissingTrackers(ctx, user.ID, entry); err != nil {
		t.Fatalf("pushEntryRatingToMissingTrackers failed: %v", err)
	}

	// Step 4: Verify that MAL received a rating task, but AniList was NOT duplicated
	events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}

	malRated := false
	for _, event := range events {
		if strings.HasPrefix(event.IdempotencyKey, "dango-playback-rating:") {
			if event.Tracker == "myanimelist" {
				malRated = true
				change, _ := db.GetRatingChange(ctx, event.ID)
				if change == nil || change.Score != 9.0 {
					t.Errorf("expected MAL score 9.0, got %+v", change)
				}
			}
			if event.Tracker == "anilist" {
				t.Errorf("AniList already had the rating and should NOT have been re-enqueued")
			}
		}
	}
	if !malRated {
		t.Fatalf("expected MAL to receive rating task, found none in %+v", events)
	}
}
