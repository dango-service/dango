package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/auth"
)

func TestUnclearOrIDLessScrobbleRejected(t *testing.T) {
	for _, tc := range []struct {
		path       string
		payload    string
		wantReason string
	}{
		{"/api/v1/scrobble/reading", `{"title":"Lord of Mysteries","chapter":162,"volume":8,"identifiers":{"mal_id":162032}}`, "missing_media_type"},
		{"/api/v1/webhook/reading", `{"title":"Lord of Mysteries","chapter":162}`, "missing_media_type"},
		{"/api/v1/scrobble", `{"title":"Lord of Mysteries","chapter":162}`, "missing_media_type"},
		{"/api/v1/scrobble", `{"title":"Untyped show","episode":12}`, "missing_media_type"},
		{"/api/v1/scrobble", `{"title":"Unknown reading format","media_type":"reading","chapter":12}`, "missing_media_type"},
		{"/api/v1/scrobble", `{"title":"Unknown chapter format","type":"chapter","chapter":12}`, "missing_media_type"},
		{"/api/v1/scrobble", `{"title":"Unknown video format","type":"video","episode":12}`, "missing_media_type"},
		{"/api/v1/scrobble", `{"title":"Name only no progress or ids"}`, ""},
		{"/api/v1/scrobble", `{"title":"Anime without any ID","media_type":"anime","episode":1}`, "missing_identifiers"},
		{"/api/v1/scrobble", `{"title":"Series without any ID","media_type":"show","season":1,"episode":1,"identifiers":{}}`, "missing_identifiers"},
		{"/api/v1/scrobble", `{"title":"Movie without any ID","media_type":"movie","episode":1,"identifiers":{"tmdb_id":0}}`, "missing_identifiers"},
		{"/api/v1/webhook/reading", `{"title":"Manga without any ID","media_type":"manga","chapter":10}`, "missing_identifiers"},
		{"/api/v1/scrobble/reading", `{"title":"Novel with wrong namespace only","media_type":"novel","chapter":5,"identifiers":{"tvdb_id":999}}`, "missing_identifiers"},
	} {
		t.Run(tc.path+tc.payload, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			configureReaderTestTracker(t, db, user.ID, "myanimelist", true, true)
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.payload))
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
			response := httptest.NewRecorder()
			s.ServeHTTP(response, req)
			var result struct{ Status, Reason, Error string }
			_ = json.Unmarshal(response.Body.Bytes(), &result)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("unclear scrobble was not rejected with 400: %d %s", response.Code, response.Body.String())
			}
			if tc.wantReason != "" && result.Reason != tc.wantReason {
				t.Fatalf("unexpected rejection reason: got %q want %q (%s)", result.Reason, tc.wantReason, response.Body.String())
			}
			ctx := context.Background()
			items, err := s.outboxRepo.FetchPending(ctx, 10)
			if err != nil || len(items) != 0 {
				t.Fatalf("unclear event queued: %+v %v", items, err)
			}
			var count int
			if err := db.SQLDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM library_entries WHERE user_id=?", user.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("unclear event changed library: %d %v", count, err)
			}
			reviews, err := db.GetReviews(ctx, user.ID)
			if err != nil || len(reviews) != 0 {
				t.Fatalf("rejected unclear event created a review: %+v %v", reviews, err)
			}
		})
	}
}
