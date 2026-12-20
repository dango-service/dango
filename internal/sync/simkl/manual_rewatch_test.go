package simkl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestManualRewatchUsesNormalWatchingListWithoutPremiumHistory(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "manual-rewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.SaveManualCorrection(ctx, "edit", "edit-group", "library", "REPEATING", "REPEATING", 2); err != nil {
		t.Fatal(err)
	}
	status, writes := "completed", 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/all-items/anime/all":
			_, _ = fmt.Fprintf(w, `{"anime":[{"status":%q,"watched_episodes_count":2,"show":{"ids":{"simkl":10}},"seasons":[{"number":1,"episodes":[{"number":1},{"number":2}]}]}]}`, status)
		case r.Method == http.MethodPost && r.URL.Path == "/sync/add-to-list":
			var input gosimkl.AddToListInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if len(input.Anime) != 1 || input.Anime[0].To != "watching" {
				t.Errorf("unexpected normal list update: %+v", input)
			}
			writes++
			status = "watching"
			_, _ = w.Write([]byte(`{"added":{"anime":[{"ids":{"simkl":10}}]}}`))
		default:
			t.Errorf("manual rewatch should not write episode history: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := gosimkl.NewClient("test", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()), gosimkl.WithToken("token"))
	d := &Dispatcher{db: db}
	if err := d.dispatchManual(ctx, client, &model.OutboxItem{ID: "edit", TargetMediaID: "simkl:10", EpisodeNumber: 2}); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("expected one normal watching update, got %d", writes)
	}
}
