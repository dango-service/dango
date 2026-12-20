package anilist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	goanilist "github.com/dango-service/go-anilist"
)

func TestAdultPlanCreatesPrivateAniListEntry(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "private-plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sentPrivate := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.Contains(request.Query, "Viewer"):
			fmt.Fprint(w, `{"data":{"Viewer":{"id":777}}}`)
		case strings.Contains(request.Query, "mutation"):
			sentPrivate = request.Variables["private"] == true
			fmt.Fprint(w, `{"data":{"SaveMediaListEntry":{"id":7,"mediaId":101,"status":"PLANNING","progress":0,"private":true}}}`)
		default:
			fmt.Fprint(w, `{"data":{"MediaList":null}}`)
		}
	}))
	defer server.Close()
	client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
	item := &model.OutboxItem{ID: "event", UserID: "u", TargetMediaID: "anilist:101", MediaType: "plan_manga"}
	if err := (&Dispatcher{db: db}).dispatchPlan(context.Background(), client, item, &contracts.SyncRequest{Private: true}); err != nil {
		t.Fatal(err)
	}
	if !sentPrivate {
		t.Fatal("AniList mutation did not request private visibility")
	}
}

func TestAniListPlanPreservesEveryExistingEntry(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, mediaType := range []string{"plan_anime", "plan_manga"} {
		for _, status := range []string{"PAUSED", "DROPPED", "CURRENT", "PLANNING", "COMPLETED", "REPEATING", "FUTURE_STATUS", ""} {
			for _, progress := range []int{0, 3} {
				t.Run(fmt.Sprintf("%s/%s/%d", mediaType, status, progress), func(t *testing.T) {
					ctx := context.Background()
					writes := 0
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var request struct {
							Query string `json:"query"`
						}
						if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
							t.Error(err)
						}
						if strings.Contains(request.Query, "mutation") {
							writes++
							t.Error("watchlist import must not mutate an existing AniList entry")
						}
						var data any = map[string]any{"Viewer": map[string]any{"id": 42}}
						if strings.Contains(request.Query, "MediaList(") {
							data = map[string]any{"MediaList": map[string]any{"id": 100, "mediaId": 186541, "status": status, "progress": progress, "progressVolumes": 2}}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
					}))
					defer server.Close()
					client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
					item := &model.OutboxItem{ID: t.Name(), MediaType: mediaType, TargetMediaID: "anilist:186541"}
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

func TestAniListPlanCreatesOnlyAbsentEntry(t *testing.T) {
	for _, mediaType := range []string{"plan_anime", "plan_manga"} {
		t.Run(mediaType, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "plan.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				data := map[string]any{"Viewer": map[string]any{"id": 42}}
				if strings.Contains(request.Query, "MediaList(") {
					data = map[string]any{"MediaList": nil}
				} else if strings.Contains(request.Query, "mutation") {
					writes++
					if request.Variables["status"] != "PLANNING" || request.Variables["progress"] != float64(0) {
						t.Errorf("wrong planning payload: %+v", request.Variables)
					}
					data = map[string]any{"SaveMediaListEntry": map[string]any{"id": 100, "mediaId": 186541, "status": "PLANNING", "progress": 0}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer server.Close()
			client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
			item := &model.OutboxItem{ID: t.Name(), MediaType: mediaType, TargetMediaID: "anilist:186541"}
			if err := (&Dispatcher{db: db}).dispatchPlan(ctx, client, item); err != nil {
				t.Fatal(err)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || snapshot.Before.Exists || !snapshot.After.Exists || snapshot.After.Status != "PLANNING" || writes != 1 {
				t.Fatalf("created entry has writes=%d snapshot=%+v err=%v", writes, snapshot, err)
			}
		})
	}
}
