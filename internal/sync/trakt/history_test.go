package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestTraktHistoryCapturesExactPlaysAndRetriesWithoutDuplicates(t *testing.T) {
	for _, mode := range []string{"scrobble", "backfill", "fallback", "ignored", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			plays := []*gotrakt.HistoryItem{{ID: 50, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: 2, Number: 2}}}
			nextID, writes := int64(100), 0
			add := func(number int) {
				nextID++
				plays = append(plays, &gotrakt.HistoryItem{ID: nextID, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: 2, Number: number}})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/shows/1234/seasons":
					_, _ = w.Write([]byte(`[{"number":2,"aired_episodes":3,"episodes":[{"season":2,"number":1},{"season":2,"number":2},{"season":2,"number":3}]}]`))
				case r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/1234":
					_ = json.NewEncoder(w).Encode(plays)
				case r.Method == http.MethodPost && r.URL.Path == "/scrobble/stop":
					writes++
					if mode == "fallback" {
						w.WriteHeader(http.StatusConflict)
						return
					}
					if mode == "uncertain" {
						add(3)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if mode == "ignored" {
						_, _ = w.Write([]byte(`{"action":"pause","progress":100}`))
						return
					}
					add(3)
					_ = json.NewEncoder(w).Encode(map[string]any{"action": "scrobble", "id": nextID, "progress": 100})
				case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
					writes++
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					if mode != "ignored" {
						for _, show := range input.Shows {
							for _, season := range show.Seasons {
								for _, ep := range season.Episodes {
									add(ep.Number)
								}
							}
						}
					}
					_, _ = w.Write([]byte(`{"added":{"episodes":3},"not_found":{"episodes":[]}}`))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := gotrakt.NewClient("client", gotrakt.WithToken("token"), gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{ID: "event", MediaType: "show", TargetMediaID: "trakt:1234", SeasonNumber: 2, EpisodeNumber: 3}
			err = d.dispatchHistory(context.Background(), client, item, gotrakt.IDs{Trakt: 1234}, mode == "backfill")
			failure := mode == "ignored" || mode == "uncertain"
			if failure != (err != nil) {
				t.Fatalf("error=%v, want failure %t", err, failure)
			}
			snapshot, err := db.GetUndoSnapshot(context.Background(), item.ID)
			wantBefore := []int64(nil)
			if mode == "backfill" {
				wantBefore = []int64{50}
			}
			if err != nil || snapshot == nil || !reflect.DeepEqual(snapshot.Before.HistoryIDs, wantBefore) {
				t.Fatalf("original history not saved: %+v, %v", snapshot, err)
			}
			if failure {
				if snapshot.After.WatchStateComplete {
					t.Fatal("unconfirmed write must not expose Undo")
				}
				if mode == "uncertain" {
					beforeWrites := writes
					if err := d.dispatchHistory(context.Background(), client, item, gotrakt.IDs{Trakt: 1234}, false); err == nil || writes != beforeWrites {
						t.Fatalf("ambiguous retry duplicated history: writes=%d/%d err=%v", writes, beforeWrites, err)
					}
				}
				return
			}
			if !snapshot.After.WatchStateComplete || len(snapshot.After.HistoryIDs) <= len(snapshot.Before.HistoryIDs) {
				t.Fatalf("confirmed IDs missing: %+v", snapshot.After)
			}
			beforeWrites := writes
			if err := d.dispatchHistory(context.Background(), client, item, gotrakt.IDs{Trakt: 1234}, mode == "backfill"); err != nil || writes != beforeWrites {
				t.Fatalf("confirmed retry duplicated plays: writes=%d/%d err=%v", writes, beforeWrites, err)
			}
			original, _ := db.GetUndoSnapshot(context.Background(), item.ID)
			if !reflect.DeepEqual(original.Before.HistoryIDs, wantBefore) {
				t.Fatal("retry replaced original history")
			}
		})
	}
}

