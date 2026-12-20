package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	jfconn "github.com/dango-service/dango/internal/connections/jellyfin"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-jellyfin"
	"github.com/dango-service/go-plex"
)

func serverRatedAnime(t *testing.T, s *Server, userID, status string) *model.LibraryEntry {
	t.Helper()
	ani, mal := 200, 300
	entry := &model.LibraryEntry{UserID: userID, MediaType: "anime", Title: "Mapped anime", AniListID: &ani, MALID: &mal, Status: status, Progress: 6}
	if err := s.db.UpsertLibraryEntry(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestServerRatingBaselinePreservesManualAndWaitsForCompletion(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	plexWatchlistFixture(t, s, user)
	entry := serverRatedAnime(t, s, user.ID, "CURRENT")
	conn := &model.MediaConnection{ID: "plex-source", UserID: user.ID, ServerType: "plex"}
	rules := &model.SyncRules{UserRating: true, RatingRequiresCompleted: true}
	apply := func(score float64, explicit bool, count int) {
		t.Helper()
		entry, _ = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
		queued, err := s.syncServerRating(ctx, conn, "show-1", entry, score, explicit, rules, []string{"anilist", "myanimelist", "simkl"})
		if err != nil || len(queued) != count {
			t.Fatalf("rating %.1f queued=%v, want %d, err=%v", score, queued, count, err)
		}
	}
	apply(8.4, false, 0)
	if err := db.UpdateLibraryEntryProgress(ctx, user.ID, entry.ID, "COMPLETED", 6); err != nil {
		t.Fatal(err)
	}
	apply(8.4, false, 3) // The incomplete observation did not consume the baseline.
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 9); err != nil {
		t.Fatal(err)
	}
	apply(8.4, false, 0) // An unchanged source never restores its old score.
	stored, _ := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if stored.Score == nil || *stored.Score != 9 {
		t.Fatalf("manual rating was replaced: %+v", stored)
	}
	apply(7.2, false, 0) // Source changes also preserve the rating set in Dango.
	apply(0, false, 0)   // Metadata zero is ambiguous and must not remove a rating.
	apply(0, true, 0)
	stored, _ = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if stored.Score == nil || *stored.Score != 9 || stored.Status != "COMPLETED" || stored.Progress != 6 {
		t.Fatalf("source clear replaced the Dango score or changed playback: %+v", stored)
	}

	// A new source and its later changes both preserve Dango's explicit score.
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 8); err != nil {
		t.Fatal(err)
	}
	conn.ID, conn.ServerType = "jellyfin-source", "jellyfin"
	apply(6, false, 0)
	apply(6.5, false, 0)
}

func TestPlexRatingWebhookNeverQueuesPlayback(t *testing.T) {
	for _, tc := range []struct {
		name, kind, actor string
		score             float64
		disabled          bool
		want              int
	}{{"series", "show", "alice", 8.4, false, 3}, {"clear", "show", "alice", 0, false, 3},
		{"episode", "episode", "alice", 8.4, false, 0}, {"different profile", "show", "bob", 8.4, false, 0},
		{"disabled", "show", "alice", 8.4, true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			plexWatchlistFixture(t, s, user)
			entry := serverRatedAnime(t, s, user.ID, "CURRENT")
			if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: !tc.disabled}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 9, "plex"); err != nil {
				t.Fatal(err)
			}
			s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return watchlistResponse(req, `{"id":123,"username":"alice"}`), nil
			})})
			payload, _ := json.Marshal(map[string]any{"event": "media.rate", "rating": tc.score,
				"Account": map[string]any{"title": tc.actor}, "Metadata": map[string]any{
					"type": tc.kind, "title": "Mapped anime", "ratingKey": "show-1", "librarySectionID": "anime", "librarySectionTitle": "Anime",
					"Guid": []map[string]string{{"id": "tvdb://100"}},
				}})
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, _ := writer.CreateFormField("payload")
			_, _ = part.Write(payload)
			_ = writer.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/plex-watchlist-secret", &body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			res := httptest.NewRecorder()
			s.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("rating webhook: %d %s", res.Code, res.Body.String())
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
			if err != nil || len(events) != tc.want {
				t.Fatalf("events=%+v err=%v, want %d; response=%s", events, err, tc.want, res.Body.String())
			}
			for _, event := range events {
				if event.MediaType != "rate_anime" || event.EpisodeNumber != 0 {
					t.Fatalf("a personal rating queued playback: %+v", event)
				}
			}
			stored, _ := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if stored.Progress != 6 || stored.Status != "CURRENT" {
				t.Fatalf("a personal rating changed playback: %+v", stored)
			}
		})
	}
}

