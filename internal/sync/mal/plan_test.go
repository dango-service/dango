package mal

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
	gomal "github.com/dango-service/go-myanimelist"
)

func TestMALPlanPreservesEveryExistingEntry(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, kind := range []string{"anime", "manga"} {
		for _, status := range []string{"on_hold", "dropped", "watching", "reading", "plan_to_watch", "plan_to_read", "completed", "future_status", ""} {
			for _, progress := range []int{0, 3} {
				t.Run(fmt.Sprintf("%s/%s/%d", kind, status, progress), func(t *testing.T) {
					ctx := context.Background()
					writes := 0
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method != http.MethodGet {
							writes++
							t.Error("watchlist import must not mutate an existing MAL entry")
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"id": 60948, "my_list_status": map[string]any{
							"status": status, "num_episodes_watched": progress, "num_chapters_read": progress, "num_volumes_read": 2,
							"is_rewatching": true, "is_rereading": true,
						}})
					}))
					defer server.Close()
					client := gomal.NewClient("fixture", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
					item := &model.OutboxItem{ID: t.Name(), MediaType: "plan_" + kind, TargetMediaID: "mal:60948"}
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
}

func TestMALPlanCreatesOnlyAbsentEntry(t *testing.T) {
	for _, kind := range []string{"anime", "manga"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "plan.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			writes := 0
			wantStatus, progressKey := "plan_to_watch", "num_watched_episodes"
			if kind == "manga" {
				wantStatus, progressKey = "plan_to_read", "num_chapters_read"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 60948, "my_list_status": nil})
					return
				}
				writes++
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.Form.Get("status") != wantStatus || r.Form.Get(progressKey) != "0" {
					t.Errorf("wrong planning payload: %+v", r.Form)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": wantStatus})
			}))
			defer server.Close()
			client := gomal.NewClient("fixture", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
			item := &model.OutboxItem{ID: t.Name(), MediaType: "plan_" + kind, TargetMediaID: "mal:60948"}
			if err := (&Dispatcher{db: db}).dispatchPlan(ctx, client, item); err != nil {
				t.Fatal(err)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || snapshot.Before.Exists || !snapshot.After.Exists || snapshot.After.Status != wantStatus || writes != 1 {
				t.Fatalf("created entry has writes=%d snapshot=%+v err=%v", writes, snapshot, err)
			}
		})
	}
}
