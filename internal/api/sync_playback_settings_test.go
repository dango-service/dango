package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlaybackSettingsRoundTripAndPartialUpdates(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for _, enabled := range []bool{false, true, false} {
		body := fmt.Sprintf(`{"rule_started_at":%t,"rule_finished_at":%t,"rule_repeats":%t,"scrobble_threshold":0.9}`, enabled, enabled, enabled)
		for _, update := range []string{body, `{"poll_interval":90}`} {
			res := httptest.NewRecorder()
			s.ServeHTTP(res, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, strings.NewReader(update)))
			if res.Code != http.StatusOK {
				t.Fatalf("settings update=%d: %s", res.Code, res.Body.String())
			}
		}
		rules, err := db.GetSyncRules(ctx, user.ID)
		if err != nil || rules.StartedAt != enabled || rules.FinishedAt != enabled || rules.Repeats != enabled || rules.ScrobbleThreshold != 0.9 {
			t.Fatalf("playback preferences were not preserved: %+v %v", rules, err)
		}
		for _, path := range []string{"/api/v1/integrations/sync-options", "/api/v1/integrations"} {
			res := httptest.NewRecorder()
			s.ServeHTTP(res, authenticatedRequest(http.MethodGet, path, session, nil))
			var data map[string]any
			if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil || res.Code != http.StatusOK {
				t.Fatalf("settings GET %s=%d: %s %v", path, res.Code, res.Body.String(), err)
			}
			if path == "/api/v1/integrations" {
				data, _ = data["sync"].(map[string]any)
			}
			for _, key := range []string{"rule_started_at", "rule_finished_at", "rule_repeats"} {
				if data[key] != enabled {
					t.Fatalf("%s lost %s=%v: %+v", path, key, enabled, data)
				}
			}
			if data["scrobble_threshold"] != 0.9 {
				t.Fatalf("%s lost scrobble threshold: %+v", path, data)
			}
		}
	}
}

func TestPlaybackSettingsRejectInvalidValuesBeforeWrites(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	for _, body := range []string{
		`{"rule_started_at":"true"}`, `{"rule_finished_at":1}`, `{"rule_repeats":null}`,
		`{"scrobble_threshold":0}`, `{"scrobble_threshold":-0.2}`, `{"scrobble_threshold":1.1}`,
		`{"scrobble_threshold":"0.9"}`, `{"scrobble_threshold":null}`,
	} {
		res := httptest.NewRecorder()
		s.ServeHTTP(res, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, strings.NewReader(body)))
		if res.Code != http.StatusBadRequest {
			t.Fatalf("invalid options %s returned %d: %s", body, res.Code, res.Body.String())
		}
	}
	rules, err := db.GetSyncRules(context.Background(), user.ID)
	if err != nil || !rules.StartedAt || !rules.FinishedAt || !rules.Repeats || rules.ScrobbleThreshold != 0.85 {
		t.Fatalf("invalid options changed defaults: %+v %v", rules, err)
	}
}