func TestPullImportsPersonalRatingsOnceForSelectedSource(t *testing.T) {
	for _, source := range []string{"plex", "jellyfin"} {
		for _, mode := range []string{"poll", "full"} {
			for _, unavailable := range []bool{false, true} {
				name := source + "/" + mode
				if unavailable {
					name += "/unavailable"
				}
				t.Run(name, func(t *testing.T) {
					s, db, user, session := setupTestServer(t)
					defer db.Close()
					ctx := context.Background()
					plexWatchlistFixture(t, s, user)
					entry := serverRatedAnime(t, s, user.ID, "CURRENT")
					if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
						t.Fatal(err)
					}
					var playback, ratings atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						playback.Add(1)
						w.Header().Set("Content-Type", "application/json")
						if strings.HasPrefix(req.URL.Path, "/Users/") {
							_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
						} else {
							_, _ = w.Write([]byte(`{"MediaContainer":{"size":0,"Metadata":[],"Directory":[]}}`))
						}
					}))
					defer server.Close()
					token, _ := crypto.Encrypt("fixture-plex-token", s.encKey)
					for _, kind := range []string{"plex", "jellyfin"} {
						remoteID := ""
						if kind == "jellyfin" {
							remoteID = "alice-id"
						}
						if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: kind + "-watchlist", UserID: user.ID, ServerType: kind, IsActive: true,
							ServerURL: server.URL, ServerToken: token, RemoteUsername: "alice", RemoteUserID: remoteID, WebhookSecret: kind + "-secret", AllowedLibs: `["anime"]`}); err != nil {
							t.Fatal(err)
						}
					}
					s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.Host == "plex.tv" {
							if source != "plex" {
								t.Error("Jellyfin pull inspected Plex")
							}
							return watchlistResponse(req, `{"id":123,"username":"alice"}`), nil
						}
						if req.URL.Host == "discover.provider.plex.tv" {
							return watchlistResponse(req, `{"MediaContainer":{"size":0,"Metadata":[]}}`), nil
						}
						if req.URL.Path == "/library/sections" {
							if source != "plex" {
								t.Error("Jellyfin pull inspected Plex ratings")
							}
							return watchlistResponse(req, `{"MediaContainer":{"Directory":[{"key":"anime","title":"Anime","type":"show"}]}}`), nil
						}
						if req.URL.Path == "/library/sections/anime/all" || req.URL.Path == "/Users/alice-id/Items" && req.URL.Query().Get("filters") == "" {
							ratings.Add(1)
							if unavailable {
								res := watchlistResponse(req, `{}`)
								res.StatusCode = http.StatusBadGateway
								return res, nil
							}
							if source == "plex" {
								return watchlistResponse(req, `{"MediaContainer":{"Metadata":[{"ratingKey":"series-1","type":"show","title":"Mapped anime","userRating":8.4,"Guid":[{"id":"tvdb://100"}]}]}}`), nil
							}
							return watchlistResponse(req, `{"Items":[{"Id":"series-1","Type":"Series","Name":"Mapped anime","ProviderIds":{"Tvdb":"100"},"UserData":{"Rating":8.4}}],"TotalRecordCount":1}`), nil
						}
						if req.URL.Path == "/Users/alice-id/Items" && strings.Contains(req.URL.Query().Get("filters"), "IsFavorite") {
							return watchlistResponse(req, `{"Items":[],"TotalRecordCount":0}`), nil
						}
						if req.URL.Path == "/Items/series-1/Ancestors" {
							return watchlistResponse(req, `[{"Id":"anime","Name":"Anime","Type":"CollectionFolder"}]`), nil
						}
						t.Errorf("unexpected ratings request: %s", req.URL)
						return watchlistResponse(req, `{}`), nil
					})})
					req := authenticatedRequest(http.MethodPost, "/api/v1/sync/"+mode+"-scan?source="+source, session, nil)
					res := httptest.NewRecorder()
					s.ServeHTTP(res, req)
					if res.Code != http.StatusOK || ratings.Load() != 1 || playback.Load() == 0 {
						t.Fatalf("pull=%d, ratings=%d, playback=%d: %s", res.Code, ratings.Load(), playback.Load(), res.Body.String())
					}
					events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
					want := 3
					if unavailable {
						want = 0
					}
					if err != nil || len(events) != want {
						t.Fatalf("events=%+v err=%v, want %d", events, err, want)
					}
					stored, _ := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
					if stored.Status != "CURRENT" || stored.Progress != 6 {
						t.Fatalf("ratings pull changed playback: %+v", stored)
					}
				})
			}
		}
	}
}

