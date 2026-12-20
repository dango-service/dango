package trakt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestAnimeMovieExecutesAsTraktMovie(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "anime-movie.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/history/movies/1234":
			if writes == 0 {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `[{"id":42,"movie":{"ids":{"trakt":1234}}}]`)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/scrobble/stop":
			var input gotrakt.ScrobbleInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Movie == nil || input.Show != nil || input.Episode != nil {
				t.Errorf("wrong Trakt payload: %+v %v", input, err)
			}
			writes++
			fmt.Fprint(w, `{"action":"scrobble","id":42,"progress":100}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(remote.URL), gotrakt.WithHTTPClient(remote.Client()))
	d := NewDispatcher(db, nil, remote.Client())
	result, err := d.ExecuteSync(ctx, client, contracts.AccountBinding{UserID: "reader"}, contracts.SyncRequest{EventID: "film", UserID: "reader", MediaType: "anime", VideoFormat: "movie", MediaItemID: "tmdb:123", TargetMediaID: "trakt:1234", SeriesTitle: "Film", SeasonNumber: 1, EpisodeNumber: 1})
	if err != nil || result.Status != contracts.SyncApplied || writes != 1 {
		t.Fatalf("result=%+v writes=%d err=%v", result, writes, err)
	}
}

type verifiedMovieCatalog struct{ contracts.CatalogService }

func (verifiedMovieCatalog) LookupRecord(ctx context.Context, id, kind string) (*contracts.CatalogRecord, error) {
	if id != "mal:58919" || kind != "anime" {
		return nil, fmt.Errorf("unexpected lookup %s %s", id, kind)
	}
	return &contracts.CatalogRecord{MALID: 58919, VideoFormat: "movie", Year: 2025, NativeTitle: "ひゃくえむ。"}, nil
}

func TestTraktSearchUsesNativeSourceTitleAfterIDLookupMiss(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "native-title.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	tmdb := "1295026"
	malID := 58919
	if err := db.UpsertLibraryEntry(ctx, &model.LibraryEntry{UserID: "reader", MediaType: "anime", SourceVideoFormat: "movie", Title: "100 METERS", MALID: &malID, TMDBID: &tmdb}); err != nil {
		t.Fatal(err)
	}
	queries := []string{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/search/movie" {
			query := r.URL.Query().Get("query")
			queries = append(queries, query)
			if query == "ひゃくえむ。" {
				fmt.Fprint(w, `[{"type":"movie","movie":{"title":"ひゃくえむ。","year":2025,"ids":{"trakt":1055305}}}]`)
				return
			}
		}
		fmt.Fprint(w, `[]`)
	}))
	defer remote.Close()
	client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(remote.URL), gotrakt.WithHTTPClient(remote.Client()))
	d := NewDispatcher(db, nil, remote.Client())
	d.SetCatalogService(verifiedMovieCatalog{})
	item := &model.OutboxItem{UserID: "reader", MediaType: "movie", SourceCategory: "anime", VideoFormat: "movie", MediaItemID: "tmdb:1295026", SeriesTitle: "100 METERS", Year: 2025, EpisodeNumber: 1}
	ids, err := d.resolveShowIDs(ctx, client, item)
	if err != nil || ids.Trakt != 1055305 || len(queries) == 0 || queries[0] != "ひゃくえむ。" {
		t.Fatalf("ids=%+v queries=%q err=%v", ids, queries, err)
	}
}

func TestTraktDispatcher_Dispatch(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901") // 32 bytes
	var lastHistoryInput gotrakt.SyncItems
	historyRequests := 0
	scrobbleRequests := 0
	var plays []*gotrakt.HistoryItem
	nextPlay := int64(1000)

	// Mock Trakt API Server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-trakt-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/1234" {
			_ = json.NewEncoder(w).Encode(plays)
			return
		}

		// 1. Scrobble stop: POST /scrobble/stop
		if r.Method == http.MethodPost && r.URL.Path == "/scrobble/stop" {
			scrobbleRequests++
			var input gotrakt.ScrobbleInput
			_ = json.NewDecoder(r.Body).Decode(&input)
			if input.Show != nil && input.Show.IDs.TVDB == 88888 {
				// Simulate conflict to test fallback
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "conflict"})
				return
			}
			w.WriteHeader(http.StatusOK)
			nextPlay++
			plays = append(plays, &gotrakt.HistoryItem{ID: nextPlay, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: input.Episode.Season, Number: input.Episode.Number}})
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":       nextPlay,
				"action":   "scrobble",
				"progress": 100.0,
			})
			return
		}

		// 2. Search text: GET /search/show?query=...
		if r.Method == http.MethodGet && r.URL.Path == "/search/show" {
			query := r.URL.Query().Get("query")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{
					"type": "show",
					"show": map[string]interface{}{
						"title": query,
						"year":  2011,
						"ids": map[string]interface{}{
							"trakt": 1234,
							"slug":  "steins-gate",
							"tvdb":  88888,
						},
					},
				},
			})
			return
		}

		// 3. Add history: POST /sync/history
		if r.Method == http.MethodPost && r.URL.Path == "/sync/history" {
			historyRequests++
			_ = json.NewDecoder(r.Body).Decode(&lastHistoryInput)
			for _, show := range lastHistoryInput.Shows {
				for _, season := range show.Seasons {
					for _, episode := range season.Episodes {
						nextPlay++
						plays = append(plays, &gotrakt.HistoryItem{ID: nextPlay, Show: &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}}, Episode: &gotrakt.Episode{Season: season.Number, Number: episode.Number}})
					}
				}
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"added": map[string]int{
					"episodes": 1,
				},
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer server.Close()

	// Initialize test SQLite DB
	dbPath := filepath.Join(t.TempDir(), "dango_trakt_test.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()

	// Seed user
	user := &model.User{
		ID:           "user-trakt-1",
		Username:     "trakt_fan",
		PasswordHash: "secret",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Seed encrypted tracker auth
	encToken, err := crypto.Encrypt("valid-trakt-token", encKey)
	if err != nil {
		t.Fatalf("crypto.Encrypt: %v", err)
	}
	auth := &model.TrackerAuth{
		UserID:      user.ID,
		Tracker:     "trakt",
		AccessToken: encToken,
		ClientID:    "test-trakt-client-id",
		IsEnabled:   true,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := db.UpsertTrackerAuth(ctx, auth); err != nil {
		t.Fatalf("UpsertTrackerAuth: %v", err)
	}

	dispatcher := NewDispatcher(db, encKey, server.Client(), gotrakt.WithBaseURL(server.URL))

	t.Run("Dispatch with direct TVDB ID mapping", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-trakt-1",
			UserID:        user.ID,
			Tracker:       "trakt",
			MediaItemID:   "tvdb:248561",
			SeriesTitle:   "Fate/Zero",
			EpisodeNumber: 12,
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("Dispatch with title search and AddHistory fallback", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:            "item-trakt-2",
			UserID:        user.ID,
			Tracker:       "trakt",
			MediaItemID:   "",
			SeriesTitle:   "Steins;Gate",
			EpisodeNumber: 24,
		}

		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	})

	t.Run("backfill previous episodes only when enabled", func(t *testing.T) {
		settings, err := db.GetSyncSettings(ctx, user.ID)
		if err != nil {
			t.Fatalf("load settings: %v", err)
		}
		if settings.BackfillPreviousEpisodes {
			t.Fatal("backfill must default to disabled")
		}
		settings.BackfillPreviousEpisodes = true
		if err := db.UpsertSyncSettings(ctx, settings); err != nil {
			t.Fatalf("enable backfill: %v", err)
		}

		item := &model.OutboxItem{
			ID: "item-trakt-backfill", UserID: user.ID, Tracker: "trakt", MediaType: "show",
			TargetMediaID: "trakt:1234", SeriesTitle: "Steins;Gate", SeasonNumber: 2, EpisodeNumber: 3,
		}
		beforeScrobbles, beforeHistory := scrobbleRequests, historyRequests
		if err := dispatcher.Dispatch(ctx, item); err != nil {
			t.Fatalf("backfilled Dispatch returned error: %v", err)
		}
		if scrobbleRequests != beforeScrobbles {
			t.Fatal("backfill should use AddHistory directly rather than only scrobbling the latest episode")
		}
		if historyRequests != beforeHistory+1 || len(lastHistoryInput.Shows) != 1 || len(lastHistoryInput.Shows[0].Seasons) != 1 {
			t.Fatalf("unexpected backfilled Trakt payload: %+v", lastHistoryInput)
		}
		season := lastHistoryInput.Shows[0].Seasons[0]
		if season.Number != 2 || len(season.Episodes) != 3 {
			t.Fatalf("season payload = %+v, want season 2 episodes 1 through 3", season)
		}
		for i, episode := range season.Episodes {
			if episode.Number != i+1 {
				t.Fatalf("episode[%d] = %+v, want number %d", i, episode, i+1)
			}
		}
	})

	t.Run("Dispatch with nil item or non-trakt tracker", func(t *testing.T) {
		if err := dispatcher.Dispatch(ctx, nil); err == nil {
			t.Error("expected error for nil item, got nil")
		}

		itemOther := &model.OutboxItem{
			ID:      "item-other",
			Tracker: "anilist",
		}
		if err := dispatcher.Dispatch(ctx, itemOther); err != nil {
			t.Errorf("expected nil for other tracker, got %v", err)
		}
	})
}

func TestTraktDispatcher_OpenClientSerializesConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "trakt-refresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	encKey := []byte("01234567890123456789012345678901")
	user := &model.User{ID: "trakt-refresh-u", Username: "traktrefresh", PasswordHash: "x"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	expiredAt := time.Now().Add(-time.Hour)
	encAccess, _ := crypto.Encrypt("expired-access", encKey)
	encRefresh, _ := crypto.Encrypt("old-refresh", encKey)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID:           "trakt-auth",
		UserID:       user.ID,
		Tracker:      "trakt",
		AccessToken:  encAccess,
		RefreshToken: encRefresh,
		ClientID:     "trakt-client",
		ExpiresAt:    &expiredAt,
		IsEnabled:    true,
	}); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refreshCalls.Add(1)
		time.Sleep(25 * time.Millisecond)
		if n > 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-trakt-access","refresh_token":"fresh-trakt-refresh","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	dispatcher := NewDispatcher(db, encKey, oauthSrv.Client(), gotrakt.WithBaseURL(oauthSrv.URL))
	binding := contracts.AccountBinding{
		AccountID:    "trakt-auth",
		UserID:       user.ID,
		Provider:     "trakt",
		Enabled:      true,
		AccessToken:  "expired-access",
		RefreshToken: "old-refresh",
		ClientID:     "trakt-client",
		TokenExpiry:  &expiredAt,
	}

	const callers = 5
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dispatcher.OpenClient(ctx, binding)
			if err == nil && c == nil {
				err = fmt.Errorf("nil client returned")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent OpenClient failed: %v", err)
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth refresh request, got %d", got)
	}
}

func TestTraktDispatcher_RefreshUsesPersistedRedirectURIAndRecordsPermanentError(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "trakt-redirect-refresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	encKey := []byte("01234567890123456789012345678901")
	user := &model.User{ID: "trakt-redir-u", Username: "traktredir", PasswordHash: "x"}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(5 * time.Minute)
	encAccess, _ := crypto.Encrypt("expiring-access", encKey)
	encRefresh, _ := crypto.Encrypt("old-refresh", encKey)
	const wantRedirect = "https://dango.example.test/api/v1/integrations/oauth-callback"
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID:           "trakt-auth",
		UserID:       user.ID,
		Tracker:      "trakt",
		AccessToken:  encAccess,
		RefreshToken: encRefresh,
		ClientID:     "trakt-client",
		RedirectURI:  wantRedirect,
		AuthError:    "previous error",
		ExpiresAt:    &soon,
		IsEnabled:    true,
	}); err != nil {
		t.Fatal(err)
	}

	failMode := false
	var gotRedirect string
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		gotRedirect = body["redirect_uri"]
		w.Header().Set("Content-Type", "application/json")
		if failMode {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"redirect_uri: Invalid URL"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"fresh-access","refresh_token":"rotated-refresh","expires_in":86400}`))
	}))
	defer oauthSrv.Close()

	dispatcher := NewDispatcher(db, encKey, oauthSrv.Client(), gotrakt.WithBaseURL(oauthSrv.URL))
	client, err := dispatcher.OpenClient(ctx, contracts.AccountBinding{
		AccountID:    "trakt-auth",
		UserID:       user.ID,
		Provider:     "trakt",
		Enabled:      true,
		AccessToken:  "expiring-access",
		RefreshToken: "old-refresh",
		ClientID:     "trakt-client",
		RedirectURI:  wantRedirect,
		TokenExpiry:  &soon,
	})
	if err != nil || client == nil {
		t.Fatalf("proactive OpenClient failed: %v", err)
	}
	if gotRedirect != wantRedirect {
		t.Fatalf("refresh sent redirect_uri=%q, want %q", gotRedirect, wantRedirect)
	}
	stored, err := db.GetTrackerAuth(ctx, user.ID, "trakt")
	if err != nil || stored == nil {
		t.Fatalf("load updated auth: %v", err)
	}
	if stored.AuthError != "" {
		t.Fatalf("expected auth_error cleared on refresh, got %q", stored.AuthError)
	}
	decRefresh, _ := crypto.Decrypt(stored.RefreshToken, encKey)
	if decRefresh != "rotated-refresh" {
		t.Fatalf("expected rotated refresh token persisted, got %q", decRefresh)
	}

	failMode = true
	expired := time.Now().Add(-time.Minute)
	stored.ExpiresAt = &expired
	if err := db.UpsertTrackerAuth(ctx, stored); err != nil {
		t.Fatal(err)
	}
	_, err = dispatcher.OpenClient(ctx, contracts.AccountBinding{
		AccountID:    "trakt-auth",
		UserID:       user.ID,
		Provider:     "trakt",
		Enabled:      true,
		AccessToken:  "fresh-access",
		RefreshToken: "rotated-refresh",
		ClientID:     "trakt-client",
		RedirectURI:  wantRedirect,
		TokenExpiry:  &expired,
	})
	if err == nil {
		t.Fatal("expected OpenClient error on 400 invalid_grant")
	}
	stored, _ = db.GetTrackerAuth(ctx, user.ID, "trakt")
	if stored == nil || stored.AuthError == "" {
		t.Fatalf("expected auth_error recorded after 400 refresh failure, got %+v", stored)
	}
}
