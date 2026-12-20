package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/outbox"
)

func TestRecoverCatalogAnimeReviewsOnlyWithExactMappedCandidate(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mappings", "anime_mapping.json")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	data := `{"tvdb_show:475306:s1":{"anilist:209219":{"1-12":"1-12"},"mal:63712":{"1-12":"1-12"}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	s.SetMappingsService(mappings.NewService(dir, nil))
	for _, tc := range []struct {
		id, tracker, candidate, source, message string
	}{
		{"simkl", "simkl", "simkl:3046168", "tvdb:475306", "catalog identity does not establish a consistent destination episode"},
		{"mal", "myanimelist", "mal:63712", "tvdb:475306", "catalog identity does not establish a consistent destination episode"},
		{"anilist", "anilist", "anilist:209219", "tvdb:475306", "catalog identity does not establish a consistent destination episode"},
		{"wrong-id", "myanimelist", "mal:99999", "tvdb:475306", "catalog identity does not establish a consistent destination episode"},
		{"wrong-series", "myanimelist", "mal:63712", "tvdb:999999", "catalog identity does not establish a consistent destination episode"},
		{"other-review", "myanimelist", "mal:63712", "tvdb:475306", "user rejected candidate"},
	} {
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_outbox
			(id, idempotency_key, user_id, tracker, media_type, media_item_id,
			 target_media_id, series_title, season_number, episode_number, status, last_error)
			VALUES (?, ?, ?, ?, 'anime', ?, ?, 'Tensei Goblin', 1, 7, 'review', ?)`,
			tc.id, tc.id, user.ID, tc.tracker, tc.source, tc.candidate, tc.message)
		if err != nil {
			t.Fatal(err)
		}
	}
	s.recoverCatalogAnimeReviews(ctx)
	for _, tc := range []struct{ id, want string }{
		{"simkl", "pending"}, {"mal", "pending"}, {"anilist", "pending"},
		{"wrong-id", "review"}, {"wrong-series", "review"}, {"other-review", "review"},
	} {
		item, err := db.GetOutboxItemByID(ctx, tc.id)
		if err != nil || item == nil {
			t.Fatalf("%s: item=%v error=%v", tc.id, item, err)
		}
		if item.Status != tc.want {
			t.Errorf("%s status=%s, want %s", tc.id, item.Status, tc.want)
		}
	}
	repo := outbox.NewRepository(db.SQLDB())
	ready, err := repo.FetchReady(ctx, 20, 0*time.Second)
	if err != nil || len(ready) != 3 {
		t.Fatalf("recovered tasks ready=%d err=%v, want 3", len(ready), err)
	}
	for i := range ready {
		claimed, err := repo.MarkProcessing(ctx, &ready[i])
		if err != nil || !claimed {
			t.Errorf("recovered task %s could not be claimed: claimed=%t err=%v", ready[i].ID, claimed, err)
		}
	}
}
