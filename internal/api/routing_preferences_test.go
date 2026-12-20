package api

import (
	"context"
	"encoding/json"
	"testing"
)

func TestRoutingWarningPreferencePersistsWithoutReplacingRoutes(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	const original = `{"library:fixture":["trakt"]}`
	key := "sync_routing_" + user.ID
	preferenceKey := "sync_routing_warn_overlap_" + user.ID
	if err := db.SetSetting(ctx, key, original); err != nil {
		t.Fatal(err)
	}
	rr := siloCall(s, session, "GET", "/api/v1/sync/routing", nil)
	var response SyncRoutingResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || rr.Code != 200 || !response.WarnSourceOverlap {
		t.Fatal(rr.Code, rr.Body.String(), err)
	}
	rr = siloCall(s, session, "POST", "/api/v1/sync/routing", map[string]any{"warn_source_overlap": false})
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	routes, err := db.GetSetting(ctx, key)
	if err != nil || routes != original {
		t.Fatalf("preference-only update replaced routes: %q %v", routes, err)
	}
	restarted := NewServer(s.cfg, db)
	rr = siloCall(restarted, session, "GET", "/api/v1/sync/routing", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || rr.Code != 200 || response.WarnSourceOverlap {
		t.Fatal("preference lost after restart", rr.Body.String(), err)
	}
	// Fail one of a combined route/preference write: neither change may survive.
	if _, err := db.SQLDB().ExecContext(ctx, `CREATE TRIGGER deny_overlap_preference BEFORE UPDATE ON system_settings WHEN NEW.key LIKE 'sync_routing_warn_overlap_%' BEGIN SELECT RAISE(ABORT,'denied'); END`); err != nil {
		t.Fatal(err)
	}
	rr = siloCall(s, session, "POST", "/api/v1/sync/routing", map[string]any{"routing": map[string][]string{"new": {"simkl"}}, "warn_source_overlap": true})
	if rr.Code != 500 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	routes, err = db.GetSetting(ctx, key)
	if err != nil || routes != original {
		t.Fatal("failed preference update changed routes", routes, err)
	}
	preference, err := db.GetSetting(ctx, preferenceKey)
	if err != nil || preference != "false" {
		t.Fatal("failed update changed preference", preference, err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `DROP TRIGGER deny_overlap_preference`); err != nil {
		t.Fatal(err)
	}
	rr = siloCall(s, session, "POST", "/api/v1/sync/routing", map[string]any{"warn_source_overlap": true})
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	preference, err = db.GetSetting(ctx, preferenceKey)
	if err != nil || preference != "true" {
		t.Fatal("cannot restore warnings", preference, err)
	}
	if other, err := db.GetSetting(ctx, "sync_routing_warn_overlap_other-user"); err != nil || other != "" {
		t.Fatal("preference leaked to another user", other, err)
	}
}
