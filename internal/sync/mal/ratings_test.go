package mal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestMALRatingOnlyPreservesPlayback(t *testing.T) {
	for _, kind := range []string{"rate_anime", "rate_manga"} {
		for _, tc := range []struct {
			name                                               string
			score                                              float64
			want                                               int
			status                                             string
			source                                             string
			previous                                           int
			lateEntry                                          bool
			requireCompleted, absent, skip, waiting, permanent, automatic bool
		}{
			{name: "rounded score", score: 7.5, want: 8, status: "on_hold"},
			{name: "small positive score", score: 0.1, want: 1, status: "dropped"},
			{name: "clear score", score: 0, want: 0, status: "dropped"},
			{name: "completed source", score: 9, want: 9, status: "completed", requireCompleted: true},
			{name: "unchanged", score: 3, want: 3, status: "watching", skip: true},
			{name: "absent", score: 7, absent: true, permanent: true},
			{name: "clear missing entry", score: 0, absent: true, skip: true, source: "dango-fullscan:entry"},
			{name: "automatic entry pending", score: 7, absent: true, waiting: true, automatic: true},
			{name: "fullscan entry pending", score: 10, absent: true, waiting: true, source: "dango-fullscan:entry"},
			{name: "playback rating entry pending", score: 10, absent: true, waiting: true, source: "dango-playback-rating:entry"},
			{name: "canonical score replaces remote score only", score: 10, want: 10, previous: 2, status: "on_hold", source: "dango-playback-rating:entry"},
			{name: "rating retries after entry appears", score: 10, want: 10, previous: 2, status: "on_hold", absent: true, lateEntry: true, source: "dango-fullscan:entry"},
			{name: "completion pending", score: 7, status: "watching", requireCompleted: true, waiting: true},
			{name: "completion entry pending", score: 7, absent: true, requireCompleted: true, waiting: true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				db, err := database.Open(filepath.Join(t.TempDir(), "ratings.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				item := &model.OutboxItem{ID: "rating", MediaType: kind, TargetMediaID: "mal:123"}
				if tc.automatic {
					item.IdempotencyKey = "jellyfin-rating:source"
				}
				if tc.source != "" {
					item.IdempotencyKey = tc.source
				}
				if err := db.SaveRatingChange(ctx, item.ID, tc.score, tc.requireCompleted); err != nil {
					t.Fatal(err)
				}
				if err := db.SaveLibraryRatingEdit(ctx, item.ID, "group", "library", nil); err != nil {
					t.Fatal(err)
				}
				writes := 0
				previous := 3
				if tc.previous != 0 {
					previous = tc.previous
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					state := map[string]any{"status": tc.status, "score": previous, "num_episodes_watched": 6, "num_chapters_read": 6, "num_volumes_read": 2, "is_rewatching": true, "is_rereading": true}
					if r.Method == http.MethodGet {
						var list any = state
						if tc.absent {
							list = nil
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"id": 123, "my_list_status": list})
						return
					}
					writes++
					if r.Method != http.MethodPatch {
						t.Errorf("unexpected write %s", r.Method)
					}
					if err := r.ParseForm(); err != nil {
						t.Error(err)
					}
					if len(r.Form) != 1 || r.Form.Get("score") != strconv.Itoa(tc.want) {
						t.Errorf("rating changed unrelated fields: %+v", r.Form)
					}
					state["score"] = tc.want
					_ = json.NewEncoder(w).Encode(state)
				}))
				defer server.Close()
				client := gomal.NewClient("fixture", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
				err = (&Dispatcher{db: db}).dispatchRating(ctx, client, item)
				if tc.lateEntry {
					if err == nil || errors.Is(err, outbox.ErrSuperseded) || writes != 0 {
						t.Fatalf("rating must wait without creating the missing entry: err=%v writes=%d", err, writes)
					}
					tc.absent = false
					err = (&Dispatcher{db: db}).dispatchRating(ctx, client, item)
				}
				if tc.skip && !errors.Is(err, outbox.ErrSuperseded) {
					t.Fatalf("expected skip, got %v", err)
				}
				if tc.permanent && !errors.Is(err, outbox.ErrPermanent) {
					t.Fatalf("expected permanent error keeping manual rating actionable, got %v", err)
				}
				if tc.waiting && (err == nil || errors.Is(err, outbox.ErrSuperseded) || errors.Is(err, outbox.ErrPermanent)) {
					t.Fatalf("completion pending must retry, got %v", err)
				}
				if !tc.skip && !tc.waiting && !tc.permanent && err != nil {
					t.Fatal(err)
				}
				wantWrites := 1
				if tc.skip || tc.waiting || tc.permanent {
					wantWrites = 0
				}
				if writes != wantWrites {
					t.Fatalf("writes=%d want %d", writes, wantWrites)
				}
				if tc.name == "unchanged" || tc.name == "clear missing entry" {
					var matches int
					if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_rating_matches WHERE event_id = ?`, item.ID).Scan(&matches); err != nil || matches != 1 {
						t.Fatalf("a confirmed no-op must prevent fullscan duplicates: matches=%d err=%v", matches, err)
					}
				}
				snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
				if err != nil {
					t.Fatal(err)
				}
				if wantWrites == 1 {
					if snapshot == nil || snapshot.Before.Score == nil || *snapshot.Before.Score != float64(previous) || snapshot.After.Score == nil || *snapshot.After.Score != float64(tc.want) || snapshot.After.Status != tc.status || snapshot.After.Progress != 6 {
						t.Fatalf("wrong undo snapshot: %+v", snapshot)
					}
					if kind == "rate_manga" && snapshot.After.Volumes != 2 {
						t.Fatalf("manga volumes changed: %+v", snapshot)
					}
				} else if snapshot != nil {
					t.Fatalf("skipped rating has snapshot: %+v", snapshot)
				}
			})
		}
	}
}

func TestMALRatingSkipsObsoleteRetryBeforeNetwork(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "ratings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, change := range []struct {
		id, group string
		score     float64
	}{{"old", "old-group", 8}, {"new", "new-group", 6}} {
		if err := db.SaveRatingChange(ctx, change.id, change.score, false); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveLibraryRatingEdit(ctx, change.id, change.group, "library", nil); err != nil {
			t.Fatal(err)
		}
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; http.NotFound(w, r) }))
	defer server.Close()
	client := gomal.NewClient("fixture", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL))
	if err := (&Dispatcher{db: db}).dispatchRating(ctx, client, &model.OutboxItem{ID: "old", MediaType: "rate_anime", TargetMediaID: "mal:123"}); !errors.Is(err, outbox.ErrSuperseded) || requests != 0 {
		t.Fatalf("obsolete rating retried: requests=%d err=%v", requests, err)
	}
}
