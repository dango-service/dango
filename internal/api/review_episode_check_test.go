package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

func TestReviewCheckEpisodesCachesAndRetries(t *testing.T) {
	server, db, user, session := setupTestServer(t)
	defer db.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	data := `{"tvdb_show:470347:s1":{"anilist:202250":{"1-6":"1-6"},"mal:62922":{"1-6":"1-6"}}}`
	if err := os.WriteFile(filepath.Join(dir, "mappings", "mappings_anime.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	server.SetMappingsService(mappings.NewService(dir, nil))
	token, err := crypto.Encrypt("mal-test-token", server.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{UserID: user.ID, Tracker: "myanimelist", AccessToken: token, ClientID: "test-client", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	server.httpClient = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v2/anime/62922" {
			t.Errorf("unexpected catalog path: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":62922,"num_episodes":12,"status":"currently_airing"}`)), Request: r}, nil
	})}
	item := &model.OutboxItem{IdempotencyKey: "episode-seven", UserID: user.ID, Tracker: "myanimelist", MediaType: "anime", MediaItemID: "tvdb:470347", SeriesTitle: "Test anime", SeasonNumber: 1, EpisodeNumber: 7}
	if err := server.outboxRepo.Enqueue(context.Background(), item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().Exec(`UPDATE sync_outbox SET status = 'review' WHERE id = ?`, item.ID); err != nil {
		t.Fatal(err)
	}
	review := &model.ReviewItem{UserID: user.ID, SeriesTitle: item.SeriesTitle, SourceProvider: "tvdb", SourceID: "470347", SourceScope: `{"media_type":"anime","source_media_item_id":"tvdb:470347","idempotency_key":"episode-seven","manual_episode_mapping":true}`, Season: 1, Episode: 7, TargetProvider: "mal"}
	if err := db.CreateReview(context.Background(), review); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/review/"+review.ID+"/check-episodes", bytes.NewBufferString(`{"target_id":"62922"}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"retried":true`) {
		t.Fatalf("catalog check: %d %s", rec.Code, rec.Body.String())
	}
	count, err := db.GetCatalogEpisodeCount(context.Background(), "mal", "62922")
	if err != nil || count == nil || count.TotalEpisodes != 12 {
		t.Fatalf("episode count: %+v, %v", count, err)
	}
	got, err := db.GetOutboxItemByID(context.Background(), item.ID)
	if err != nil || got == nil || got.Status != "pending" {
		t.Fatalf("original event not retried: %+v, %v", got, err)
	}
}
