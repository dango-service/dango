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
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestHistoricalObservationsPreserveExistingPlaysAndLiveRewatches(t *testing.T) {
	for _, mode := range []string{"historical_episode", "historical_movie", "historical_missing", "historical_missing_movie", "historical_backfill", "live_rewatch", "live_existing_id", "live_conflict"} {
		t.Run(mode, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "observation.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			movie := mode == "historical_movie" || mode == "historical_missing_movie"
			plays := []*gotrakt.HistoryItem{{ID: 50, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: 1, Number: 2}}}
			if movie {
				plays[0] = &gotrakt.HistoryItem{ID: 50, Movie: &gotrakt.Movie{IDs: gotrakt.IDs{Trakt: 1234}}}
			}
			if mode == "historical_missing_movie" {
				plays = nil
			}
			nextID, writes := int64(100), 0
			added := []int{}
			observedAt := time.Date(2021, 4, 5, 20, 30, 0, 0, time.UTC)
			add := func(number int) {
				nextID++
				added = append(added, number)
				play := &gotrakt.HistoryItem{ID: nextID, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: 1, Number: number}}
				if movie {
					play = &gotrakt.HistoryItem{ID: nextID, Movie: &gotrakt.Movie{IDs: gotrakt.IDs{Trakt: 1234}}}
				}
				plays = append(plays, play)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet:
					_ = json.NewEncoder(w).Encode(plays)
				case r.URL.Path == "/scrobble/stop":
					writes++
					if mode == "live_existing_id" {
						_, _ = w.Write([]byte(`{"action":"scrobble","id":50}`))
						return
					}
					if mode == "live_conflict" {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{}`))
						return
					}
					if mode != "live_rewatch" {
						t.Error("historical observations must not scrobble an old play as watched now")
					}
					add(2)
					_ = json.NewEncoder(w).Encode(map[string]any{"action": "scrobble", "id": nextID, "progress": 100})
				case r.URL.Path == "/sync/history":
					writes++
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					for _, movie := range input.Movies {
						if movie.WatchedAt != observedAt.Format(time.RFC3339Nano) {
							t.Errorf("original movie watch timestamp lost: got %q", movie.WatchedAt)
						}
						add(0)
					}
					for _, show := range input.Shows {
						for _, season := range show.Seasons {
							for _, episode := range season.Episodes {
								if episode.WatchedAt != observedAt.Format(time.RFC3339Nano) {
									t.Errorf("original watch timestamp lost: got %q", episode.WatchedAt)
								}
								add(episode.Number)
							}
						}
					}
					_, _ = w.Write([]byte(`{"added":{"episodes":2},"not_found":{"episodes":[]}}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
			}))
			defer server.Close()
			client := gotrakt.NewClient("client", gotrakt.WithToken("token"), gotrakt.WithHTTPClient(server.Client()), gotrakt.WithBaseURL(server.URL))
			item := &model.OutboxItem{ID: "event", MediaType: "show", TargetMediaID: "trakt:1234", SeasonNumber: 1, EpisodeNumber: 2}
			if movie {
				item.MediaType = "movie"
			}
			if mode == "historical_missing" || mode == "historical_backfill" {
				item.EpisodeNumber = 3
			}
			live := mode == "live_rewatch" || mode == "live_existing_id" || mode == "live_conflict"
			if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "plex:stable-play", WatchedAt: &observedAt, Historical: !live}); err != nil {
				t.Fatal(err)
			}
			d := NewDispatcher(db, nil, server.Client())
			backfill := mode == "historical_backfill"
			err = d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 1234}, backfill)
			if mode == "live_existing_id" || mode == "live_conflict" {
				if !errors.Is(err, outbox.ErrSuperseded) || writes != 1 || len(plays) != 1 {
					t.Fatalf("duplicate scrobble: err=%v writes=%d plays=%d", err, writes, len(plays))
				}
				return
			}
			if mode == "historical_episode" || mode == "historical_movie" {
				if !errors.Is(err, outbox.ErrSuperseded) || writes != 0 || len(plays) != 1 {
					t.Fatalf("old watched item was duplicated: err=%v writes=%d history=%+v", err, writes, plays)
				}
				return
			}
			wantAdded := []int{3}
			if backfill {
				wantAdded = []int{1, 3}
			} else if mode == "live_rewatch" {
				wantAdded = []int{2}
			} else if movie {
				wantAdded = []int{0}
			}
			if err != nil || writes != 1 || !reflect.DeepEqual(added, wantAdded) || !movie && plays[0].ID != 50 {
				t.Fatalf("wrong history changes: err=%v writes=%d episodes=%v want=%v", err, writes, added, wantAdded)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || !snapshot.After.WatchStateComplete || len(historyDifference(snapshot.After.HistoryIDs, snapshot.Before.HistoryIDs)) != len(wantAdded) {
				t.Fatalf("confirmed undo delta missing: snapshot=%+v err=%v", snapshot, err)
			}
			if err := d.dispatchHistory(ctx, client, item, gotrakt.IDs{Trakt: 1234}, backfill); err != nil || writes != 1 {
				t.Fatalf("retry duplicated historical play: err=%v writes=%d", err, writes)
			}
		})
	}
}
