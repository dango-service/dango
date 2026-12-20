package anilist

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	goanilist "github.com/dango-service/go-anilist"
)

func TestManualCorrectionSupportsActiveRewatchWithoutChangingItsCounter(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "manual-rewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.SaveManualCorrection(ctx, "edit", "edit-group", "library", "REPEATING", "REPEATING", 1); err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(request.Query, "Viewer"):
			_, _ = w.Write([]byte(`{"data":{"Viewer":{"id":1}}}`))
		case strings.Contains(request.Query, "SaveMediaListEntry"):
			written = request.Variables
			_, _ = w.Write([]byte(`{"data":{"SaveMediaListEntry":{"id":1,"status":"REPEATING","progress":2,"repeat":3}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"MediaList":{"id":1,"status":"REPEATING","progress":1,"repeat":3,"startedAt":{"year":2026,"month":1,"day":1}}}}`))
		}
	}))
	defer server.Close()
	client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
	d := &Dispatcher{db: db}
	if err := d.dispatchManual(ctx, client, &model.OutboxItem{ID: "edit", UserID: "user", TargetMediaID: "anilist:10", EpisodeNumber: 2}); err != nil {
		t.Fatal(err)
	}
	if written["status"] != "REPEATING" || written["progress"] != float64(2) {
		t.Fatalf("manual correction lost rewatch status: %+v", written)
	}
	for _, field := range []string{"repeat", "startedAt", "completedAt"} {
		if _, exists := written[field]; exists {
			t.Fatalf("progress edit also changed %s: %+v", field, written)
		}
	}
	snapshot, err := db.GetUndoSnapshot(ctx, "edit")
	if err != nil || snapshot == nil || !snapshot.Before.Rewatching || !snapshot.After.Rewatching || snapshot.After.Repeats != 3 {
		t.Fatalf("manual correction lost rewatch state in Undo: %+v %v", snapshot, err)
	}
}
