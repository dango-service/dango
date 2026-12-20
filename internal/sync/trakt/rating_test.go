package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestTraktRatingOnlyNeverWritesHistory(t *testing.T) {
	for _, kind := range []string{"anime", "show", "movie"} {
		for _, tc := range []struct {
			name    string
			score   float64
			want    int
			failure string
			skip    bool
		}{
			{name: "rounded", score: 7.5, want: 8},
			{name: "small positive", score: 0.1, want: 1},
			{name: "clear", score: 0, want: 0},
			{name: "unchanged", score: 3, want: 3, skip: true},
			{name: "ignored", score: 7, want: 7, failure: "ignored"},
			{name: "rejected", score: 7, want: 7, failure: "not_found"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				item := &model.OutboxItem{ID: "rating", MediaType: "rate_" + kind, TargetMediaID: "trakt:123"}
				if err := db.SaveRatingChange(ctx, item.ID, tc.score, false); err != nil {
					t.Fatal(err)
				}
				if err := db.SaveLibraryRatingEdit(ctx, item.ID, "group", "library", nil); err != nil {
					t.Fatal(err)
				}
				score, writes := 3, 0
				bucket := "shows"
				responseKind := "show"
				if kind == "movie" {
					bucket = "movies"
					responseKind = "movie"
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						if r.URL.Path != "/sync/ratings/"+bucket {
							t.Errorf("unexpected read: %s", r.URL)
						}
						entries := []any{}
						if score > 0 {
							entries = append(entries, map[string]any{"rating": score, responseKind: map[string]any{"ids": map[string]int{"trakt": 123}}})
						}
						_ = json.NewEncoder(w).Encode(entries)
						return
					}
					writes++
					wantPath := "/sync/ratings"
					if tc.score == 0 {
						wantPath += "/remove"
					}
					if r.URL.Path != wantPath {
						t.Errorf("unsafe write: %s", r.URL)
					}
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					if kind == "movie" {
						if len(input.Movies) != 1 || input.Movies[0].IDs.Trakt != 123 || input.Movies[0].Rating != tc.want {
							t.Errorf("wrong movie rating %+v", input)
						}
					} else if len(input.Shows) != 1 || input.Shows[0].IDs.Trakt != 123 || input.Shows[0].Rating != tc.want || len(input.Shows[0].Seasons) > 0 {
						t.Errorf("unsafe show rating %+v", input)
					}
					if tc.failure == "" {
						score = tc.want
					}
					response := map[string]any{"added": map[string]int{bucket: 1}}
					if tc.failure == "not_found" {
						response["not_found"] = map[string]any{bucket: []any{map[string]any{"ids": map[string]int{"trakt": 123}}}}
					}
					_ = json.NewEncoder(w).Encode(response)
				}))
				defer server.Close()
				client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(server.URL), gotrakt.WithHTTPClient(server.Client()))
				err = (&Dispatcher{db: db}).dispatchRating(ctx, client, item)
				if tc.skip && !errors.Is(err, outbox.ErrSuperseded) {
					t.Fatalf("expected skip, got %v", err)
				}
				if tc.failure != "" && err == nil {
					t.Fatal("unconfirmed rating must fail")
				}
				if !tc.skip && tc.failure == "" && err != nil {
					t.Fatal(err)
				}
				wantWrites := 1
				if tc.skip {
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
				if wantWrites == 1 && (snapshot == nil || snapshot.Before.Score == nil || *snapshot.Before.Score != 3 || snapshot.After.Score == nil || *snapshot.After.Score != float64(tc.want)) {
					t.Fatalf("wrong undo snapshot %+v", snapshot)
				}
			})
		}
	}
}

func TestTraktSourceRatingWaitsForActualCompletion(t *testing.T) {
	for _, kind := range []string{"show", "movie"} {
		for _, completed := range []bool{false, true} {
			name := kind + "/pending"
			if completed {
				name = kind + "/completed"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				item := &model.OutboxItem{ID: "rating", MediaType: "rate_" + kind, TargetMediaID: "trakt:123"}
				if err := db.SaveRatingChange(ctx, item.ID, 7, true); err != nil {
					t.Fatal(err)
				}
				if err := db.SaveLibraryRatingEdit(ctx, item.ID, "group", "library", nil); err != nil {
					t.Fatal(err)
				}
				score, writes := 0, 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/shows/123":
						_ = json.NewEncoder(w).Encode(map[string]any{"status": "ended", "aired_episodes": 1})
					case "/shows/123/seasons":
						_ = json.NewEncoder(w).Encode([]any{map[string]any{"number": 1, "episodes": []any{map[string]int{"season": 1, "number": 1}}}})
					case "/sync/history/movies", "/sync/history/episodes":
						entries := []any{}
						if completed {
							entry := map[string]any{kind: map[string]any{"ids": map[string]int{"trakt": 123}}}
							if kind == "show" {
								entry["episode"] = map[string]int{"season": 1, "number": 1}
							}
							entries = append(entries, entry)
						}
						_ = json.NewEncoder(w).Encode(entries)
					case "/sync/ratings/shows", "/sync/ratings/movies":
						entries := []any{}
						if score > 0 {
							entries = append(entries, map[string]any{"rating": score, kind: map[string]any{"ids": map[string]int{"trakt": 123}}})
						}
						_ = json.NewEncoder(w).Encode(entries)
					case "/sync/ratings":
						writes++
						score = 7
						_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"ratings": 1}})
					default:
						t.Errorf("unexpected completion request %s", r.URL)
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(server.URL), gotrakt.WithHTTPClient(server.Client()))
				err = (&Dispatcher{db: db}).dispatchRating(ctx, client, item)
				if completed && (err != nil || writes != 1) {
					t.Fatalf("completed target rating: writes=%d err=%v", writes, err)
				}
				if !completed && (err == nil || errors.Is(err, outbox.ErrSuperseded) || writes != 0) {
					t.Fatalf("pending target must retry without write: writes=%d err=%v", writes, err)
				}
			})
		}
	}
}

func TestTraktRatingDoesNotSearchByTitle(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		t.Errorf("unsafe title search %s", r.URL)
		http.NotFound(w, r)
	}))
	defer server.Close()
	client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(server.URL), gotrakt.WithHTTPClient(server.Client()))
	if _, err := exactRatingIDs(context.Background(), client, &model.OutboxItem{MediaType: "show", SeriesTitle: "Ambiguous"}); err == nil || requests != 0 {
		t.Fatalf("missing exact identity: %v requests%d", err, requests)
	}
}

func TestTraktRatingSkipsObsoleteRetryBeforeNetwork(t *testing.T) {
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
	client := gotrakt.NewClient("fixture", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
	if err := (&Dispatcher{db: db}).dispatchRating(ctx, client, &model.OutboxItem{ID: "old", MediaType: "rate_show", TargetMediaID: "trakt:123"}); !errors.Is(err, outbox.ErrSuperseded) || requests != 0 {
		t.Fatalf("obsolete rating retried: requests=%d err=%v", requests, err)
	}
}
