package simkl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestManualCorrectionReconcilesSimklHistory(t *testing.T) {
	for _, tc := range []struct {
		name                string
		before, desired     int
		specials            []int
		mutation            string
		wantErr             string
		wantRemove, wantAdd []int
		failFirstStatus     bool
	}{
		{name: "seven to six", before: 7, desired: 6, wantRemove: []int{7}},
		{name: "preserve special with matching removed number", before: 7, desired: 6, specials: []int{7}, wantRemove: []int{7}},
		{name: "zero preserves specials", before: 7, desired: 0, specials: []int{1, 7}, wantRemove: []int{1, 2, 3, 4, 5, 6, 7}},
		{name: "increase fills regular episodes", before: 5, desired: 6, specials: []int{6}, wantAdd: []int{6}},
		{name: "already applied does not write", before: 6, desired: 6},
		{name: "remove rejection is not completed", before: 7, desired: 6, mutation: "remove rejected", wantErr: "not_found", wantRemove: []int{7}},
		{name: "add rejection is not completed", before: 5, desired: 6, mutation: "add rejected", wantErr: "not_found", wantAdd: []int{6}},
		{name: "HTTP success without removal is not completed", before: 7, desired: 6, mutation: "ignored removal", wantErr: "did not apply", wantRemove: []int{7}},
		{name: "matching count with wrong episode is not completed", before: 7, desired: 6, mutation: "wrong removal", wantErr: "did not apply", wantRemove: []int{7}},
		{name: "status rejection is not completed", before: 7, desired: 6, mutation: "status rejected", wantErr: "not_found", wantRemove: []int{7}},
		{name: "verification read failure is not completed", before: 7, desired: 6, mutation: "verify failed", wantErr: "verify Simkl", wantRemove: []int{7}},
		{name: "partial failure retries with original undo state", before: 7, desired: 6, specials: []int{7}, failFirstStatus: true, wantRemove: []int{7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "manual.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.SaveManualCorrection(ctx, "event", "group", "library", "CURRENT", "CURRENT", tc.before); err != nil {
				t.Fatal(err)
			}
			state := map[int]bool{}
			for number := 1; number <= tc.before; number++ {
				state[number] = true
			}
			var removed, added []int
			reads, statusCalls := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sync/all-items/anime/all":
					reads++
					if reads > 1 && tc.mutation == "verify failed" {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					seasons := []any{}
					regular := []any{}
					for number := range state {
						regular = append(regular, map[string]int{"number": number})
					}
					seasons = append(seasons, map[string]any{"number": 1, "episodes": regular})
					if len(tc.specials) > 0 {
						specials := []any{}
						for _, number := range tc.specials {
							specials = append(specials, map[string]int{"number": number})
						}
						seasons = append(seasons, map[string]any{"number": 0, "episodes": specials})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{
						"status": "watching", "watched_episodes_count": len(state), "show": map[string]any{"ids": map[string]int{"simkl": 2706956}}, "seasons": seasons,
					}}})
				case "/sync/history/remove", "/sync/history":
					var input gosimkl.HistoryInput
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					if len(input.Anime) != 1 || input.Anime[0].IDs.PrimaryID() != 2706956 || len(input.Anime[0].Episodes) == 0 {
						t.Errorf("unsafe history input: %+v", input)
						http.Error(w, "unsafe input", 400)
						return
					}
					removing := strings.HasSuffix(r.URL.Path, "/remove")
					for _, episode := range input.Anime[0].Episodes {
						if episode.Number < 1 || episode.Season != 0 {
							t.Errorf("expected a flat regular episode, got %+v", episode)
						}
						if removing {
							removed = append(removed, episode.Number)
							if tc.mutation == "wrong removal" {
								delete(state, tc.desired)
							} else if tc.mutation != "ignored removal" && tc.mutation != "remove rejected" {
								delete(state, episode.Number)
							}
						} else {
							added = append(added, episode.Number)
							if tc.mutation != "add rejected" {
								state[episode.Number] = true
							}
						}
					}
					key := "added"
					if removing {
						key = "deleted"
					}
					result := map[string]any{key: map[string]int{"episodes": 1}}
					if (removing && tc.mutation == "remove rejected") || (!removing && tc.mutation == "add rejected") {
						result["not_found"] = map[string]any{"episodes": []any{map[string]int{"number": 7}}}
					}
					_ = json.NewEncoder(w).Encode(result)
				case "/sync/add-to-list":
					statusCalls++
					if tc.failFirstStatus && statusCalls == 1 {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					result := map[string]any{"added": map[string]any{"anime": []any{map[string]int{"simkl": 2706956}}}}
					if tc.mutation == "status rejected" {
						result["not_found"] = map[string]any{"shows": []any{map[string]int{"simkl": 2706956}}}
					}
					_ = json.NewEncoder(w).Encode(result)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
			d := &Dispatcher{db: db}
			item := &model.OutboxItem{ID: "event", MediaType: "edit_anime", TargetMediaID: "simkl:2706956", EpisodeNumber: tc.desired}
			err = d.dispatchManual(ctx, client, item)
			if tc.failFirstStatus {
				if err == nil {
					t.Fatal("expected the first attempt to fail")
				}
				err = d.dispatchManual(ctx, client, item)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v; want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			sort.Ints(removed)
			sort.Ints(added)
			if !reflect.DeepEqual(removed, tc.wantRemove) || !reflect.DeepEqual(added, tc.wantAdd) {
				t.Fatalf("removed %v / added %v; want %v / %v", removed, added, tc.wantRemove, tc.wantAdd)
			}
			if tc.wantErr == "" {
				if len(state) != tc.desired {
					t.Fatalf("remote progress = %d; want %d", len(state), tc.desired)
				}
				if tc.before != tc.desired {
					snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
					if err != nil || snapshot == nil || snapshot.Before.Progress != tc.before || snapshot.After.Progress != tc.desired {
						t.Fatalf("original undo state lost: %+v %v", snapshot, err)
					}
					got := []int{}
					for _, episode := range snapshot.After.Episodes {
						if episode.Season == 0 {
							got = append(got, episode.Number)
						}
					}
					sort.Ints(got)
					if len(got) != len(tc.specials) || (len(got) > 0 && !reflect.DeepEqual(got, tc.specials)) {
						t.Fatalf("specials missing from undo state: %v", got)
					}
				}
			}
		})
	}
}
