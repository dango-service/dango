package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestLOTMAnimeSpecialsKeepNativeSeasonInLiveAndBatch(t *testing.T) {
	for _, batchMode := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "batch"}[batchMode], func(t *testing.T) {
			d, item := identityFixture(t, `{"tvdb_show:464419:s0":{"simkl:2823778":{"18-20":"18-20"},"mal:999":{"18-20":"1-3"}}}`)
			ctx := context.Background()
			item.ID = "lotm-specials"
			item.MediaItemID = "tvdb:464419"
			item.TargetMediaID = "simkl:2823778"
			item.SeasonNumber = 0
			item.EpisodeNumber = 20
			if err := d.db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: item.UserID, BackfillPreviousEpisodes: true}); err != nil {
				t.Fatal(err)
			}
			if batchMode {
				if err := d.db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{{Season: 0, Number: 18}, {Season: 0, Number: 19}, {Season: 0, Number: 20}}); err != nil {
					t.Fatal(err)
				}
			}
			watched := map[int]bool{1: true}
			writes := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/sync/all-items/anime/all" {
					regular := []any{}
					special := []any{}
					for i := 1; i <= 13; i++ {
						regular = append(regular, map[string]int{"number": i})
					}
					for n := range watched {
						special = append(special, map[string]int{"number": n})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{"status": "completed", "user_rating": 10, "watched_episodes_count": 13, "show": map[string]any{"ids": map[string]int{"simkl": 2823778}}, "seasons": []any{map[string]any{"number": 1, "episodes": regular}, map[string]any{"number": 0, "episodes": special}}}}})
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/sync/history" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.Error(w, "unexpected", 400)
					return
				}
				var input gosimkl.HistoryInput
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Fatal(err)
				}
				if len(input.Anime) != 1 || len(input.Anime[0].Episodes) != 0 || len(input.Anime[0].Seasons) != 1 || input.Anime[0].Seasons[0].Number != 0 {
					t.Fatalf("specials lost explicit season zero: %+v", input)
				}
				want := 1
				if batchMode {
					want = 3
				}
				if len(input.Anime[0].Seasons[0].Episodes) != want {
					t.Fatal("special sync backfilled unrelated specials")
				}
				for _, ep := range input.Anime[0].Seasons[0].Episodes {
					if ep.Number < 18 || ep.Number > 20 {
						t.Fatalf("unselected special %d", ep.Number)
					}
					watched[ep.Number] = true
				}
				writes++
				_, _ = w.Write([]byte(`{"added":{"episodes":3}}`))
			}))
			defer remote.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
			if err := d.dispatchWithClient(ctx, client, item, nil); err != nil {
				t.Fatal(err)
			}
			snapshot, err := d.db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || !snapshot.After.WatchStateComplete || !snapshot.After.EpisodeWatched || snapshot.After.Progress != 13 || *snapshot.After.Score != 10 {
				t.Fatalf("invalid special snapshot %+v %v", snapshot, err)
			}
			if err := d.dispatchWithClient(ctx, client, item, nil); err != nil || writes != 1 {
				t.Fatalf("retry duplicated write: writes=%d err=%v", writes, err)
			}
		})
	}
}

