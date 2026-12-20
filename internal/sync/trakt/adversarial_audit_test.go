package trakt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestTraktAdversarialReleasingAndSpecialEdgeCases(t *testing.T) {
	t.Run("ongoing show with aired episodes 1-3 of 12 stays CURRENT", func(t *testing.T) {
		db, err := database.Open(filepath.Join(t.TempDir(), "trakt-ongoing.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ctx := context.Background()
		now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		future := time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)
		past := now.Add(-24 * time.Hour).Format(time.RFC3339)

		var plays []*gotrakt.HistoryItem
		for ep := 1; ep <= 3; ep++ {
			plays = append(plays, &gotrakt.HistoryItem{
				ID:        int64(ep),
				WatchedAt: now.Add(time.Duration(ep) * time.Minute).Format(time.RFC3339Nano),
				Show:      &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 5555}},
				Episode:   &gotrakt.Episode{Season: 1, Number: ep},
			})
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/shows/5555/seasons":
				episodes := []*gotrakt.Episode{
					{Season: 1, Number: 1, FirstAired: past},
					{Season: 1, Number: 2, FirstAired: past},
					{Season: 1, Number: 3, FirstAired: past},
					{Season: 1, Number: 4, FirstAired: future},
				}
				_ = json.NewEncoder(w).Encode([]*gotrakt.Season{{Number: 1, EpisodeCount: 12, AiredEpisodes: 3, Episodes: episodes}})
			case "/sync/history/shows/5555":
				_ = json.NewEncoder(w).Encode(plays)
			case "/scrobble/stop":
				plays = append(plays, &gotrakt.HistoryItem{
					ID:        99,
					WatchedAt: now.Add(4 * time.Minute).Format(time.RFC3339Nano),
					Show:      &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 5555}},
					Episode:   &gotrakt.Episode{Season: 1, Number: 3},
				})
				_ = json.NewEncoder(w).Encode(map[string]any{"action": "scrobble", "id": 99})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
		d := NewDispatcher(db, nil, server.Client())
		item := &model.OutboxItem{ID: "ongoing-ep3", MediaType: "show", TargetMediaID: "trakt:5555", SeasonNumber: 1, EpisodeNumber: 3}
		if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "src:ep3", WatchedAt: &now}); err != nil {
			t.Fatal(err)
		}
		if err := d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 5555}, false); err != nil {
			t.Fatal(err)
		}
		state, err := db.GetEventStates(ctx, item.ID)
		if err != nil || state == nil {
			t.Fatalf("missing state: %+v err=%v", state, err)
		}
		if state.After.Status == "COMPLETED" || state.After.FinishedAt != nil {
			t.Fatalf("releasing show falsely marked completed: %+v", state.After)
		}
	})

	t.Run("watching Season 0 special preserves completed S01 StartedAt and Status", func(t *testing.T) {
		wanted := make(map[database.TrackerEpisode]bool)
		oct := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
		nov := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		var plays []*gotrakt.HistoryItem
		for ep := 1; ep <= 12; ep++ {
			wanted[database.TrackerEpisode{Season: 1, Number: ep}] = true
			plays = append(plays, &gotrakt.HistoryItem{
				ID:        int64(ep),
				WatchedAt: oct.Add(time.Duration(ep-1) * 24 * time.Hour).Format(time.RFC3339Nano),
				Episode:   &gotrakt.Episode{Season: 1, Number: ep},
			})
		}
		plays = append(plays, &gotrakt.HistoryItem{
			ID:        100,
			WatchedAt: nov.Format(time.RFC3339Nano),
			Episode:   &gotrakt.Episode{Season: 0, Number: 1},
		})
		item := &model.OutboxItem{MediaType: "show", SeasonNumber: 0, EpisodeNumber: 1}
		state := historyEventState(item, plays, wanted)
		if state.Status != "COMPLETED" || state.StartedAt == nil || *state.StartedAt != "2026-10-01" || state.FinishedAt == nil || *state.FinishedAt != "2026-10-12" {
			t.Fatalf("season 0 special corrupted timeline state: %+v", state)
		}
	})

	t.Run("backfill enabled does not expand Season 0 specials", func(t *testing.T) {
		db, err := database.Open(filepath.Join(t.TempDir(), "trakt-s0-backfill.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ctx := context.Background()
		u := &model.User{ID: "u-s0", Username: "us0", Enabled: true}
		if err := db.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveSyncPreferences(ctx, &model.SyncSettings{
			UserID:                   u.ID,
			AutoComplete:             true,
			BackfillPreviousEpisodes: true,
		}, &model.SyncRules{}, nil); err != nil {
			t.Fatal(err)
		}
		var synced []int
		var s0Plays []*gotrakt.HistoryItem
		now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sync/history/shows/7777":
				_ = json.NewEncoder(w).Encode(s0Plays)
			case "/shows/7777/seasons":
				_ = json.NewEncoder(w).Encode([]*gotrakt.Season{{Number: 1, AiredEpisodes: 12, EpisodeCount: 12}})
			case "/sync/history":
				var input gotrakt.SyncItems
				_ = json.NewDecoder(r.Body).Decode(&input)
				for _, s := range input.Shows {
					for _, se := range s.Seasons {
						for _, ep := range se.Episodes {
							synced = append(synced, ep.Number)
							s0Plays = append(s0Plays, &gotrakt.HistoryItem{
								ID:        int64(100 + ep.Number),
								WatchedAt: now.Format(time.RFC3339Nano),
								Show:      &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 7777}},
								Episode:   &gotrakt.Episode{Season: se.Number, Number: ep.Number},
							})
						}
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": len(synced)}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
		d := NewDispatcher(db, nil, server.Client())
		item := &model.OutboxItem{ID: "s0-ep4", UserID: u.ID, MediaType: "show", TargetMediaID: "trakt:7777", SeasonNumber: 0, EpisodeNumber: 4}
		if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "src:s0e4", WatchedAt: &now, Historical: true}); err != nil {
			t.Fatal(err)
		}
		if err := d.dispatchHistoryWithinRange(ctx, client, item, gotrakt.IDs{Trakt: 7777}, true, 1); err != nil {
			t.Fatal(err)
		}
		if len(synced) != 1 || synced[0] != 4 {
			t.Fatalf("expected only S00E04 to sync without special backfill, got %v", synced)
		}
	})

	t.Run("resolveShowIDsWithSuggestions respects RejectedTargets from external lookup", func(t *testing.T) {
		db, err := database.Open(filepath.Join(t.TempDir(), "trakt-reject.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ctx := context.Background()
		u := &model.User{ID: "u-rej", Username: "urej", Enabled: true}
		if err := db.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO user_reviews(id,user_id,source_provider,source_id,target_provider,series_title,season,episode,target_id,candidate_target_id,status) VALUES('rev-1',?,'tvdb','99999','trakt','Twin Title',1,1,'8881','8881','rejected')`, u.ID); err != nil {
			t.Fatal(err)
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/search/tvdb/99999":
				_ = json.NewEncoder(w).Encode([]*gotrakt.SearchResult{
					{Show: &gotrakt.Show{Title: "Wrong Twin", Year: 2020, IDs: gotrakt.IDs{Trakt: 8881}}},
					{Show: &gotrakt.Show{Title: "Right Twin", Year: 2024, IDs: gotrakt.IDs{Trakt: 8882}}},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
		d := NewDispatcher(db, nil, server.Client())
		item := &model.OutboxItem{UserID: u.ID, Tracker: "trakt", MediaType: "show", MediaItemID: "tvdb:99999", SeriesTitle: "Twin Title", SeasonNumber: 1, EpisodeNumber: 1}
		ids, err := d.resolveShowIDsWithSuggestions(ctx, client, item, false)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if ids.Trakt != 8882 {
			t.Fatalf("expected rejected target 8881 to be skipped in favor of 8882, got %d", ids.Trakt)
		}
	})
}
