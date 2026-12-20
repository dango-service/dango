package anilist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	goanilist "github.com/dango-service/go-anilist"
)

func TestPlaybackRetryDoesNotOverwriteLaterRemoteProgress(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "retry-viewer", Username: "retry-viewer", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("playback-retry-test")
	token, err := crypto.Encrypt("token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "anilist", AccessToken: token, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	remoteProgress, writes := 4, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		data := map[string]any{}
		switch {
		case strings.Contains(request.Query, "Viewer"):
			data["Viewer"] = map[string]any{"id": 777, "name": user.Username}
		case request.Variables["id"] != nil:
			data["Media"] = map[string]any{"id": 10, "episodes": 12, "status": "FINISHED", "title": map[string]any{"romaji": "Retry anime"}}
		case request.Variables["userId"] != nil:
			data["MediaList"] = map[string]any{"id": 1, "mediaId": 10, "progress": remoteProgress, "status": "CURRENT"}
		case strings.Contains(request.Query, "mutation"):
			writes++
			if writes == 1 {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
			remoteProgress = int(request.Variables["progress"].(float64))
			data["SaveMediaListEntry"] = map[string]any{"id": 1, "mediaId": 10, "progress": remoteProgress, "status": "CURRENT"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	dispatcher := NewDispatcher(db, key, server.Client(), goanilist.WithBaseURL(server.URL))
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:100:s1":{"anilist:10":{"1-12":"1-12"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	dispatcher.SetMappingsService(mappings.NewService(dataDir, nil))
	item := &model.OutboxItem{ID: "failed-ep5", UserID: user.ID, Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Retry anime", SeasonNumber: 1, EpisodeNumber: 5}
	if err := dispatcher.Dispatch(ctx, item); err == nil || writes != 1 {
		t.Fatalf("setup did not fail the episode 5 write: writes=%d err=%v", writes, err)
	}
	// A later manual Dango/AniList correction does not produce another
	// playback plan, so checking only the newest playback row is insufficient.
	remoteProgress = 6
	if err := dispatcher.Dispatch(ctx, item); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("obsolete retry was not superseded: %v", err)
	}
	if remoteProgress != 6 || writes != 1 {
		t.Fatalf("retry replaced newer progress: progress=%d writes=%d", remoteProgress, writes)
	}
}