func TestMovieTVDBRedirectCollisionRepairsAsSeparateOperation(t *testing.T) {
	for _, review := range []bool{false, true} {
		t.Run(map[bool]string{false: "confident_movie", true: "review_movie"}[review], func(t *testing.T) {
			d, item := identityFixture(t, `{}`)
			ctx := context.Background()
			item.ID = "wrong-movie-event"
			item.Tracker = "simkl"
			item.IdempotencyKey = "plex:movie-occurrence"
			item.MediaType = "movie"
			item.MediaItemID = "tvdb:346729"
			item.TargetMediaID = "simkl:811270"
			item.SeriesTitle = "Project Hail Mary"
			item.Year = 2026
			item.SeasonNumber = 1
			item.EpisodeNumber = 1
			if err := outbox.NewRepository(d.db.SQLDB()).Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			date := time.Date(2026, 11, 26, 16, 25, 34, 0, time.UTC)
			if err := d.db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "original-movie-playback", WatchedAt: &date, Historical: true}); err != nil {
				t.Fatal(err)
			}
			before := database.TrackerState{WatchStateComplete: true}
			if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before}); err != nil {
				t.Fatal(err)
			}
			if err := d.db.SaveAutomaticIdentity(ctx, &model.AutomaticIdentity{UserID: item.UserID, SourceProvider: "tvdb", SourceID: "346729", MediaType: "movie", SourceSeason: 1, TargetProvider: "simkl", TargetID: "811270"}); err != nil {
				t.Fatal(err)
			}
			if review {
				if err := d.db.SaveSyncRules(ctx, item.UserID, &model.SyncRules{SearchFallbackThreshold: -1}); err != nil {
					t.Fatal(err)
				}
			}
			watched := false
			writes := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/search/id":
					_, _ = w.Write([]byte(`[{"type":"tv","title":"Doo Talkin' to Me?","ids":{"simkl":811270}}]`))
				case "/redirect":
					w.Header().Set("Location", "/tv/811270/doo-talkin-to-me")
					w.WriteHeader(301)
				case "/search/movie":
					_, _ = w.Write([]byte(`[{"type":"movie","title":"Project Hail Mary","year":2026,"ids":{"simkl":1306562}}]`))
				case "/sync/all-items/movies/all":
					entries := []any{}
					if watched {
						entries = append(entries, map[string]any{"status": "completed", "movie": map[string]any{"ids": map[string]int{"simkl": 1306562}}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"movies": entries})
				case "/sync/history":
					var input gosimkl.HistoryInput
					_ = json.NewDecoder(r.Body).Decode(&input)
					if len(input.Movies) != 1 || input.Movies[0].IDs.PrimaryID() != 1306562 || len(input.Movies[0].Episodes) > 0 || len(input.Movies[0].Seasons) > 0 {
						t.Fatalf("movie sent to wrong catalog: %+v", input)
					}
					writes++
					watched = true
					_, _ = w.Write([]byte(`{"added":{"movies":1}}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.Error(w, "unexpected", 400)
				}
			}))
			defer remote.Close()
			httpClient := remote.Client()
			httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(httpClient))
			if _, err := d.db.SQLDB().ExecContext(ctx, `CREATE TRIGGER repair_observation_failure BEFORE INSERT ON sync_playback_observations WHEN NEW.event_id<>'wrong-movie-event' BEGIN SELECT RAISE(ABORT,'repair observation denied'); END`); err != nil {
				t.Fatal(err)
			}
			if err := d.dispatchWithClient(ctx, client, item, nil); err == nil || errors.Is(err, outbox.ErrSuperseded) {
				t.Fatalf("persistence failure did not remain retryable: %v", err)
			}
			var rows int
			if err := d.db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox`).Scan(&rows); err != nil || rows != 1 || writes != 0 {
				t.Fatalf("repair was not atomic: rows=%d writes=%d %v", rows, writes, err)
			}
			if _, err := d.db.SQLDB().ExecContext(ctx, `DROP TRIGGER repair_observation_failure`); err != nil {
				t.Fatal(err)
			}
			if err := d.dispatchWithClient(ctx, client, item, nil); !errors.Is(err, outbox.ErrSuperseded) {
				t.Fatalf("original operation not preserved: %v", err)
			}
			if err := d.dispatchWithClient(ctx, client, item, nil); !errors.Is(err, outbox.ErrSuperseded) {
				t.Fatalf("repair retry failed: %v", err)
			}
			if err := outbox.NewRepository(d.db.SQLDB()).MarkSuperseded(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
			var childID, key, status string
			if err := d.db.SQLDB().QueryRowContext(ctx, `SELECT id,idempotency_key,status FROM sync_outbox WHERE id<>?`, item.ID).Scan(&childID, &key, &status); err != nil {
				t.Fatal(err)
			}
			if review {
				if status != "review" {
					t.Fatal(status)
				}
				var scope string
				if err := d.db.SQLDB().QueryRowContext(ctx, `SELECT source_scope FROM user_reviews WHERE status='pending'`).Scan(&scope); err != nil {
					t.Fatal(err)
				}
				var meta map[string]any
				_ = json.Unmarshal([]byte(scope), &meta)
				if meta["idempotency_key"] != key {
					t.Fatal("review still resumes immutable original event")
				}
				if err := d.db.CreateOverride(ctx, &model.OverrideRule{UserID: item.UserID, SourceProvider: "tvdb", SourceID: "346729", SourceScope: `{"media_type":"movie","source_season":1}`, TargetProvider: "simkl", TargetID: "1306562"}); err != nil {
					t.Fatal(err)
				}
				if resumed, err := d.db.ResumeApprovedReview(ctx, item.UserID, "simkl", key, "simkl:1306562"); err != nil || !resumed {
					t.Fatalf("review did not resume repair: %v %v", resumed, err)
				}
			}
			child, err := d.db.GetOutboxItemByID(ctx, childID)
			if err != nil {
				t.Fatal(err)
			}
			obs, err := d.db.GetPlaybackObservation(ctx, childID)
			if err != nil || obs == nil || obs.SourceKey != "original-movie-playback" || obs.WatchedAt == nil || !obs.WatchedAt.Equal(date) || !obs.Historical {
				t.Fatalf("repair lost observation %+v %v", obs, err)
			}
			if err := d.dispatchWithClient(ctx, client, child, nil); err != nil {
				t.Fatal(err)
			}
			old, _ := d.db.GetUndoSnapshot(ctx, item.ID)
			fresh, _ := d.db.GetUndoSnapshot(ctx, childID)
			if writes != 1 || old.TargetMediaID != "simkl:811270" || old.After.WatchStateComplete || fresh == nil || fresh.TargetMediaID != "simkl:1306562" || !fresh.After.EpisodeWatched {
				t.Fatalf("unsafe recovery: writes=%d old=%+v new=%+v", writes, old, fresh)
			}
		})
	}
}
