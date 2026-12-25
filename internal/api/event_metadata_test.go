package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

func TestReadingEventTitleUsesCatalogIdentity(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	malID := 129988
	for _, entry := range []*model.LibraryEntry{
		{UserID: user.ID, MediaType: "novel", Title: "I", OriginalTitle: "Complete novel title", MALID: &malID},
		{UserID: user.ID, MediaType: "anime", Title: "Unrelated anime", OriginalTitle: "Anime catalog", MALID: &malID},
	} {
		if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	other := &model.User{ID: uuid.NewString(), Username: "other-reader"}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	if title := s.readingCatalogTitle(ctx, other.ID, "mal:129988", "novel"); title != "" {
		t.Fatalf("another user's title leaked: %q", title)
	}
	for _, id := range []string{"mal:999999", "mal:bad", "tvdb:129988", "129988"} {
		if title := s.readingCatalogTitle(ctx, user.ID, id, "novel"); title != "" {
			t.Fatalf("unexpected metadata for %q: %q", id, title)
		}
	}
	item := &model.OutboxItem{
		ID: uuid.NewString(), IdempotencyKey: uuid.NewString(), UserID: user.ID,
		Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:129988",
		SeriesTitle: "I", EpisodeNumber: 1, SeasonNumber: 1, MaxRetries: 5,
	}
	if err := s.outboxRepo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/events", "/api/v1/events/" + item.ID} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		var event map[string]any
		if path == "/api/v1/events" {
			var events []map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &events); err != nil || len(events) != 1 {
				t.Fatalf("unexpected events: %s (%v)", rr.Body.String(), err)
			}
			event = events[0]
		} else if err := json.Unmarshal(rr.Body.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event["media_title"] != "Complete novel title" || event["series_title"] != "I" {
			t.Fatalf("catalog display title must preserve the recorded event: %+v", event)
		}
		if event["source_type"] != "reading_api" || event["payload_kind"] != "event_summary" {
			t.Fatalf("reading summary incorrectly attributed: %+v", event)
		}
	}
}

func TestEventSourceUsesRecordedOrigin(t *testing.T) {
	s, db, _, _ := setupTestServer(t)
	defer db.Close()
	for _, tc := range []struct{ key, idempotency, mediaType, source string }{
		{"plex:connection:episode", "", "anime", "plex_webhook"},
		{"jellyfin:connection:episode", "", "show", "jellyfin_webhook"},
		{"silo:connection:episode", "", "show", "silo"},
		{"", model.DirectVideoKeyPrefix + "k1", "anime", "scrobble_api"},
		{model.DirectVideoOccurrencePrefix + "occ1", "", "show", "scrobble_api"},
		{"", "", "novel", "reading_api"},
		{"", "", "anime", "unknown"},
		{"", "", "edit_manga", "dango_library"},
		{"", "", "plan_manga", "dango_watchlist"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			id := uuid.NewString()
			if tc.key != "" {
				if err := db.SavePlaybackObservation(context.Background(), id, &model.PlaybackObservation{SourceKey: tc.key}); err != nil {
					t.Fatal(err)
				}
			}
			event := formatEventItem(model.OutboxItem{ID: id, IdempotencyKey: tc.idempotency, MediaType: tc.mediaType})
			s.attachPreviousProgress(context.Background(), id, event)
			if event["source_type"] != tc.source {
				t.Fatalf("source = %v, want %s", event["source_type"], tc.source)
			}
		})
	}
}
