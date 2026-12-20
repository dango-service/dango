package simkl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestManualCorrectionReducesSimklProgressAndCompletes(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "simkl-manual.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveManualCorrection(ctx, "simkl-edit", "edit-group", "library-entry", "COMPLETED", "CURRENT", 13); err != nil {
		t.Fatal(err)
	}
	var removed gosimkl.HistoryInput
	var moved gosimkl.AddToListInput
	progress, status := 13, "watching"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/all-items/anime/all":
			episodes := make([]map[string]int, progress)
			for i := range episodes {
				episodes[i] = map[string]int{"number": i + 1}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{
				"status": status, "watched_episodes_count": progress, "show": map[string]any{"ids": map[string]int{"simkl": 2823778}},
				"seasons": []any{map[string]any{"number": 1, "episodes": episodes}},
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/sync/history/remove":
			if err := json.NewDecoder(r.Body).Decode(&removed); err != nil {
				t.Errorf("decode removal: %v", err)
			}
			progress -= len(removed.Anime[0].Episodes)
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": map[string]int{"episodes": 1}})
		case r.Method == http.MethodPost && r.URL.Path == "/sync/add-to-list":
			if err := json.NewDecoder(r.Body).Decode(&moved); err != nil {
				t.Errorf("decode status: %v", err)
			}
			status = moved.Anime[0].To
			_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]any{"anime": []any{map[string]any{"ids": map[string]int{"simkl": 2823778}}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := gosimkl.NewClient("test", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()), gosimkl.WithToken("token"))
	d := &Dispatcher{db: db}
	item := &model.OutboxItem{ID: "simkl-edit", MediaType: "edit_anime", TargetMediaID: "simkl:2823778", EpisodeNumber: 12}
	if err := d.dispatchManual(ctx, client, item); err != nil {
		t.Fatal(err)
	}
	if len(removed.Anime) != 1 || len(removed.Anime[0].Episodes) != 1 || removed.Anime[0].Episodes[0].Number != 13 {
		t.Fatalf("expected removal of episode 13, got %+v", removed)
	}
	if len(moved.Anime) != 1 || moved.Anime[0].To != "completed" {
		t.Fatalf("expected completed status, got %+v", moved)
	}
	snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
	if err != nil || snapshot == nil || snapshot.Before.Progress != 13 || snapshot.After.Progress != 12 || snapshot.After.Status != "completed" {
		t.Fatalf("incorrect correction snapshot: %+v %v", snapshot, err)
	}
}
