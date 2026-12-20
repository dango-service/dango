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

func TestTraktPersistsFullTimelineStateWithoutWideningUndo(t *testing.T) {
	for _, mode := range []string{"new_complete", "finish", "delayed_finish", "rewatch_start", "rewatch_finish", "gap"} {
		t.Run(mode, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "timeline.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			old := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
			newStart := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
			observed := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
			var plays []*gotrakt.HistoryItem
			nextID := int64(100)
			add := func(number int, at time.Time) {
				nextID++
				plays = append(plays, &gotrakt.HistoryItem{ID: nextID, WatchedAt: at.Format(time.RFC3339Nano), Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: 1, Number: number}})
			}
			if mode == "finish" || mode == "delayed_finish" || mode == "rewatch_start" || mode == "rewatch_finish" {
				last := 13
				if mode == "finish" || mode == "delayed_finish" {
					last = 12
				}
				for ep := 1; ep <= last; ep++ {
					add(ep, old.Add(time.Duration(ep-1)*24*time.Hour))
				}
			}
			if mode == "rewatch_finish" {
				for ep := 1; ep <= 12; ep++ {
					add(ep, newStart.Add(time.Duration(ep-1)*time.Minute))
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sync/history/shows/1234":
					_ = json.NewEncoder(w).Encode(plays)
				case "/shows/1234/seasons":
					var episodes []*gotrakt.Episode
					for ep := 1; ep <= 13; ep++ {
						episodes = append(episodes, &gotrakt.Episode{Season: 1, Number: ep})
					}
					_ = json.NewEncoder(w).Encode([]*gotrakt.Season{{Number: 1, AiredEpisodes: 13, Episodes: episodes}})
				case "/scrobble/stop":
					var input gotrakt.ScrobbleInput
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					add(input.Episode.Number, observed)
					_ = json.NewEncoder(w).Encode(map[string]any{"action": "scrobble", "id": nextID, "progress": 100})
				case "/sync/history":
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					for _, show := range input.Shows {
						for _, season := range show.Seasons {
							for _, ep := range season.Episodes {
								at, _ := time.Parse(time.RFC3339Nano, ep.WatchedAt)
								add(ep.Number, at)
							}
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": 13}})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := gotrakt.NewClient("client", gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{ID: "event", MediaType: "show", TargetMediaID: "trakt:1234", SeasonNumber: 1, EpisodeNumber: 13}
			if mode == "rewatch_start" {
				item.EpisodeNumber = 1
			}
			queuedDate := observed
			if mode == "delayed_finish" {
				queuedDate = observed.Add(-48 * time.Hour)
			}
			if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "source:actual-play", WatchedAt: &queuedDate, Historical: mode == "new_complete"}); err != nil {
				t.Fatal(err)
			}
			if err := d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 1234}, mode == "new_complete"); err != nil {
				t.Fatal(err)
			}
			state, err := db.GetEventStates(ctx, item.ID)
			if err != nil || state == nil {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			snapshot, _ := db.GetUndoSnapshot(ctx, item.ID)
			if mode == "finish" && (state.Before.Progress != 12 || snapshot.Before.Progress != 0) {
				t.Fatalf("display should include previous episodes while Undo stays scoped: display=%+v undo=%+v", state.Before, snapshot.Before)
			}
			switch mode {
			case "rewatch_start":
				if state.Before.Status != "COMPLETED" || state.After.Status != "REPEATING" || state.After.Progress != 1 || state.After.Repeats != 0 || state.After.FinishedAt != nil || state.After.StartedAt == nil || *state.After.StartedAt != "2026-11-19" {
					t.Fatalf("rewatch dates/status missing: %+v -> %+v", state.Before, state.After)
				}
			case "gap":
				if state.After.Status == "COMPLETED" || state.After.FinishedAt != nil {
					t.Fatalf("last episode alone does not prove completion: %+v", state.After)
				}
			default:
				if state.After.Status != "COMPLETED" || state.After.Progress != 13 || state.After.StartedAt == nil || state.After.FinishedAt == nil || *state.After.FinishedAt != "2026-11-19" {
					t.Fatalf("full completion state missing: %+v", state.After)
				}
				if mode == "rewatch_finish" && (state.Before.Status != "REPEATING" || state.After.Repeats != 1 || *state.After.StartedAt != "2026-11-18") {
					t.Fatalf("rewatch completion count/date lost: %+v -> %+v", state.Before, state.After)
				}
			}
			before := state.Before
			if err := d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 1234}, mode == "new_complete"); err != nil {
				t.Fatal(err)
			}
			state, _ = db.GetEventStates(ctx, item.ID)
			if state.Before.Status != before.Status || state.Before.Progress != before.Progress {
				t.Fatal("a retry replaced the original before state")
			}
			originalAfter := state.After
			add(1, observed.Add(24*time.Hour)) // A later unrelated viewing.
			if err := d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 1234}, mode == "new_complete"); err != nil {
				t.Fatal(err)
			}
			state, _ = db.GetEventStates(ctx, item.ID)
			if state.After.Status != originalAfter.Status || state.After.Progress != originalAfter.Progress || state.After.Repeats != originalAfter.Repeats {
				t.Fatal("a later viewing rewrote the saved after state of an older sync")
			}
		})
	}
}

func TestTraktReplayingAnIntermediateEpisodeDoesNotChangeFinishDate(t *testing.T) {
	item := &model.OutboxItem{MediaType: "show", SeasonNumber: 1, EpisodeNumber: 5}
	wanted := make(map[database.TrackerEpisode]bool)
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	var plays []*gotrakt.HistoryItem
	for ep := 1; ep <= 13; ep++ {
		wanted[database.TrackerEpisode{Season: 1, Number: ep}] = true
		plays = append(plays, &gotrakt.HistoryItem{ID: int64(ep), WatchedAt: start.Add(time.Duration(ep-1) * 24 * time.Hour).Format(time.RFC3339Nano), Episode: &gotrakt.Episode{Season: 1, Number: ep}})
	}
	before := historyEventState(item, plays, wanted)
	plays = append(plays, &gotrakt.HistoryItem{ID: 100, WatchedAt: start.Add(40 * 24 * time.Hour).Format(time.RFC3339Nano), Episode: &gotrakt.Episode{Season: 1, Number: 5}})
	after := historyEventState(item, plays, wanted)
	if before.FinishedAt == nil || after.FinishedAt == nil || *before.FinishedAt != *after.FinishedAt || *after.FinishedAt != "2026-10-13" {
		t.Fatalf("intermediate replay changed completion date: %+v -> %+v", before, after)
	}
}
