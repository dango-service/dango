package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/auth"
)

func TestReadingIdentityAndIndependentVolumeThroughWebhook(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	configureReaderTestTracker(t, db, user.ID, "myanimelist", false, true)
	post := func(payload string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/reading", strings.NewReader(payload))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Fatalf("HTTP %d: %s", rr.Code, rr.Body.String())
		}
		var result map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	send := func(title string, mal, vol int, wantQueued float64) {
		r := post(fmt.Sprintf(`{"title":%q,"media_type":"novel","identifiers":{"mal_id":%d},"chapter":12,"volume":%d,"year":2024}`, title, mal, vol), 202)
		if r["queued_tasks"] != wantQueued {
			t.Fatalf("wrong receipt: %+v", r)
		}
	}
	send("Same title", 101, 3, 1)
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %+v %v", items, err)
	}
	if err := s.outboxRepo.MarkCompleted(ctx, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec("DELETE FROM sync_outbox WHERE id=?", items[0].ID); err != nil {
		t.Fatal(err)
	}
	send("Translated title", 101, 3, 0)
	send("Same title", 102, 3, 1)
	send("Same title", 101, 4, 1)
	r := post(`{"title":"Local edition","media_type":"novel","identifiers":{"mal_id":101},"chapter":1,"chapter_scheme":"volume_local","volume":8}`, 422)
	if r["reason"] != "unsupported_chapter_coordinate" {
		t.Fatalf("unknown numbering: %+v", r)
	}
	var preConfirmCount int
	if err := db.SQLDB().QueryRow("SELECT COUNT(*) FROM library_entries WHERE user_id=? AND media_type='novel'", user.ID).Scan(&preConfirmCount); err != nil || preConfirmCount != 0 {
		t.Fatalf("unconfirmed reading webhook prematurely wrote library_entries: %d %v", preConfirmCount, err)
	}
	var outboxCount int
	if err := db.SQLDB().QueryRow("SELECT COUNT(*) FROM sync_outbox WHERE user_id=?", user.ID).Scan(&outboxCount); err != nil || outboxCount != 2 {
		t.Fatalf("expected 2 distinct pending outbox entries (mal:102 and mal:101 vol 4), got %d %v", outboxCount, err)
	}
	post(`{"title":"Wrong pair","media_type":"novel","identifiers":{"anilist_id":111,"mal_id":222},"chapter":1}`, 202)
	if id, err := db.ReadingMALID(ctx, user.ID, "novel", 111); err != nil || id != 0 {
		t.Fatalf("unverified client pair retained: %d %v", id, err)
	}
}
