package simkl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/resolution"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestProviderEpisodeMappingDispatchLiveAndHistorical(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		season, episode, nativeSeason, nativeEpisode int
		special                                      bool
	}{
		{"separate_second_season", 2, 7, 1, 7, false},
		{"second_cour_offset", 3, 13, 1, 1, false},
		{"absolute_numbering", 10, 4, 1, 199, false},
		{"special_inside_parent", 0, 20, 0, 20, true},
		{"special_as_separate_title", 0, 20, 1, 3, false},
	} {
		for _, historical := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/historical=%t", tc.name, historical), func(t *testing.T) {
				d, item := identityFixture(t, `{}`)
				ctx := context.Background()
				item.ID, item.Tracker = "provider-map", "simkl"
				item.IdempotencyKey = "provider-map-source-occurrence"
				item.MediaItemID, item.TargetMediaID = "tvdb:422728", "simkl:2414238"
				item.SeasonNumber, item.EpisodeNumber = tc.season, tc.episode
				date := time.Date(2025, 1, 2, 3, 4, 5, 123, time.UTC)
				var observed *time.Time
				if !historical {
					observed = &date
				}
				if err := d.db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "source-occurrence", WatchedAt: observed, Historical: historical}); err != nil {
					t.Fatal(err)
				}
				if historical {
					if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, item, "simkl", "2414238", item.SeriesTitle, 0, 1); err != nil {
						t.Fatal(err)
					}
					if err := d.db.SaveHistoryBatch(ctx, item.ID, []model.HistoryEpisode{{Season: tc.season, Number: tc.episode}}); err != nil {
						t.Fatal(err)
					}
				}
				writes, detailReads, episodeReads := 0, 0, 0
				watched := false
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/search/id":
						_, _ = w.Write([]byte(`[{"type":"anime","ids":{"simkl":2414238}}]`))
					case "/anime/2414238":
						detailReads++
						_, _ = w.Write([]byte(`{"type":"anime","ids":{"simkl":2414238,"tvdb":"422728"}}`))
					case "/anime/episodes/2414238":
						episodeReads++
						ep := map[string]any{"type": "episode", "episode": tc.nativeEpisode, "aired": true, "tvdb": map[string]int{"season": tc.season, "episode": tc.episode}}
						if tc.special {
							ep["type"], ep["season"] = "special", 0
						}
						_ = json.NewEncoder(w).Encode([]any{ep})
					case "/sync/all-items/anime/all":
						entries := []any{}
						if watched {
							count := 1
							if tc.nativeSeason == 0 {
								count = 0
							}
							entries = append(entries, map[string]any{"show": map[string]any{"ids": map[string]int{"simkl": 2414238}}, "status": "watching", "watched_episodes_count": count, "seasons": []any{map[string]any{"number": tc.nativeSeason, "episodes": []any{map[string]int{"number": tc.nativeEpisode}}}}})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"anime": entries})
					case "/sync/history":
						var input gosimkl.HistoryInput
						if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
							t.Error(err)
							return
						}
						if len(input.Anime) != 1 || len(input.Shows) != 0 || input.Anime[0].IDs.PrimaryID() != 2414238 {
							t.Errorf("wrong identity: %+v", input)
							return
						}
						episodes := input.Anime[0].Episodes
						if tc.nativeSeason == 0 {
							if len(input.Anime[0].Seasons) != 1 || input.Anime[0].Seasons[0].Number != 0 {
								t.Error("special lost season zero")
								return
							}
							episodes = input.Anime[0].Seasons[0].Episodes
						}
						if len(episodes) != 1 || episodes[0].Number != tc.nativeEpisode {
							t.Errorf("wrong episodes: %+v", episodes)
							return
						}
						wantDate := ""
						if observed != nil {
							wantDate = date.Format(time.RFC3339Nano)
						}
						if episodes[0].WatchedAt != wantDate {
							t.Errorf("date=%q want=%q", episodes[0].WatchedAt, wantDate)
						}
						writes++
						watched = true
						_, _ = w.Write([]byte(`{"added":{"episodes":1}}`))
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						http.NotFound(w, r)
					}
				}))
				defer remote.Close()
				client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
				original := *item
				if err := d.dispatchWithClient(ctx, client, item, nil); err != nil {
					t.Fatal(err)
				}
				if writes != 1 || detailReads != 1 || episodeReads != 1 {
					t.Fatalf("writes=%d metadata=%d episodes=%d", writes, detailReads, episodeReads)
				}
				reviews, err := d.db.GetReviews(ctx, item.UserID)
				if err != nil || len(reviews) != 0 {
					t.Fatalf("redundant review: %+v err=%v", reviews, err)
				}
				if historical {
					var resolved int
					if err := d.db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM user_reviews WHERE status='resolved'`).Scan(&resolved); err != nil || resolved != 1 {
						t.Fatalf("old review not resolved after verified write: count=%d err=%v", resolved, err)
					}
				}
				snapshot, err := d.db.GetUndoSnapshot(ctx, item.ID)
				if err != nil || snapshot == nil || snapshot.TargetMediaID != "simkl:2414238" || !snapshot.After.WatchStateComplete || !snapshot.After.EpisodeWatched || len(snapshot.After.Episodes) != 1 || snapshot.After.Episodes[0] != (database.TrackerEpisode{Season: tc.nativeSeason, Number: tc.nativeEpisode}) {
					t.Fatalf("invalid undo snapshot: %+v %v", snapshot, err)
				}
				if err := d.dispatchWithClient(ctx, client, &original, nil); err != nil || writes != 1 {
					t.Fatalf("retry duplicated history: writes=%d err=%v", writes, err)
				}
			})
		}
	}
}

func TestProviderEpisodeMappingCannotAuthorizeUnprovenCoordinate(t *testing.T) {
	for _, tc := range []struct {
		name, metadata, episodes string
		status                   int
		retry                    bool
	}{
		{"wrong_series", `{"ids":{"simkl":900,"tvdb":"999"}}`, `[]`, 200, false},
		{"wrong_native_id", `{"ids":{"simkl":901,"tvdb":"100"}}`, `[]`, 200, false},
		{"unmapped_episode", `{"ids":{"simkl":900,"tvdb":"100"}}`, `[{"episode":7,"type":"episode"}]`, 200, false},
		{"missing_tvdb_season_is_not_special", `{"ids":{"simkl":900,"tvdb":"100"}}`, `[{"episode":7,"type":"episode","tvdb":{"episode":7}}]`, 200, false},
		{"duplicate_source", `{"ids":{"simkl":900,"tvdb":"100"}}`, `[{"episode":7,"type":"episode","tvdb":{"season":2,"episode":7}},{"episode":8,"type":"episode","tvdb":{"season":2,"episode":7}}]`, 200, false},
		{"duplicate_native", `{"ids":{"simkl":900,"tvdb":"100"}}`, `[{"episode":7,"type":"episode","tvdb":{"season":2,"episode":7}},{"episode":7,"type":"episode","tvdb":{"season":2,"episode":8}}]`, 200, false},
		{"unknown_native_season", `{"ids":{"simkl":900,"tvdb":"100"}}`, `[{"episode":7,"tvdb":{"season":2,"episode":7}}]`, 200, false},
		{"catalog_missing", ``, ``, 404, false},
		{"catalog_unavailable", ``, ``, 503, true},
		{"malformed_catalog", `{`, ``, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, item := identityFixture(t, `{}`)
			item.SeasonNumber, item.EpisodeNumber = 2, 7
			writes := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes++
					t.Error("unproven episode written")
					return
				}
				switch r.URL.Path {
				case "/search/id":
					_, _ = w.Write([]byte(`[{"type":"anime","ids":{"simkl":900}}]`))
				case "/anime/900":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.metadata))
				case "/anime/episodes/900":
					_, _ = w.Write([]byte(tc.episodes))
				default:
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
			err := d.dispatchWithClient(context.Background(), client, item, nil)
			if err == nil || writes != 0 || errors.Is(err, resolution.ErrNeedsReview) == tc.retry {
				t.Fatalf("err=%v writes=%d wantRetry=%t", err, writes, tc.retry)
			}
			reviews, _ := d.db.GetReviews(context.Background(), item.UserID)
			if (len(reviews) == 0) != tc.retry {
				t.Fatalf("retryable failure frozen into review: %+v", reviews)
			}
		})
	}
}

func TestProviderEpisodeMappingParentSearchChoosesUniqueCour(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			d, item := identityFixture(t, `{}`)
			item.SeasonNumber, item.EpisodeNumber = 2, 7
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/search/id":
					_, _ = w.Write([]byte(`[{"type":"anime","ids":{"simkl":900}},{"type":"anime","ids":{"simkl":901}}]`))
				case strings.HasPrefix(r.URL.Path, "/anime/episodes/"):
					season := 2
					if strings.HasSuffix(r.URL.Path, "/900") && !ambiguous {
						season = 1
					}
					_, _ = fmt.Fprintf(w, `[{"type":"episode","episode":7,"aired":true,"tvdb":{"season":%d,"episode":7}}]`, season)
				case strings.HasPrefix(r.URL.Path, "/anime/"):
					id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/anime/"))
					_, _ = fmt.Fprintf(w, `{"ids":{"simkl":%d,"tvdb":"100"}}`, id)
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
			ids, err := d.resolveMediaIDs(context.Background(), client, item)
			if ambiguous {
				if !errors.Is(err, resolution.ErrNeedsReview) {
					t.Fatalf("ambiguous cours accepted: %v", err)
				}
			} else if err != nil || ids.PrimaryID() != 901 || item.SeasonNumber != 1 || item.EpisodeNumber != 7 {
				t.Fatalf("wrong cour: ids=%+v item=%+v err=%v", ids, item, err)
			}
		})
	}
}

func TestProviderEpisodeMappingBatchAndBackfillValidateEverySourceMember(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			d, item := identityFixture(t, `{}`)
			item.ID = "backfill"
			item.SeasonNumber, item.EpisodeNumber = 10, 4
			if err := d.db.UpsertSyncSettings(context.Background(), &model.SyncSettings{UserID: item.UserID, BackfillPreviousEpisodes: true}); err != nil {
				t.Fatal(err)
			}
			written := []int{}
			reads := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/search/id":
					_, _ = w.Write([]byte(`[{"type":"anime","ids":{"simkl":900}}]`))
				case "/anime/900":
					_, _ = w.Write([]byte(`{"ids":{"simkl":900,"tvdb":"100"}}`))
				case "/anime/episodes/900":
					reads++
					rows := []any{}
					for i := 1; i <= 4; i++ {
						if missing && i == 2 {
							continue
						}
						rows = append(rows, map[string]any{"type": "episode", "episode": 195 + i, "tvdb": map[string]int{"season": 10, "episode": i}})
					}
					_ = json.NewEncoder(w).Encode(rows)
				case "/sync/all-items/anime/all":
					entries := []any{}
					if len(written) > 0 {
						rows := []any{}
						for _, n := range written {
							rows = append(rows, map[string]int{"number": n})
						}
						entries = append(entries, map[string]any{"show": map[string]any{"ids": map[string]int{"simkl": 900}}, "status": "watching", "watched_episodes_count": len(written), "seasons": []any{map[string]any{"number": 1, "episodes": rows}}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"anime": entries})
				case "/sync/history":
					var input gosimkl.HistoryInput
					_ = json.NewDecoder(r.Body).Decode(&input)
					for _, ep := range input.Anime[0].Episodes {
						written = append(written, ep.Number)
						if ep.WatchedAt != "" {
							t.Error("invented backfill date")
						}
					}
					_, _ = w.Write([]byte(`{"added":{"episodes":4}}`))
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
			err := d.dispatchWithClient(context.Background(), client, item, &contracts.SyncRequest{})
			if missing {
				if !errors.Is(err, resolution.ErrNeedsReview) || len(written) != 0 {
					t.Fatalf("partial mapping wrote history: %v %v", written, err)
				}
			} else if err != nil || !reflect.DeepEqual(written, []int{196, 197, 198, 199}) {
				t.Fatalf("backfilled unrelated seasons: %v %v", written, err)
			}
			if reads != 1 {
				t.Fatalf("batch re-fetched catalog %d times", reads)
			}
		})
	}
}

func TestProviderEpisodeMappingPreservesAcceptedOverrideAndFrozenUndoTarget(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		t.Run(fmt.Sprintf("frozen=%t", frozen), func(t *testing.T) {
			d, item := identityFixture(t, `{}`)
			ctx := context.Background()
			item.ID, item.Tracker = "accepted-or-frozen", "simkl"
			item.SeasonNumber, item.EpisodeNumber = 2, 7
			if frozen {
				if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: "simkl:901", Before: database.TrackerState{WatchStateComplete: true}}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := d.db.CreateOverride(ctx, &model.OverrideRule{UserID: item.UserID, SourceProvider: "tvdb", SourceID: "100", SourceScope: `{"media_type":"anime","source_season":2,"target_season":0}`, TargetProvider: "simkl", TargetID: "901", SrcStart: 7, SrcEnd: 7, TargetRange: "20"}); err != nil {
					t.Fatal(err)
				}
			}
			writes := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes++
					t.Error("snapshot conflict wrote to provider")
					return
				}
				switch r.URL.Path {
				case "/search/id":
					_, _ = w.Write([]byte(`[{"type":"anime","ids":{"simkl":900}}]`))
				case "/anime/900":
					_, _ = w.Write([]byte(`{"ids":{"simkl":900,"tvdb":"100"}}`))
				case "/anime/episodes/900":
					_, _ = w.Write([]byte(`[{"episode":7,"type":"episode","tvdb":{"season":2,"episode":7}}]`))
				case "/sync/all-items/anime/all":
					_, _ = w.Write([]byte(`{"anime":[]}`))
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
			if frozen {
				err := d.dispatchWithClient(ctx, client, item, nil)
				if err == nil || !strings.Contains(err.Error(), "undo target") || writes != 0 {
					t.Fatalf("frozen destination escaped: %v writes=%d", err, writes)
				}
			} else {
				ids, err := d.resolveMediaIDs(ctx, client, item)
				if err != nil || ids.PrimaryID() != 901 || item.SeasonNumber != 0 || item.EpisodeNumber != 20 {
					t.Fatalf("accepted mapping replaced: %+v %+v %v", ids, item, err)
				}
			}
		})
	}
}

func TestProviderEpisodeMappingRequestBudgetAndCancellation(t *testing.T) {
	d, item := identityFixture(t, `{}`)
	item.SeasonNumber, item.EpisodeNumber = 2, 7
	details, episodes := 0, 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search/id":
			results := []any{}
			for id := 900; id < 913; id++ {
				results = append(results, map[string]any{"type": "anime", "ids": map[string]int{"simkl": id}})
			}
			_ = json.NewEncoder(w).Encode(results)
		case strings.HasPrefix(r.URL.Path, "/anime/episodes/"):
			episodes++
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(r.URL.Path, "/anime/"):
			details++
			_, _ = fmt.Fprintf(w, `{"ids":{"simkl":%s,"tvdb":"100"}}`, strings.TrimPrefix(r.URL.Path, "/anime/"))
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
	if _, err := d.resolveMediaIDs(context.Background(), client, item); !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("budget must require review: %v", err)
	}
	if details != 12 || episodes != 12 {
		t.Fatalf("unbounded queries: details=%d episodes=%d", details, episodes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := applyProviderEpisodeMapping(ctx, client, item, item, 900, &catalogResolutionEvidence{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}
