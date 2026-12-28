package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestEventsListAndDetailMetadataParity(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	watchedAt := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	items := []*model.OutboxItem{
		{
			ID:             "ev-video-trakt",
			IdempotencyKey: "api-video-v1:occ:parity-1",
			UserID:         user.ID,
			Tracker:        "trakt",
			MediaType:      "anime",
			VideoFormat:    "series",
			MediaItemID:    "tvdb:407520",
			TargetMediaID:  "trakt:188929",
			SeriesTitle:    "The Eminence in Shadow",
			Year:           2022,
			SeasonNumber:   1,
			EpisodeNumber:  8,
			Status:         "pending",
		},
		{
			ID:             "ev-rate",
			IdempotencyKey: "rate:parity-1",
			UserID:         user.ID,
			Tracker:        "anilist",
			MediaType:      "rate_anime",
			MediaItemID:    "anilist:130298",
			TargetMediaID:  "anilist:130298",
			SeriesTitle:    "The Eminence in Shadow",
			Status:         "pending",
		},
	}

	reqCtx := model.WithSyncRequestID(ctx, "req-parity-1")
	for _, it := range items {
		if err := s.outboxRepo.Enqueue(reqCtx, it); err != nil {
			t.Fatalf("enqueue %s: %v", it.ID, err)
		}
		if err := s.outboxRepo.MarkCompleted(ctx, it.ID); err != nil {
			t.Fatalf("complete %s: %v", it.ID, err)
		}
	}
	if err := s.db.SavePlaybackObservation(ctx, "ev-video-trakt", &model.PlaybackObservation{
		SourceKey: "api-video-v1:occ:parity-1",
		WatchedAt: &watchedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.SaveScrobbleTokenEvent(ctx, "ev-video-trakt", "tok-hash"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.SaveProgressChange(ctx, "ev-video-trakt", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.db.SaveRatingChange(ctx, "ev-rate", 9, false); err != nil {
		t.Fatal(err)
	}
	if err := s.db.SaveEventStates(ctx, "ev-video-trakt",
		database.TrackerState{Exists: true, Progress: 7},
		database.TrackerState{Exists: true, Progress: 8},
	); err != nil {
		t.Fatal(err)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=10", nil)
	listReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	listRec := httptest.NewRecorder()
	s.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/events => %d %s", listRec.Code, listRec.Body.String())
	}
	var listed []map[string]any
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]map[string]any, len(listed))
	for _, ev := range listed {
		byID[ev["id"].(string)] = ev
	}

	for _, id := range []string{"ev-video-trakt", "ev-rate"} {
		detailReq := httptest.NewRequest(http.MethodGet, "/api/v1/events/"+id, nil)
		detailReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		detailRec := httptest.NewRecorder()
		s.ServeHTTP(detailRec, detailReq)
		if detailRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/events/%s => %d %s", id, detailRec.Code, detailRec.Body.String())
		}
		var detail map[string]any
		if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		gotList := byID[id]
		if gotList == nil {
			t.Fatalf("event %s missing from list (body=%s)", id, listRec.Body.String())
		}
		for _, field := range []string{"request_id", "video_format", "server", "source_type", "previous_progress", "score", "progress_diff", "sync_before", "sync_after"} {
			if !reflect.DeepEqual(gotList[field], detail[field]) {
				t.Fatalf("event %s field %s mismatch: list=%v detail=%v", id, field, gotList[field], detail[field])
			}
		}
		if gotList["request_id"] != "req-parity-1" {
			t.Fatalf("event %s missing request_id: %v", id, gotList["request_id"])
		}
	}
	if byID["ev-video-trakt"]["video_format"] != "series" || byID["ev-video-trakt"]["server"] != "Scrobble API" {
		t.Fatalf("unexpected video metadata: %+v", byID["ev-video-trakt"])
	}
	if byID["ev-rate"]["score"] != float64(9) {
		t.Fatalf("unexpected rating metadata: %+v", byID["ev-rate"])
	}
}
