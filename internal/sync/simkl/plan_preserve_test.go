package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestSimklPlanPreservesEveryExistingEntry(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, status := range []string{"hold", "dropped", "watching", "plantowatch", "completed", "future_status", ""} {
		for _, progress := range []int{0, 3} {
			t.Run(fmt.Sprintf("%s/%d", status, progress), func(t *testing.T) {
				ctx := context.Background()
				writes := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						writes++
						t.Error("watchlist import must not mutate an existing Simkl entry")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{
						"status": status, "watched_episodes_count": progress, "show": map[string]any{"ids": map[string]int{"simkl": 2706956}},
					}}})
				}))
				defer server.Close()
				client := gosimkl.NewClient("fixture", gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL))
				item := &model.OutboxItem{ID: t.Name(), MediaType: "plan_anime", TargetMediaID: "simkl:2706956"}
				if err := (&Dispatcher{db: db}).dispatchPlan(ctx, client, item); !errors.Is(err, outbox.ErrSuperseded) {
					t.Fatalf("existing entry should be superseded, got %v", err)
				}
				if snapshot, err := db.GetUndoSnapshot(ctx, item.ID); err != nil || snapshot != nil || writes != 0 {
					t.Fatalf("preserved entry has writes=%d snapshot=%+v err=%v", writes, snapshot, err)
				}
			})
		}
	}
}
