package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-jellyfin"
)

func TestJellyfinCompletionDistinguishesMissingAndZeroPositions(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         bool
	}{
		{"missing position with ticks runtime", `"RunTimeTicks":10000000000,"PlayedToCompletion":true`, true},
		{"explicit zero with completed flag", `"RunTimeTicks":10000000000,"PlaybackPositionTicks":0,"PlayedToCompletion":true`, false},
		{"twenty percent with completed flag", `"RunTimeTicks":10000000000,"PlaybackPositionTicks":2000000000,"PlayedToCompletion":true`, false},
		{"eighty five percent ticks", `"RunTimeTicks":10000000000,"PlaybackPositionTicks":8500000000`, true},
		{"clock position and ticks runtime", `"RunTimeTicks":10000000000,"PlaybackPosition":"00:14:10"`, true},
		{"low clock position and ticks runtime", `"RunTimeTicks":10000000000,"PlaybackPosition":"00:03:20","PlayedToCompletion":true`, false},
		{"ticks position and clock runtime", `"RunTime":"00:16:40","PlaybackPositionTicks":8500000000`, true},
		{"explicit zero clock", `"RunTime":"00:16:40","PlaybackPosition":"00:00:00","PlayedToCompletion":true`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"NotificationType":"PlaybackStop",`+tc.fields+`}`))
			payload, err := jellyfin.ParseWebhook(req)
			if err != nil {
				t.Fatal(err)
			}
			if got := jellyfinPlaybackComplete(payload, 0.85); got != tc.want {
				t.Fatalf("completion=%v want=%v, payload=%+v", got, tc.want, payload)
			}
		})
	}
}

func TestJellyfinThresholdAndPlayCountDeduplicateProgressStopAndPull(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	start := time.Now().UTC().Add(-2 * time.Minute)
	position, playCount, lastPlayed := int64(2000000000), 2, start
	item := func() map[string]any {
		return map[string]any{
			"Id": "episode", "Type": "Episode", "Name": "One", "SeriesId": "series", "ParentId": "series",
			"SeriesName": "One episode anime", "IndexNumber": 1, "ParentIndexNumber": 1, "RunTimeTicks": int64(10000000000),
			"UserData": map[string]any{"Played": true, "PlayCount": playCount, "PlaybackPositionTicks": position, "LastPlayedDate": lastPlayed.Format(time.RFC3339Nano)},
		}
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{item()}, "TotalRecordCount": 1})
		case "/Users/profile/Items/episode":
			_ = json.NewEncoder(w).Encode(item())
		case "/Users/profile/Items/series":
			_, _ = w.Write([]byte(`{"Id":"series","Type":"Series","Name":"One episode anime","ParentId":"library","ProviderIds":{"Tvdb":"600"},"Genres":["Anime"]}`))
		case "/Users/profile/Items/library":
			_, _ = w.Write([]byte(`{"Id":"library","Type":"CollectionFolder","Name":"Anime"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{ID: "threshold-jf", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL,
		ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: user.Username, WebhookSecret: "threshold-secret", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	configureReaderTestTracker(t, db, user.ID, "anilist", true, false)
	if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:600:s1":{"anilist:60":{"1-1":"1-1"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
	webhook := func(kind string, completed bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"NotificationType":%q,"UserId":"profile","Username":%q,"ItemId":"episode","ItemType":"Episode","SeriesName":"One episode anime","SeasonNumber":1,"EpisodeNumber":1,"RunTimeTicks":10000000000,"PlaybackPositionTicks":%d,"PlayedToCompletion":%t,"UtcTimestamp":%q}`, kind, user.Username, position, completed, lastPlayed.Format(time.RFC3339Nano))
		res := httptest.NewRecorder()
		s.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/threshold-secret", strings.NewReader(body)))
		var result struct {
			Queued int `json:"queued_tasks"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &result) != nil {
			t.Fatalf("%s webhook=%d: %s", kind, res.Code, res.Body.String())
		}
		return result.Queued
	}
	pull := func() int {
		t.Helper()
		req := authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=jellyfin", session, nil)
		req = req.WithContext(context.WithValue(context.WithValue(req.Context(), scanWatchlistKey("jellyfin"), true), serverRatingContextKey("jellyfin"), true))
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		var result struct {
			Queued int `json:"tasks_queued"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &result) != nil {
			t.Fatalf("pull=%d: %s", res.Code, res.Body.String())
		}
		return result.Queued
	}
	if queued := webhook("PlaybackProgress", true); queued != 0 {
		t.Fatalf("20%% progress trusted the previous Played state: queued=%d", queued)
	}
	if queued := webhook("UserDataSaved", false); queued != 0 {
		t.Fatalf("a saved rating/favorite at 20%% trusted the previous Played state: queued=%d", queued)
	}
	if queued := pull(); queued != 0 {
		t.Fatalf("20%% pull trusted the previous Played state: queued=%d", queued)
	}
	position, lastPlayed = 8500000000, start.Add(20*time.Second)
	if queued := webhook("PlaybackProgress", false); queued != 1 {
		t.Fatalf("85%% progress did not queue its play: queued=%d", queued)
	}
	if queued := pull(); queued != 0 {
		t.Fatalf("85%% pull duplicated the progress notification: queued=%d", queued)
	}
	position, lastPlayed = 9000000000, start.Add(30*time.Second)
	if queued := webhook("PlaybackProgress", false); queued != 0 {
		t.Fatalf("90%% progress duplicated its play: queued=%d", queued)
	}
	position, lastPlayed = 9500000000, start.Add(40*time.Second)
	if queued := webhook("PlaybackStop", true); queued != 0 {
		t.Fatalf("stop duplicated its play: queued=%d", queued)
	}
	position = 0
	if queued := pull(); queued != 0 {
		t.Fatalf("pull after stop duplicated its play: queued=%d", queued)
	}
	// A new per-item PlayCount is a separate viewing, even for a one-episode work.
	position, playCount, lastPlayed = 8500000000, 3, start.Add(time.Minute)
	if queued := webhook("PlaybackProgress", false); queued != 1 {
		t.Fatalf("a new play was collapsed into the prior play: queued=%d", queued)
	}
	events, err := db.GetOutboxEvents(ctx, user.ID, 10, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("expected exactly two real plays: %+v %v", events, err)
	}
	for _, event := range events {
		observation, err := db.GetPlaybackObservation(ctx, event.ID)
		if err != nil || observation == nil || !strings.HasPrefix(observation.SourceKey, "jellyfin:") {
			t.Fatalf("Jellyfin occurrence did not retain its provider: %+v %v", observation, err)
		}
	}
	position, playCount, lastPlayed = 0, 4, start.Add(70*time.Second)
	if queued := webhook("UserDataSaved", false); queued != 1 {
		t.Fatalf("an explicitly watched saved item did not queue: queued=%d", queued)
	}
	// Older templates without a stable identity wait for the stop notification.
	position, playCount, lastPlayed = 8500000000, 0, start.Add(90*time.Second)
	if queued := webhook("PlaybackProgress", false); queued != 0 {
		t.Fatalf("progress without a play identity created an occurrence: queued=%d", queued)
	}
	if queued := pull(); queued != 0 {
		t.Fatalf("an ongoing resume without a play identity created an occurrence: queued=%d", queued)
	}
	if queued := webhook("PlaybackStop", false); queued != 1 {
		t.Fatalf("stop without a play identity did not queue: queued=%d", queued)
	}
	position = 0
	if queued := pull(); queued != 0 {
		t.Fatalf("pull duplicated the stop's canonical LastPlayedDate: queued=%d", queued)
	}
}
