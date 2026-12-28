package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestSimklHistoryConflictWithWatchedEpisodeSupersedes(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "simkl_conflict.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	user := &model.User{ID: "u1", Username: "demo", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/all-items/shows/all":
			reads++
			seasons := []map[string]any{}
			if reads > 1 {
				// After 409 Conflict, sibling write is visible in Simkl history.
				seasons = []map[string]any{
					{"number": 1, "episodes": []map[string]any{{"number": 2}}},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shows": []map[string]any{
					{
						"status":                 "watching",
						"watched_episodes_count": len(seasons),
						"show":                   map[string]any{"title": "Show", "ids": map[string]any{"simkl": 555}},
						"seasons":                seasons,
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"conflict","message":"already watched"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	client := gosimkl.NewClient("client-id", gosimkl.WithToken("tok"), gosimkl.WithHTTPClient(srv.Client()), gosimkl.WithBaseURL(srv.URL))
	d := &Dispatcher{db: db}
	item := &model.OutboxItem{
		ID:            "ev-simkl-conflict",
		UserID:        user.ID,
		Tracker:       "simkl",
		MediaType:     "show",
		SeriesTitle:   "Show",
		TargetMediaID: "simkl:555",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		CreatedAt:     time.Now().UTC(),
	}
	err = d.dispatchHistory(ctx, client, item, gosimkl.IDs{Simkl: 555})
	if !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected ErrSuperseded on Simkl 409 Conflict with watched episode, got: %v", err)
	}
}