func TestTraktReadHistoryFiltersCatalogAndRejectsMissingIdentity(t *testing.T) {
	for _, body := range []string{
		`[{"id":1,"show":{"ids":{"trakt":999}},"episode":{"season":1,"number":1}},{"id":2,"show":{"ids":{"trakt":1234}},"episode":{"season":1,"number":1}}]`,
		`[{"id":1,"episode":{"season":1,"number":1}}]`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
		state, err := ReadHistory(context.Background(), client, &model.OutboxItem{TargetMediaID: "trakt:1234"}, []database.TrackerEpisode{{Season: 1, Number: 1}})
		server.Close()
		if len(body) > 100 {
			if err != nil || !reflect.DeepEqual(state.HistoryIDs, []int64{2}) {
				t.Fatalf("foreign history was accepted: %+v, %v", state, err)
			}
		} else if err == nil {
			t.Fatal("missing identity accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ReadHistory(ctx, gotrakt.NewClient("client"), &model.OutboxItem{TargetMediaID: "trakt:1234"}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

func TestTraktSingleEpisodeRetryDestinationMismatch(t *testing.T) {
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sync/history/shows/1234" || r.URL.Path == "/sync/history/shows/1235" {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		if r.Method == http.MethodPost {
			writes++
			_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": 1}})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "single_mismatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	_ = db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"})
	d := NewDispatcher(db, nil, server.Client(), gotrakt.WithBaseURL(server.URL))

	item := &model.OutboxItem{
		ID:            "single-event",
		UserID:        "user",
		Tracker:       "trakt",
		MediaType:     "show",
		MediaItemID:   "tvdb:100",
		TargetMediaID: "trakt:1234",
		SeriesTitle:   "Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}
	_ = db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "plex:single:1"})
	_ = db.SaveUndoSnapshot(ctx, database.UndoSnapshot{
		EventID:       item.ID,
		TargetMediaID: "trakt:1234",
		Before:        database.TrackerState{WatchStateComplete: true},
	})

	// Retry directed to trakt:1235 must be rejected
	item.TargetMediaID = "trakt:1235"
	client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
	err = d.dispatchHistoryWithinRange(ctx, client, item, gotrakt.IDs{Trakt: 1235}, false, 1)
	if err == nil {
		t.Fatal("retry with changed destination must fail")
	}
	if writes != 0 {
		t.Fatalf("must not write to changed destination: writes=%d", writes)
	}
	snapshot, _ := db.GetUndoSnapshot(ctx, item.ID)
	if snapshot.TargetMediaID != "trakt:1234" {
		t.Fatalf("snapshot target was modified: %s", snapshot.TargetMediaID)
	}
}

func TestTraktBackfillDeduplicatedCurrentEpisodeSupersedesInsteadOfDLQ(t *testing.T) {
	for _, tc := range []struct {
		name           string
		initialWatched []int
		addStatus      int
		wantSuperseded bool
		wantErr        bool
		wantSent       []int
	}{
		{name: "already_watched_deduplicated", initialWatched: []int{1, 2, 3}, addStatus: http.StatusOK, wantSuperseded: true, wantSent: []int{3}},
		{name: "already_watched_conflict", initialWatched: []int{1, 2, 3}, addStatus: http.StatusConflict, wantSuperseded: true, wantSent: []int{3}},
		{name: "missing_current_ignored_still_fails", initialWatched: []int{1, 2}, addStatus: http.StatusOK, wantErr: true, wantSent: []int{3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "dedup.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			_ = db.CreateUser(ctx, &model.User{ID: "u1", Username: "u1", PasswordHash: "fixture"})
			var plays []*gotrakt.HistoryItem
			for i, ep := range tc.initialWatched {
				plays = append(plays, &gotrakt.HistoryItem{
					ID:      int64(50 + i),
					Show:    &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}},
					Episode: &gotrakt.Episode{Season: 1, Number: ep},
				})
			}
			var sent []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/1234":
					_ = json.NewEncoder(w).Encode(plays)
				case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					for _, show := range input.Shows {
						for _, season := range show.Seasons {
							for _, ep := range season.Episodes {
								sent = append(sent, ep.Number)
							}
						}
					}
					if tc.addStatus != http.StatusOK {
						w.WriteHeader(tc.addStatus)
						_, _ = w.Write([]byte(`{"error":"conflict"}`))
						return
					}
					_, _ = w.Write([]byte(`{"added":{"episodes":0},"not_found":{"episodes":[]}}`))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := gotrakt.NewClient("client", gotrakt.WithToken("token"), gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{ID: "ev-dedup", UserID: "u1", MediaType: "show", TargetMediaID: "trakt:1234", SeasonNumber: 1, EpisodeNumber: 3}
			err = d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 1234}, true)
			if !reflect.DeepEqual(sent, tc.wantSent) {
				t.Fatalf("sent episodes=%v, want %v", sent, tc.wantSent)
			}
			if tc.wantSuperseded && !errors.Is(err, outbox.ErrSuperseded) {
				t.Fatalf("expected ErrSuperseded, got %v", err)
			}
			if tc.wantErr && (err == nil || errors.Is(err, outbox.ErrSuperseded)) {
				t.Fatalf("expected hard error, got %v", err)
			}
		})
	}
}
