package database_test

import (
	"context"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestPlaybackRulesDefaultsAndLegacyConfigurations(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	for _, raw := range []string{"", `{}`, `{"rule_user_rating":false}`, `{"scrobble_threshold":0}`, `malformed`} {
		if err := db.SetSetting(ctx, "sync_rules_playback-user", raw); err != nil {
			t.Fatal(err)
		}
		rules, err := db.GetSyncRules(ctx, "playback-user")
		if err != nil || !rules.StartedAt || !rules.FinishedAt || !rules.Repeats || rules.ScrobbleThreshold != 0.85 {
			t.Fatalf("raw %q did not get playback defaults: %+v %v", raw, rules, err)
		}
	}
	if err := db.SaveSyncRules(ctx, "playback-user", &model.SyncRules{ScrobbleThreshold: 0.75}); err != nil {
		t.Fatal(err)
	}
	rules, err := db.GetSyncRules(ctx, "playback-user")
	if err != nil || rules.StartedAt || rules.FinishedAt || rules.Repeats || rules.ScrobbleThreshold != 0.75 {
		t.Fatalf("explicitly disabled playback rules were replaced with defaults: %+v %v", rules, err)
	}
}
