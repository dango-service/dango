package mal

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestManualCorrectionSetsAndClearsRewatchFlagWithoutChangingCounter(t *testing.T) {
	for _, desired := range []string{"REPEATING", "CURRENT"} {
		t.Run(desired, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "manual-rewatch.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			if err := db.SaveManualCorrection(ctx, "edit", "edit-group", "library", desired, "CURRENT", 1); err != nil {
				t.Fatal(err)
			}
			wantRewatch := desired == "REPEATING"
			var written url.Values
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = fmt.Fprintf(w, `{"id":10,"my_list_status":{"status":"watching","num_episodes_watched":1,"is_rewatching":%t,"num_times_rewatched":3,"start_date":"2026-01-01"}}`, !wantRewatch)
					return
				}
				_ = r.ParseForm()
				written = r.Form
				_, _ = fmt.Fprintf(w, `{"status":"watching","num_episodes_watched":2,"is_rewatching":%t,"num_times_rewatched":3}`, wantRewatch)
			}))
			defer server.Close()
			client := gomal.NewClient("test", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
			d := &Dispatcher{db: db}
			if err := d.dispatchManual(ctx, client, &model.OutboxItem{ID: "edit", UserID: "user", TargetMediaID: "mal:10", EpisodeNumber: 2}); err != nil {
				t.Fatal(err)
			}
			if written.Get("status") != "watching" || written.Get("num_watched_episodes") != "2" || written.Get("is_rewatching") != fmt.Sprint(wantRewatch) {
				t.Fatalf("manual correction lost rewatch state: %+v", written)
			}
			for _, field := range []string{"num_times_rewatched", "start_date", "finish_date"} {
				if written.Has(field) {
					t.Fatalf("manual edit also changed %s: %+v", field, written)
				}
			}
			snapshot, err := db.GetUndoSnapshot(ctx, "edit")
			if err != nil || snapshot == nil || snapshot.Before.Rewatching == wantRewatch || snapshot.After.Rewatching != wantRewatch || snapshot.After.Repeats != 3 || len(snapshot.After.PlaybackFields) != 1 || snapshot.After.PlaybackFields[0] != "rewatching" {
				t.Fatalf("manual correction lost rewatch flag in Undo: %+v %v", snapshot, err)
			}
		})
	}
}
