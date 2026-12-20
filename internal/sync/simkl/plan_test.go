package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dango-service/dango/internal/outbox"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestPlanResolvesAniListIDAndUsesPerItemStatus(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/search/id":
			if r.URL.Query().Get("anilist") != "456" {
				t.Errorf("wrong AniList lookup: %s", r.URL)
			}
			_, _ = w.Write([]byte(`[{"title":"Test Anime","type":"anime","ids":{"simkl":123}}]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sync/all-items/anime/"):
			_, _ = w.Write([]byte(`{"anime":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/sync/add-to-list":
			var payload struct {
				To    string `json:"to"`
				Anime []struct {
					To  string `json:"to"`
					IDs struct {
						Simkl int `json:"simkl"`
					} `json:"ids"`
				} `json:"anime"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode plan: %v", err)
			} else if payload.To != "" || len(payload.Anime) != 1 || payload.Anime[0].To != "plantowatch" || payload.Anime[0].IDs.Simkl != 123 {
				t.Errorf("unexpected Simkl plan payload: %+v", payload)
			}
			_, _ = w.Write([]byte(`{"added":{"shows":[{"to":"plantowatch"}]},"not_found":{"shows":[]}}`))
		default:
			t.Errorf("unexpected Simkl request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := gosimkl.NewClient("test-client", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
	dispatcher := &Dispatcher{db: db}
	item := &model.OutboxItem{ID: "test-plan", MediaType: "plan_anime", MediaItemID: "anilist:456", TargetMediaID: "unmapped", SeriesTitle: "Test Anime"}
	if err := dispatcher.dispatchPlan(context.Background(), client, item); err != nil {
		t.Fatal(err)
	}
	if item.TargetMediaID != "simkl:123" {
		t.Fatalf("target ID = %q", item.TargetMediaID)
	}
	snapshot, err := db.GetUndoSnapshot(context.Background(), item.ID)
	if err != nil || snapshot == nil || snapshot.Before.Exists || snapshot.After.Status != "plantowatch" {
		t.Fatalf("undo snapshot = %+v, %v", snapshot, err)
	}
}

func TestSettingsAuditSimklPlansMoviesAndShowsInTheirNativeLists(t *testing.T) {
	for _, kind := range []string{"movie", "show"} {
		t.Run(kind, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "native-plan.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			present, writes := false, 0
			list := kind + "s"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/sync/all-items/"+list+"/"):
					if !present {
						fmt.Fprintf(w, `{%q:[]}`, list)
					} else {
						fmt.Fprintf(w, `{%q:[{"status":"plantowatch",%q:{"ids":{"simkl":500}}}]}`, list, kind)
					}
				case r.Method == "POST" && r.URL.Path == "/sync/add-to-list":
					var body map[string][]struct {
						To  string `json:"to"`
						IDs struct {
							Simkl int `json:"simkl"`
						} `json:"ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if len(body) != 1 || len(body[list]) != 1 || body[list][0].To != "plantowatch" || body[list][0].IDs.Simkl != 500 {
						t.Error("wrong native planning bucket", body)
					}
					present = true
					writes++
					fmt.Fprintf(w, `{"added":{%q:[{"to":"plantowatch"}]}}`, list)
				default:
					t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected", 500)
				}
			}))
			defer server.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
			dispatcher := &Dispatcher{db: db}
			item := &model.OutboxItem{ID: "plan", MediaType: "plan_" + kind, TargetMediaID: "simkl:500"}
			if err := dispatcher.dispatchPlan(context.Background(), client, item); err != nil {
				t.Fatal(err)
			}
			item.ID = "existing"
			if err := dispatcher.dispatchPlan(context.Background(), client, item); !errors.Is(err, outbox.ErrSuperseded) {
				t.Fatal("existing list entry changed", err)
			}
			if writes != 1 {
				t.Fatal("duplicate planning writes", writes)
			}
		})
	}
}
