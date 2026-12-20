package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	traktsync "github.com/dango-service/dango/internal/sync/trakt"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestLibraryAnimeRatingReachesTraktAndUndoPreservesPlayback(t *testing.T) {
	for _, identity := range []string{"library TVDB", "community TVDB"} {
		t.Run(identity, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ani, mal, tvdb := 209219, 63712, "475306"
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Tensei Goblin dakedo Shitsumon Aru?", AniListID: &ani, MALID: &mal, Progress: 8, Status: "CURRENT"}
			if identity == "library TVDB" {
				entry.TVDBID = &tvdb
			} else {
				s.SetMappingsService(loadTestAnimeMappings(t, `{"tvdb_show:475306:s1":{"anilist:209219":{"1-12":"1-12"},"mal:63712":{"1-12":"1-12"}}}`))
			}
			must(db.UpsertLibraryEntry(ctx, entry))
			token, err := crypto.Encrypt("fixture", s.encKey)
			must(err)
			must(db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-rating", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", AccessToken: token, IsEnabled: true, SyncAnime: true}))
			// An explicit manual score must not wait for completed playback.
			must(db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: false, RatingRequiresCompleted: true}))
			response := httptest.NewRecorder()
			s.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"score":5.5}`)))
			if response.Code != http.StatusOK {
				t.Fatalf("manual score: HTTP %d: %s", response.Code, response.Body.String())
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 1 || events[0].Tracker != "trakt" || events[0].MediaType != "rate_anime" || events[0].MediaItemID != "anilist:209219" || events[0].EpisodeNumber != 0 {
				t.Fatalf("manual anime score must queue Trakt without playback: events=%+v err=%v response=%s", events, err, response.Body.String())
			}
			remoteScore, writes := 0, 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/search/tvdb/475306":
					if r.URL.Query().Get("type") != "show" {
						t.Errorf("expected exact show lookup: %s", r.URL)
					}
					fmt.Fprint(w, `[{"type":"show","show":{"ids":{"trakt":317522,"tvdb":475306}}}]`)
				case "/sync/ratings/shows":
					if remoteScore == 0 {
						fmt.Fprint(w, `[]`)
					} else {
						fmt.Fprintf(w, `[{"rating":%d,"show":{"ids":{"trakt":317522}}}]`, remoteScore)
					}
				case "/sync/ratings", "/sync/ratings/remove":
					var input gotrakt.SyncItems
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
						http.Error(w, "invalid rating request", http.StatusBadRequest)
						return
					}
					want := 6 // Trakt uses integers; local 5.5 rounds to 6.
					if r.URL.Path == "/sync/ratings/remove" {
						want = 0
					}
					if r.Method != http.MethodPost || len(input.Shows) != 1 || len(input.Movies) != 0 || input.Shows[0].IDs.Trakt != 317522 || input.Shows[0].Rating != want || len(input.Shows[0].Seasons) != 0 {
						t.Errorf("rating must affect only the exact show: %s %+v", r.Method, input)
					}
					remoteScore, writes = want, writes+1
					fmt.Fprint(w, `{"added":{"shows":1},"deleted":{"shows":1}}`)
				default:
					t.Errorf("rating must not touch history/progress or search titles: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			d := traktsync.NewDispatcher(db, s.encKey, remote.Client(), gotrakt.WithBaseURL(remote.URL))
			item := events[0]
			must(d.Dispatch(ctx, &item))
			if remoteScore != 6 || writes != 1 || item.TargetMediaID != "trakt:317522" {
				t.Fatalf("wrong destination/result: score=%d writes=%d target=%s", remoteScore, writes, item.TargetMediaID)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || snapshot.Before.Score == nil || *snapshot.Before.Score != 0 || snapshot.After.Score == nil || *snapshot.After.Score != 6 || snapshot.TargetMediaID != "trakt:317522" {
				t.Fatalf("unsafe Undo snapshot: %+v err=%v", snapshot, err)
			}
			stored, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored == nil || stored.Score == nil || *stored.Score != 5.5 || stored.Progress != 8 || stored.Status != "CURRENT" {
				t.Fatalf("rating changed playback/local score: %+v err=%v", stored, err)
			}
			must(s.outboxRepo.MarkCompleted(ctx, item.ID))
			// Route the Undo SDK to the same mock; no real Trakt calls.
			s.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				copy := r.Clone(r.Context())
				copy.URL.Scheme, copy.URL.Host = "http", strings.TrimPrefix(remote.URL, "http://")
				return remote.Client().Transport.RoundTrip(copy)
			})})
			undo := httptest.NewRecorder()
			s.ServeHTTP(undo, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
			if undo.Code != http.StatusOK || remoteScore != 0 || writes != 2 {
				t.Fatalf("Undo: HTTP %d score=%d writes=%d body=%s", undo.Code, remoteScore, writes, undo.Body.String())
			}
			stored, err = db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
			if err != nil || stored == nil || stored.Score != nil || stored.Progress != 8 || stored.Status != "CURRENT" {
				t.Fatalf("Undo changed playback: %+v err=%v", stored, err)
			}
		})
	}
}

func TestLibraryAnimeRatingBackfillsMissingTraktOnce(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	ani, tvdb := 209219, "475306"
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Previously rated anime", AniListID: &ani, TVDBID: &tvdb, Progress: 8, Status: "CURRENT"}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 5.5, "dango"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 1 || events[0].Tracker != "trakt" || events[0].MediaType != "rate_anime" {
		t.Fatalf("existing local score must reach the missing tracker only once: events=%+v err=%v", events, err)
	}
	change, err := db.GetRatingChange(ctx, events[0].ID)
	if err != nil || change == nil || change.Score != 5.5 || change.RequireCompleted {
		t.Fatalf("backfill must preserve the manual score policy: change=%+v err=%v", change, err)
	}
}

func TestLibraryAnimeRatingDoesNotGuessOrUseDisabledTrakt(t *testing.T) {
	for _, mode := range []string{"no exact catalog ID", "disabled", "anime route disabled"} {
		t.Run(mode, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			ani, tvdb := 209219, "475306"
			entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Title alone is insufficient", AniListID: &ani, Status: "CURRENT", Progress: 8}
			if mode != "no exact catalog ID" {
				entry.TVDBID = &tvdb
			}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: mode != "disabled", SyncAnime: mode != "anime route disabled", SyncShows: true}); err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			s.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/v1/library/"+entry.ID, session, strings.NewReader(`{"score":5.5}`)))
			if response.Code != http.StatusOK {
				t.Fatalf("local score: HTTP %d: %s", response.Code, response.Body.String())
			}
			events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
			if err != nil || len(events) != 0 {
				t.Fatalf("unsafe/disabled Trakt rating queued: %+v err=%v", events, err)
			}
		})
	}
}

func TestLibraryAnimeRatingBackfillDoesNotExpandServerRoute(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	ani, tvdb := 209219, "475306"
	entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: "Server-authored score", AniListID: &ani, TVDBID: &tvdb, Progress: 8, Status: "CURRENT"}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateLibraryEntryScore(ctx, user.ID, entry.ID, 5.5, "plex"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncRules(ctx, user.ID, &model.SyncRules{UserRating: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.pushDangoRatingsToTrackers(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 0 {
		t.Fatalf("generic backfill expanded a server route: events=%+v err=%v", events, err)
	}
	// A source import explicitly routed to Trakt remains supported.
	queued, err := s.enqueueLibraryRating(ctx, user.ID, entry, 5.5, "plex-rating:connection:item:occurrence", false, []string{"trakt"})
	if err != nil || len(queued) != 1 || queued[0] != "trakt" {
		t.Fatalf("explicit server route must support Trakt anime ratings: queued=%v err=%v", queued, err)
	}
}
