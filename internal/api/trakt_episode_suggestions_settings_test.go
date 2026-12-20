package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestTraktEpisodeSuggestionsSyncOptions(t *testing.T) {
	srv, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	other := &model.User{ID: "other-user", Username: "other-user", Enabled: true, Role: "user"}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	settings, err := db.GetSyncSettings(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings.AutoComplete = false
	settings.AllowRollback = true
	settings.MirrorSeriesInAnime = true
	settings.BackfillPreviousEpisodes = true
	if err := db.UpsertSyncSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	rules, err := db.GetSyncRules(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules.ExcludedTags = []string{"keep-me"}
	if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string) map[string]any {
		t.Helper()
		response := httptest.NewRecorder()
		srv.ServeHTTP(response, authenticatedRequest(method, path, session, strings.NewReader(body)))
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
		}
		var result map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	assertReturned := func(want bool) {
		t.Helper()
		options := request(http.MethodGet, "/api/v1/integrations/sync-options", "")
		integrations := request(http.MethodGet, "/api/v1/integrations", "")
		syncData, ok := integrations["sync"].(map[string]any)
		if !ok || options["trakt_episode_suggestions"] != want || syncData["trakt_episode_suggestions"] != want {
			t.Fatalf("suggestion setting missing or incorrect: options=%+v sync=%+v", options, syncData)
		}
		if options["auto_complete"] != false || options["allow_rollback"] != false || options["mirror_series_in_anime"] != false || options["backfill_previous_episodes"] != true {
			t.Fatalf("partial update reset independent options: %+v", options)
		}
		if tags, ok := options["excluded_tags"].([]any); !ok || len(tags) != 1 || tags[0] != "keep-me" {
			t.Fatalf("partial update reset matching rules: %+v", options)
		}
	}
	assertReturned(false)
	enabled := request(http.MethodPost, "/api/v1/integrations/sync-options", `{"user_id":"other-user","trakt_episode_suggestions":true}`)
	if saved, ok := enabled["settings"].(map[string]any); !ok || saved["trakt_episode_suggestions"] != true {
		t.Fatalf("save response omitted enabled preference: %+v", enabled)
	}
	assertReturned(true)
	otherSettings, err := db.GetSyncSettings(ctx, other.ID)
	if err != nil || otherSettings == nil || otherSettings.TraktEpisodeSuggestions {
		t.Fatalf("preference escaped authenticated user scope: %+v, %v", otherSettings, err)
	}
	// Existing clients omit this new option when updating unrelated preferences.
	request(http.MethodPost, "/api/v1/integrations/sync-options", `{"auto_rewatch":false}`)
	assertReturned(true)
	request(http.MethodPost, "/api/v1/integrations/sync-options", `{"trakt_episode_suggestions":false}`)
	assertReturned(false)
	invalid := httptest.NewRecorder()
	srv.ServeHTTP(invalid, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session,
		strings.NewReader(`{"trakt_episode_suggestions":"true","allow_rollback":false}`)))
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid suggestion toggle accepted: %d %s", invalid.Code, invalid.Body.String())
	}
	assertReturned(false)
}
