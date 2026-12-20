package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestTraktScrobbleConflictAfterSiblingWriteSupersedesInsteadOfDLQ(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	user := &model.User{ID: "u1", Username: "demo", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	historyReads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sync/history/shows/283328"):
			historyReads++
			if historyReads == 1 {
				// Before snapshot: sibling has not yet committed S1E2.
				_ = json.NewEncoder(w).Encode([]gotrakt.HistoryItem{})
				return
			}
			// After 409 Conflict: sibling's play is now visible in Trakt history.
			_ = json.NewEncoder(w).Encode([]gotrakt.HistoryItem{
				{
					ID:        999001,
					WatchedAt: time.Now().UTC().Format(time.RFC3339),
					Type:      "episode",
					Show:      &gotrakt.Show{Title: "CIA", IDs: gotrakt.IDs{Trakt: 283328}},
					Episode:   &gotrakt.Episode{Season: 1, Number: 2},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/scrobble/stop":
			// Trakt rejects duplicate scrobble with 409 Conflict.
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"conflict"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	client := gotrakt.NewClient("client-id", gotrakt.WithToken("access-token"), gotrakt.WithHTTPClient(srv.Client()), gotrakt.WithBaseURL(srv.URL))
	d := &Dispatcher{db: db}

	item := &model.OutboxItem{
		ID:            "ev-dup-s1e2",
		UserID:        user.ID,
		Tracker:       "trakt",
		MediaType:     "show",
		SeriesTitle:   "CIA",
		TargetMediaID: "trakt:283328",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		CreatedAt:     time.Now().UTC(),
	}
	err = d.dispatchHistoryWithinRangeWithRequest(ctx, client, item, gotrakt.IDs{Trakt: 283328}, false, 0, &contracts.SyncRequest{})
	if !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected ErrSuperseded on 409 Conflict with watched episode, got: %v", err)
	}
}
