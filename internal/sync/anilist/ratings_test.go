package anilist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	goanilist "github.com/dango-service/go-anilist"
)

func TestAniListRatingOnlyPreservesPlaybackAndUsesRawScore(t *testing.T) {
	for _, kind := range []string{"rate_anime", "rate_manga"} {
		for _, tc := range []struct {
			name                                               string
			score                                              float64
			status                                             string
			source                                             string
			previous                                           float64
			lateEntry                                          bool
			requireCompleted, absent, skip, waiting, permanent, automatic bool
		}{
			{name: "decimal score", score: 7.5, status: "PAUSED"},
			{name: "clear score", score: 0, status: "DROPPED"},
			{name: "completed source score", score: 8, status: "COMPLETED", requireCompleted: true},
			{name: "unchanged", score: 3.5, status: "CURRENT", skip: true},
			{name: "missing entry", score: 7, absent: true, permanent: true},
			{name: "clear missing entry", score: 0, absent: true, skip: true, source: "dango-fullscan:entry"},
			{name: "automatic entry pending", score: 7, absent: true, waiting: true, automatic: true},
			{name: "fullscan entry pending", score: 10, absent: true, waiting: true, source: "dango-fullscan:entry"},
			{name: "playback rating entry pending", score: 10, absent: true, waiting: true, source: "dango-playback-rating:entry"},
			{name: "canonical score replaces remote score only", score: 10, previous: 2, status: "PAUSED", source: "dango-playback-rating:entry"},
			{name: "rating retries after entry appears", score: 10, previous: 2, status: "PAUSED", absent: true, lateEntry: true, source: "dango-fullscan:entry"},
			{name: "completion pending", score: 7, status: "CURRENT", requireCompleted: true, waiting: true},
			{name: "completion entry pending", score: 7, absent: true, requireCompleted: true, waiting: true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				db, err := database.Open(filepath.Join(t.TempDir(), "ratings.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				item := &model.OutboxItem{ID: "rating", MediaType: kind, TargetMediaID: "anilist:123", EpisodeNumber: 0}
				if tc.automatic {
					item.IdempotencyKey = "plex-rating:source"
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
				previous := 3.5
				if tc.previous != 0 {
					previous = tc.previous
				}
				rawScore, writes := previous*10, 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						Query     string         `json:"query"`
						Variables map[string]any `json:"variables"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					data := map[string]any{"Viewer": map[string]any{"id": 42}}
					if strings.Contains(req.Query, "MediaList(") {
						if !strings.Contains(req.Query, "score(format: POINT_100)") {
							t.Error("rating read depends on viewer score scale")
						}
						data = map[string]any{"MediaList": nil}
						if !tc.absent {
							data["MediaList"] = map[string]any{"id": 10, "status": tc.status, "progress": 6, "progressVolumes": 2, "score": rawScore}
						}
					} else if strings.Contains(req.Query, "mutation") {
						writes++
						if len(req.Variables) != 2 || req.Variables["mediaId"] != float64(123) || req.Variables["scoreRaw"] != tc.score*10 {
							t.Errorf("unsafe rating variables: %+v", req.Variables)
						}
						rawScore = req.Variables["scoreRaw"].(float64)
						data = map[string]any{"SaveMediaListEntry": map[string]any{"id": 10, "status": tc.status, "progress": 6, "progressVolumes": 2, "score": rawScore}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
				}))
				defer server.Close()
				client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
				err = (&Dispatcher{db: db}).dispatchRating(ctx, client, item)
				if tc.lateEntry {
					if err == nil || errors.Is(err, outbox.ErrSuperseded) || writes != 0 {
						t.Fatalf("rating must wait without creating the missing entry: err=%v writes=%d", err, writes)
					}
					// The playback/list task has now established the entry. Retrying
					// the same rating task must only update its personal score.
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
					t.Fatalf("pending completion must retry: %v", err)
				}
				if !tc.skip && !tc.waiting && !tc.permanent && err != nil {
					t.Fatal(err)
				}
				wantWrites := 1
				if tc.skip || tc.waiting || tc.permanent {
					wantWrites = 0
				}
				if writes != wantWrites {
					t.Fatalf("writes=%d, want %d", writes, wantWrites)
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
					if snapshot == nil || snapshot.Before.Score == nil || *snapshot.Before.Score != previous || snapshot.After.Score == nil || *snapshot.After.Score != tc.score || snapshot.After.Progress != 6 || snapshot.After.Volumes != 2 || snapshot.After.Status != tc.status {
						t.Fatalf("wrong undo snapshot: %+v", snapshot)
					}
				} else if snapshot != nil {
					t.Fatalf("skipped rating has snapshot: %+v", snapshot)
				}
			})
		}
	}
}

func TestAniListFailedOldRatingCannotReplaceNewerScoreOnRetry(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "ratings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := &model.OutboxItem{ID: "old-eight", MediaType: "rate_anime", TargetMediaID: "anilist:123"}
	newer := &model.OutboxItem{ID: "new-six", MediaType: "rate_anime", TargetMediaID: "anilist:123"}
	save := func(item *model.OutboxItem, group string, score float64) {
		t.Helper()
		if err := db.SaveRatingChange(ctx, item.ID, score, false); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveLibraryRatingEdit(ctx, item.ID, group, "library", nil); err != nil {
			t.Fatal(err)
		}
	}
	save(old, "old-edit", 8)
	rawScore, requests := 30.0, 0
	mutations := []float64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		data := map[string]any{"Viewer": map[string]int{"id": 42}}
		if strings.Contains(req.Query, "MediaList(") {
			data = map[string]any{"MediaList": map[string]any{"id": 10, "status": "PAUSED", "progress": 6, "score": rawScore}}
		}
		if strings.Contains(req.Query, "mutation") {
			score := req.Variables["scoreRaw"].(float64)
			mutations = append(mutations, score)
			if score == 80 {
				http.Error(w, "simulated failed old rating", http.StatusBadRequest)
				return
			}
			rawScore = score
			data = map[string]any{"SaveMediaListEntry": map[string]any{"id": 10, "status": "PAUSED", "progress": 6, "score": rawScore}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
	dispatcher := &Dispatcher{db: db}
	if err := dispatcher.dispatchRating(ctx, client, old); err == nil {
		t.Fatal("first old write must fail")
	}
	save(newer, "new-edit", 6)
	if err := dispatcher.dispatchRating(ctx, client, newer); err != nil {
		t.Fatal(err)
	}
	beforeRetry := requests
	if err := dispatcher.dispatchRating(ctx, client, old); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("old retry must be superseded, got %v", err)
	}
	if rawScore != 60 || requests != beforeRetry || len(mutations) != 2 || mutations[0] != 80 || mutations[1] != 60 {
		t.Fatalf("old retry changed new score: rawscore=%v requests=%d/%d mutations=%v", rawScore, requests, beforeRetry, mutations)
	}
}

func TestAniListRatingChecksForNewIntentAfterReadingRemoteEntry(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "ratings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	item := &model.OutboxItem{ID: "old", MediaType: "rate_anime", TargetMediaID: "anilist:123"}
	if err := db.SaveRatingChange(ctx, item.ID, 8, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryRatingEdit(ctx, item.ID, "old-group", "library", nil); err != nil {
		t.Fatal(err)
	}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		data := map[string]any{"Viewer": map[string]int{"id": 42}}
		if strings.Contains(req.Query, "MediaList(") {
			if err := db.SaveRatingChange(ctx, "new", 6, false); err != nil {
				t.Error(err)
			}
			if err := db.SaveLibraryRatingEdit(ctx, "new", "new-group", "library", nil); err != nil {
				t.Error(err)
			}
			data = map[string]any{"MediaList": map[string]any{"id": 10, "status": "PAUSED", "progress": 6, "score": 30}}
		}
		if strings.Contains(req.Query, "mutation") {
			writes++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
	if err := (&Dispatcher{db: db}).dispatchRating(ctx, client, item); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("new intent during read must supersede old rating, got %v", err)
	}
	if writes != 0 {
		t.Fatalf("obsolete rating was written %d times", writes)
	}
}