func TestPersonalRatingOptionsPersistAcrossPartialSettingsUpdates(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	for _, body := range []string{`{"rule_user_rating":false,"rule_rating_requires_completed":false}`, `{"poll_interval":90}`} {
		res := httptest.NewRecorder()
		s.ServeHTTP(res, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, strings.NewReader(body)))
		if res.Code != http.StatusOK {
			t.Fatalf("settings update=%d: %s", res.Code, res.Body.String())
		}
	}
	rules, err := db.GetSyncRules(context.Background(), user.ID)
	if err != nil || rules.UserRating || rules.RatingRequiresCompleted {
		t.Fatalf("rating preferences were not preserved: %+v %v", rules, err)
	}
	res := httptest.NewRecorder()
	s.ServeHTTP(res, authenticatedRequest(http.MethodGet, "/api/v1/integrations/sync-options", session, nil))
	var settings map[string]any
	_ = json.Unmarshal(res.Body.Bytes(), &settings)
	if res.Code != http.StatusOK || settings["rule_user_rating"] != false || settings["rule_rating_requires_completed"] != false {
		t.Fatalf("settings UI lost preferences: %s", res.Body.String())
	}
}

func TestJellyfinRatingUpdatesDoNotMarkUnplayedMoviesWatched(t *testing.T) {
	for _, tc := range []struct {
		name, ratingField, actor string
		want                     int
	}{{"personal rating", `"Rating":8.2,`, "alice-id", 2},
		{"community rating only", ``, "alice-id", 0}, {"other profile", `"Rating":8.2,`, "someone-else", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			plexWatchlistFixture(t, s, user)
			for _, name := range []string{"simkl", "trakt"} {
				auth, _ := db.GetTrackerAuth(ctx, user.ID, name)
				auth.SyncShows = true
				if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
				t.Fatal(err)
			}
			imdb := "tt123456"
			entry := &model.LibraryEntry{UserID: user.ID, Title: "Unplayed movie", MediaType: "movie", Status: "PLANNING", IMDBID: &imdb}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			movie := `{"Id":"movie-1","Type":"Movie","Name":"Unplayed movie","ParentId":"movies","CommunityRating":9.9,"ProviderIds":{"Imdb":"tt123456"},"UserData":{` + tc.ratingField + `"Played":false}}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/Users/alice-id/Items/movie-1":
					_, _ = w.Write([]byte(movie))
				case "/Users/alice-id/Items/movies":
					_, _ = w.Write([]byte(`{"Id":"movies","Type":"CollectionFolder","Name":"Movies"}`))
				case "/Items/movie-1/Ancestors":
					_, _ = w.Write([]byte(`[{"Id":"movies","Type":"CollectionFolder","Name":"Movies"}]`))
				default:
					t.Errorf("unexpected Jellyfin rating request: %s", req.URL)
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			s.SetHTTPClient(server.Client())
			s.SetJellyfinService(jfconn.NewService("dango-test", jellyfin.WithHTTPClient(server.Client())))
			token, _ := crypto.Encrypt("fixture-jellyfin-token", s.encKey)
			if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "jf-rating", UserID: user.ID, ServerType: "jellyfin", IsActive: true,
				ServerURL: server.URL, ServerToken: token, RemoteUsername: "alice", RemoteUserID: "alice-id", WebhookSecret: "jf-rating-secret", AllowedLibs: `["movies"]`}); err != nil {
				t.Fatal(err)
			}
			payload := `{"NotificationType":"UserDataSaved","ItemType":"Movie","ItemId":"movie-1","Name":"Unplayed movie","UserId":"` + tc.actor + `","Username":"alice"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/jf-rating-secret", strings.NewReader(payload))
			res := httptest.NewRecorder()
			s.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("Jellyfin rating=%d: %s", res.Code, res.Body.String())
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
			if err != nil || len(events) != tc.want {
				t.Fatalf("events=%+v err=%v, want %d: %s", events, err, tc.want, res.Body.String())
			}
			for _, event := range events {
				if event.MediaType != "rate_movie" || event.EpisodeNumber != 0 {
					t.Fatalf("Jellyfin personal rating queued playback: %+v", event)
				}
				change, _ := db.GetRatingChange(ctx, event.ID)
				if change == nil || change.Score != 8.2 {
					t.Fatalf("wrong personal score: %+v", change)
				}
			}
			stored, _ := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if stored.Progress != 0 || stored.Status != "PLANNING" {
				t.Fatalf("Jellyfin rating changed watched state: %+v", stored)
			}
		})
	}
}

