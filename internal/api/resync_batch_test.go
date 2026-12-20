package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestResyncRetainsDirectVideoOccurrenceAndFormat(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secret, err := crypto.Encrypt("fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "resync-trakt", UserID: user.ID, Tracker: "trakt", AccessToken: secret, ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	response := siloCall(s, session, "POST", "/api/v1/scrobble", map[string]any{"title": "Film", "media_type": "anime", "video_format": "movie", "episode": 1, "occurrence_id": "session-one", "identifiers": map[string]any{"tmdb_id": 123}, "trackers": []string{"trakt"}})
	if response.Code != http.StatusAccepted {
		t.Fatalf("scrobble %d %s", response.Code, response.Body.String())
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("events=%+v err=%v", items, err)
	}
	original := items[0]
	originalObs, err := db.GetPlaybackObservation(ctx, original.ID)
	if err != nil || originalObs == nil {
		t.Fatalf("observation=%+v err=%v", originalObs, err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	result := httptest.NewRecorder()
	s.ServeHTTP(result, authenticatedRequest(http.MethodPost, "/api/v1/events/"+original.ID+"/resync", session, nil))
	var body struct {
		EventID string `json:"event_id"`
	}
	if result.Code != http.StatusAccepted || json.Unmarshal(result.Body.Bytes(), &body) != nil {
		t.Fatalf("resync %d %s", result.Code, result.Body.String())
	}
	format, err := db.GetVideoFormat(ctx, body.EventID)
	if err != nil || format != "movie" {
		t.Fatalf("format=%q err=%v", format, err)
	}
	obs, err := db.GetPlaybackObservation(ctx, body.EventID)
	if err != nil || obs == nil || obs.SourceKey != originalObs.SourceKey || obs.WatchedAt == nil || !obs.WatchedAt.Equal(*originalObs.WatchedAt) {
		t.Fatalf("observation=%+v original=%+v err=%v", obs, originalObs, err)
	}
}

func TestResyncRetainsHistoryBatchAndCompensatesSuppression(t *testing.T) {
	s, db, user, token := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 18, 20, 0, 0, 0, time.UTC)
	item := &model.OutboxItem{
		ID:             "audit-batch-1",
		IdempotencyKey: "history-batch:audit-1",
		UserID:         user.ID,
		Tracker:        "trakt",
		MediaType:      "show",
		MediaItemID:    "tvdb:123",
		TargetMediaID:  "trakt:1234",
		SeriesTitle:    "Audit show",
		SeasonNumber:   2,
		EpisodeNumber:  3,
	}

	for _, err := range []error{
		db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{
			{Season: 2, Number: 1}, // unknown date
			{Season: 2, Number: 3, WatchedAt: &at},
		}),
		db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{
			SourceKey:  "plex:audit-batch-1",
			WatchedAt:  &at,
			Historical: true,
		}),
		s.outboxRepo.Enqueue(ctx, item),
		s.outboxRepo.MarkCompleted(ctx, item.ID),
		db.MarkEventUndone(ctx, item.ID),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	// 1. Resync succeeds, creates new event, retains exact batch payload
	response := httptest.NewRecorder()
	s.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/resync", token, nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("resync returned %d: %s", response.Code, response.Body.String())
	}
	var result struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}

	batch, err := db.GetHistoryBatch(ctx, result.EventID)
	if err != nil {
		t.Fatal(err)
	}
	originalBatch, err := db.GetHistoryBatch(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(batch, originalBatch) || len(batch) != 2 {
		t.Fatalf("resync lost original batch: original=%+v new=%+v", originalBatch, batch)
	}

	// 2. Mark the new event completed, then undone, and resync a second time
	if err := s.outboxRepo.MarkCompleted(ctx, result.EventID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, result.EventID); err != nil {
		t.Fatal(err)
	}
	response2 := httptest.NewRecorder()
	s.ServeHTTP(response2, authenticatedRequest(http.MethodPost, "/api/v1/events/"+result.EventID+"/resync", token, nil))
	if response2.Code != http.StatusAccepted {
		t.Fatalf("second resync returned %d: %s", response2.Code, response2.Body.String())
	}
	var result2 struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(response2.Body.Bytes(), &result2); err != nil {
		t.Fatal(err)
	}
	batch2, err := db.GetHistoryBatch(ctx, result2.EventID)
	if err != nil || !reflect.DeepEqual(batch2, originalBatch) {
		t.Fatalf("second resync lost batch: %+v (err: %v)", batch2, err)
	}
}
