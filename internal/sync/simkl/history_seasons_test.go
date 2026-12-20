package simkl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestSimklTVHistoryKeepsSeasonCoordinates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		season   int
		backfill bool
		ignored  bool
		added    []int
	}{
		{name: "S2 backfill", season: 2, backfill: true, added: []int{4, 5, 6}},
		{name: "S2 single episode", season: 2, added: []int{6}},
		{name: "specials", season: 0, added: []int{6}},
		{name: "ignored write remains unconfirmed", season: 2, backfill: true, ignored: true, added: []int{4, 5, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "seasons.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "hash"}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: "user", BackfillPreviousEpisodes: tc.backfill}); err != nil {
				t.Fatal(err)
			}
			watched := make(map[database.TrackerEpisode]bool)
			for number := 1; number <= 12; number++ {
				watched[database.TrackerEpisode{Season: 1, Number: number}] = true
			}
			for number := 1; number <= 3; number++ {
				watched[database.TrackerEpisode{Season: 2, Number: number}] = true
			}
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet && r.URL.Path == "/sync/all-items/shows/all" {
					seasons := make(map[int][]map[string]int)
					for episode := range watched {
						seasons[episode.Season] = append(seasons[episode.Season], map[string]int{"number": episode.Number})
					}
					rows := []any{}
					for season, episodes := range seasons {
						rows = append(rows, map[string]any{"number": season, "episodes": episodes})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"shows": []any{map[string]any{
						"status": "watching", "watched_episodes_count": len(watched),
						"show": map[string]any{"ids": map[string]int{"simkl": 1732120}}, "seasons": rows,
					}}})
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/sync/history" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				writes++
				var input gosimkl.HistoryInput
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Shows) != 1 {
					t.Errorf("invalid TV history request: %+v, %v", input, err)
					http.Error(w, "invalid history", http.StatusBadRequest)
					return
				}
				show := input.Shows[0]
				if show.IDs.PrimaryID() != 1732120 || len(show.Episodes) != 0 || len(show.Seasons) != 1 || show.Seasons[0].Number != tc.season {
					t.Errorf("TV history must select season %d explicitly: %+v", tc.season, show)
					http.Error(w, "wrong season", http.StatusBadRequest)
					return
				}
				season := show.Seasons[0]
				if len(season.Episodes) != len(tc.added) {
					t.Errorf("wrong episode delta: %+v", season.Episodes)
				}
				for i, episode := range season.Episodes {
					if i >= len(tc.added) || episode.Number != tc.added[i] || episode.Season != 0 {
						t.Errorf("wrong episode in season %d: %+v", season.Number, episode)
					}
					if !tc.ignored {
						watched[database.TrackerEpisode{Season: season.Number, Number: episode.Number}] = true
					}
				}
				_, _ = fmt.Fprintf(w, `{"added":{"episodes":%d}}`, len(season.Episodes))
			}))
			defer server.Close()
			client := gosimkl.NewClient("client", gosimkl.WithToken("token"), gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL))
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{ID: "event", UserID: "user", MediaType: "show", TargetMediaID: "simkl:1732120", SeasonNumber: tc.season, EpisodeNumber: 6}
			err = d.dispatchHistory(ctx, client, item, gosimkl.IDs{Simkl: 1732120})
			if tc.ignored {
				if err == nil || !strings.Contains(err.Error(), "exactly the requested episode changes") {
					t.Fatalf("ignored history must fail verification: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || snapshot.Before.Progress != 15 || len(snapshot.Before.Episodes) != 15 {
				t.Fatalf("original full-series history must be preserved for undo: %+v, %v", snapshot, err)
			}
			if tc.ignored {
				if len(watched) != 15 || snapshot.After.WatchStateComplete {
					t.Fatalf("ignored write must not be recorded as a confirmed change: %+v", snapshot)
				}
				return
			}
			if !snapshot.After.WatchStateComplete || len(snapshot.After.Episodes) != 15+len(tc.added) || !snapshot.After.EpisodeWatched {
				t.Fatalf("season-specific additions were not confirmed: %+v", snapshot.After)
			}
			for _, episode := range snapshot.Before.Episodes {
				if !watched[episode] {
					t.Fatalf("sync changed previous history: %+v", episode)
				}
			}
			if err := d.dispatchHistory(ctx, client, item, gosimkl.IDs{Simkl: 1732120}); err != nil || writes != 1 {
				t.Fatalf("confirmed retry must not write again: writes=%d err=%v", writes, err)
			}
		})
	}
}
