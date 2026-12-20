package simkl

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
	gosimkl "github.com/dango-service/go-simkl"
)

func TestSimklRatingOnlyPreservesWatchState(t *testing.T) {
	for _, kind := range []string{"anime", "show", "movie"} {
		for _, tc := range []struct {
			name                                               string
			score                                              float64
			status                                             string
			failure                                            string
			source                                             string
			previous                                           float64
			lateEntry                                          bool
			requireCompleted, absent, skip, waiting, permanent, automatic bool
		}{
			{name: "rounded score", score: 7.5, status: "hold"},
			{name: "clear score", score: 0, status: "dropped"},
			{name: "small positive", score: 0.1, status: "watching"},
			{name: "completed source", score: 9, status: "completed", requireCompleted: true},
			{name: "unchanged", score: 3, status: "watching", skip: true},
			{name: "absent", score: 7, absent: true, permanent: true},
			{name: "clear missing entry", score: 0, absent: true, skip: true, source: "dango-fullscan:entry"},
			{name: "automatic entry pending", score: 7, absent: true, waiting: true, automatic: true},
			{name: "fullscan entry pending", score: 10, absent: true, waiting: true, source: "dango-fullscan:entry"},
			{name: "playback rating entry pending", score: 10, absent: true, waiting: true, source: "dango-playback-rating:entry"},
			{name: "canonical score replaces remote score only", score: 10, previous: 2, status: "hold", source: "dango-playback-rating:entry"},
			{name: "rating retries after entry appears", score: 10, previous: 2, status: "hold", absent: true, lateEntry: true, source: "dango-fullscan:entry"},
			{name: "completion pending", score: 7, status: "watching", requireCompleted: true, waiting: true},
			{name: "completion entry pending", score: 7, absent: true, requireCompleted: true, waiting: true},
			{name: "rejected write", score: 7, status: "hold", failure: "not_found"},
			{name: "ignored write", score: 7, status: "hold", failure: "ignored"},
			{name: "watch state changed", score: 7, status: "hold", failure: "watch state"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				item := &model.OutboxItem{ID: "rating", MediaType: "rate_" + kind, TargetMediaID: "simkl:123", SeasonNumber: 1}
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
				previous := 3.0
				if tc.previous != 0 {
					previous = tc.previous
				}
				score, writes, progress := previous, 0, 6
				wanted := float64(int(tc.score + 0.5))
				if tc.score > 0 && wanted == 0 {
					wanted = 1
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						bucket, mediaKey := "shows", "show"
						if kind == "anime" {
							bucket = "anime"
						}
						if kind == "movie" {
							bucket, mediaKey = "movies", "movie"
						}
						if r.URL.Path != "/sync/all-items/"+bucket+"/all" {
							t.Errorf("unexpected read %s", r.URL)
						}
						entries := []any{}
						if !tc.absent {
							entries = append(entries, map[string]any{"status": tc.status, "user_rating": score, "watched_episodes_count": progress, mediaKey: map[string]any{"ids": map[string]int{"simkl": 123}}, "seasons": []any{map[string]any{"number": 0, "episodes": []any{map[string]int{"number": 1}}}, map[string]any{"number": 1, "episodes": []any{map[string]int{"number": 6}}}}})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{bucket: entries})
						return
					}
					writes++
					wantedPath := "/sync/ratings"
					if tc.score == 0 {
						wantedPath += "/remove"
					}
					if r.URL.Path != wantedPath {
						t.Errorf("unsafe write %s", r.URL)
					}
					var input gosimkl.RatingsInput
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					entries := input.Shows
					if kind == "anime" {
						entries = input.Anime
					}
					if kind == "movie" {
						entries = input.Movies
					}
					if len(entries) != 1 || entries[0].IDs.PrimaryID() != 123 || entries[0].Rating != wanted || len(entries[0].Episodes) != 0 || entries[0].To != "" {
						t.Errorf("unsafe rating input: %+v", input)
					}
					if tc.failure != "ignored" && tc.failure != "not_found" {
						score = wanted
					}
					if tc.failure == "watch state" {
						progress++
					}
					response := map[string]any{"added": map[string]int{"ratings": 1}}
					if tc.failure == "not_found" {
						response["not_found"] = map[string]any{"shows": []any{map[string]int{"simkl": 123}}}
					}
					_ = json.NewEncoder(w).Encode(response)
				}))
				defer server.Close()
				client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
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
					t.Fatalf("completion must retry, got %v", err)
				}
				if tc.failure != "" && err == nil {
					t.Fatal("unconfirmed rating must fail")
				}
				if !tc.skip && !tc.waiting && !tc.permanent && tc.failure == "" && err != nil {
					t.Fatal(err)
				}
				wantWrites := 1
				if tc.skip || tc.waiting || tc.permanent {
					wantWrites = 0
				}
				if writes != wantWrites {
					t.Fatalf("writes=%d want%d", writes, wantWrites)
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
					if snapshot == nil || snapshot.Before.Score == nil || *snapshot.Before.Score != previous || snapshot.After.Score == nil || *snapshot.After.Score != wanted || snapshot.After.Status != tc.status || snapshot.After.Progress != 6 {
						t.Fatalf("wrong undo snapshot %+v", snapshot)
					}
				} else if snapshot != nil {
					t.Fatalf("skipped rating has snapshot %+v", snapshot)
				}
			})
		}
	}
}

func TestSimklRatingRequiresExactIdentity(t *testing.T) {
	for _, kind := range []string{"anime", "show", "movie"} {
		t.Run(kind, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				t.Errorf("title lookup not allowed for rating: %s", r.URL)
				http.NotFound(w, r)
			}))
			defer server.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
			_, err := (&Dispatcher{}).ratingIDs(context.Background(), client, &model.OutboxItem{MediaType: kind, SeriesTitle: "Ambiguous title"})
			if err == nil || !strings.Contains(err.Error(), "exact") || requests != 0 {
				t.Fatalf("identity resolution=%v requests%d", err, requests)
			}
		})
	}
}

func TestSimklRatingSkipsObsoleteRetryBeforeNetwork(t *testing.T) {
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
	client := gosimkl.NewClient("fixture", gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL))
	if err := (&Dispatcher{db: db}).dispatchRating(ctx, client, &model.OutboxItem{ID: "old", MediaType: "rate_anime", TargetMediaID: "simkl:123"}); !errors.Is(err, outbox.ErrSuperseded) || requests != 0 {
		t.Fatalf("obsolete rating retried: requests=%d err=%v", requests, err)
	}
}
