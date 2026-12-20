package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

func TestNovelCatalogPreferencesPersistAndLoad(t *testing.T) {
	s, db, user, token := setupTestServer(t)
	defer db.Close()
	post := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"novel_catalog_lookup":false,"novel_skip_missing_review":true}`))
	post.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, post)
	if response.Code != http.StatusOK {
		t.Fatalf("save HTTP %d: %s", response.Code, response.Body.String())
	}
	get := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/sync-options", nil)
	get.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	response = httptest.NewRecorder()
	s.ServeHTTP(response, get)
	if response.Code != http.StatusOK {
		t.Fatalf("load HTTP %d: %s", response.Code, response.Body.String())
	}
	var options map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	if options["novel_catalog_lookup"] != false || options["novel_skip_missing_review"] != true {
		t.Fatalf("preferences were not saved: %+v", options)
	}
	if err := db.CreateReview(context.Background(), &model.ReviewItem{UserID: user.ID, SeriesTitle: "Unlisted Manhwa", SourceProvider: "anilist", SourceID: "218581", SourceScope: `{"media_type":"manhwa"}`, Season: 1, Episode: 27, TargetProvider: "mal"}); err != nil {
		t.Fatal(err)
	}
	reviewRequest := httptest.NewRequest(http.MethodGet, "/api/v1/review", nil)
	reviewRequest.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	reviewResponse := httptest.NewRecorder()
	s.ServeHTTP(reviewResponse, reviewRequest)
	if reviewResponse.Code != http.StatusOK || strings.TrimSpace(reviewResponse.Body.String()) != "[]" {
		t.Fatalf("unlisted novel still visible in Review Queue: HTTP %d %s", reviewResponse.Code, reviewResponse.Body.String())
	}
	if _, err := db.SQLDB().ExecContext(context.Background(), `INSERT INTO sync_outbox
		(id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title,
		 season_number, episode_number, status)
		VALUES ('novel-review-event', 'chapter-27', ?, 'myanimelist', 'manhwa', 'anilist:218581', 'Unlisted Manhwa', 1, 27, 'review')`, user.ID); err != nil {
		t.Fatal(err)
	}
	timelineRequest := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	timelineRequest.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	timelineResponse := httptest.NewRecorder()
	s.ServeHTTP(timelineResponse, timelineRequest)
	if timelineResponse.Code != http.StatusOK || strings.Contains(timelineResponse.Body.String(), "Unlisted Manhwa") {
		t.Fatalf("unlisted novel still visible in Needs Review timeline: HTTP %d %s", timelineResponse.Code, timelineResponse.Body.String())
	}
	rules, err := db.GetSyncRules(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules.NovelSkipMissingReview = false
	if err := db.SaveSyncRules(context.Background(), user.ID, rules); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(context.Background(), `INSERT INTO sync_outbox
		(id, idempotency_key, user_id, tracker, media_type, media_item_id, series_title,
		 season_number, episode_number, status)
		VALUES ('novel-review-event-28', 'chapter-28', ?, 'myanimelist', 'manhwa', 'anilist:218581', 'Unlisted Manhwa', 1, 28, 'review')`, user.ID); err != nil {
		t.Fatal(err)
	}
	timelineResponse = httptest.NewRecorder()
	s.ServeHTTP(timelineResponse, timelineRequest)
	if timelineResponse.Code != http.StatusOK || strings.Count(timelineResponse.Body.String(), `"series_title":"Unlisted Manhwa"`) != 1 {
		t.Fatalf("novel appears once per chapter instead of once per work: HTTP %d %s", timelineResponse.Code, timelineResponse.Body.String())
	}
}

func TestAdultPrivacySettingsPersistIndependently(t *testing.T) {
	s, db, user, token := setupTestServer(t)
	defer db.Close()
	post := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(`{"private_adult_anime":true,"private_adult_reading":false}`))
	post.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	response := httptest.NewRecorder()
	s.ServeHTTP(response, post)
	if response.Code != http.StatusOK {
		t.Fatalf("save: %d %s", response.Code, response.Body.String())
	}
	rules, err := db.GetSyncRules(context.Background(), user.ID)
	if err != nil || !rules.PrivateAdultAnime || rules.PrivateAdultReading {
		t.Fatalf("saved rules: %+v %v", rules, err)
	}
	get := httptest.NewRequest(http.MethodGet, "/api/v1/integrations/sync-options", nil)
	get.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	response = httptest.NewRecorder()
	s.ServeHTTP(response, get)
	var options map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	if options["private_adult_anime"] != true || options["private_adult_reading"] != false {
		t.Fatalf("loaded options: %+v", options)
	}
}

func TestLegacyMissingReadingLinkFollowsCurrentReviewPreference(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	scope := `{"media_type":"novel","source_media_item_id":"mal:162032","idempotency_key":"old","manual_match":true,"identity_mismatch":"AniList has no reading entry linked to the supplied MAL ID 162032; title substitution is not allowed"}`
	if err := db.CreateReview(ctx, &model.ReviewItem{UserID: user.ID, SourceProvider: "mal", SourceID: "162032", TargetProvider: "anilist", SeriesTitle: "Legacy novel", Episode: 170, SourceScope: scope}); err != nil {
		t.Fatal(err)
	}
	if err := s.outboxRepo.Enqueue(ctx, &model.OutboxItem{ID: "old-event", IdempotencyKey: "old", UserID: user.ID, MediaType: "novel", MediaItemID: "mal:162032", Tracker: "anilist", Status: "review", SeriesTitle: "Legacy novel", EpisodeNumber: 170}); err != nil {
		t.Fatal(err)
	}
	rules, err := db.GetSyncRules(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, skip := range []bool{true, false} {
		rules.NovelSkipMissingReview = skip
		if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/v1/review", "/api/v1/events"} {
			res := httptest.NewRecorder()
			s.ServeHTTP(res, authenticatedRequest(http.MethodGet, path, session, nil))
			if res.Code != 200 || strings.Contains(res.Body.String(), "Legacy novel") == skip {
				t.Fatalf("%s skip=%t: %d %s", path, skip, res.Code, res.Body.String())
			}
		}
	}
}
