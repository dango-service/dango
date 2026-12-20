package mal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestWrongReadingFormatCannotUpdateMALProgress(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 188249, "title": "Lord of Mysteries", "media_type": "manhua", "start_date": "2025-03-04"})
	}))
	defer server.Close()
	d := NewDispatcher(db, nil, server.Client())
	client := gomal.NewClient("fixture", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
	item := &model.OutboxItem{UserID: "reader", Tracker: "myanimelist", MediaType: "novel", MediaItemID: "mal:188249", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: 162}
	err = d.dispatchWithClient(ctx, client, item, nil)
	if !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("wrong format must require review: %v", err)
	}
	if writes != 0 {
		t.Fatalf("wrong-format progress was written %d times", writes)
	}
}