func TestServerRatingUsesSeasonalAnimeIDInsteadOfSharedTVDB(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	plexWatchlistFixture(t, s, user)
	for _, season := range []struct {
		id            string
		ani, progress int
	}{{"season-one", 200, 3}, {"season-two", 201, 12}} {
		_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO library_entries (id,user_id,media_type,title,status,progress,anilist_id,tvdb_id)
			VALUES (?,?,'anime',?,'CURRENT',?,?,'100')`, season.id, user.ID, season.id, season.progress, season.ani)
		if err != nil {
			t.Fatal(err)
		}
	}
	entry, err := s.serverRatingEntry(ctx, user.ID, plex.MetadataItem{Type: "show", Title: "Whole show", Guids: []plex.Guid{{ID: "tvdb://100"}}})
	if err != nil || entry == nil || entry.ID != "season-one" || entry.AniListID == nil || *entry.AniListID != 200 {
		t.Fatalf("whole-show rating matched another anime season: %+v %v", entry, err)
	}
}

func TestConcurrentServerRatingsDoNotDuplicateOrReplaceNewerManualScores(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	plexWatchlistFixture(t, s, user)
	entry := serverRatedAnime(t, s, user.ID, "CURRENT")
	conn := &model.MediaConnection{ID: "plex-source", UserID: user.ID, ServerType: "plex"}
	rules := &model.SyncRules{UserRating: true}
	allowed := []string{"anilist", "myanimelist", "simkl"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var count atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			queued, err := s.syncServerRating(ctx, conn, "show-1", entry, 8, false, rules, allowed)
			if err != nil {
				t.Errorf("concurrent rating failed: %v", err)
			}
			count.Add(int32(len(queued)))
		}()
	}
	close(start)
	wg.Wait()
	if count.Load() != 3 {
		t.Fatalf("concurrent imports duplicated tracker events: %d", count.Load())
	}
	stale, _ := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 9); err != nil {
		t.Fatal(err)
	}
	queued, err := s.syncServerRating(ctx, conn, "show-1", stale, 7, false, rules, allowed)
	if err != nil || len(queued) != 0 {
		t.Fatalf("stale metadata queued an older source rating: %v %v", queued, err)
	}
	current, _ := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
	if current.Score == nil || *current.Score != 9 {
		t.Fatalf("stale metadata replaced newer manual score: %+v", current)
	}
	queued, err = s.syncServerRating(ctx, conn, "show-1", current, 7, false, rules, allowed)
	if err != nil || len(queued) != 0 {
		t.Fatalf("unchanged stale source was retried: %v %v", queued, err)
	}
}
