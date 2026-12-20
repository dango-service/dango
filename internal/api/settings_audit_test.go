package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestSettingsAuditRoundTripDryRunRestartAndAtomicFailure(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	request := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, authenticatedRequest("POST", "/api/v1/integrations/sync-options", session, strings.NewReader(body)))
		return w
	}
	w := request(`{"rule_progress":false,"rule_status":false,"watchlist_sync":true,"auto_resume_abandoned":false,"dry_run":true,"scan_modes":[]}`)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	rules, err := db.GetSyncRules(ctx, user.ID)
	if err != nil || rules.ProgressEnabled() || rules.StatusEnabled() || rules.WatchlistSync == nil || !*rules.WatchlistSync {
		t.Fatal(rules, err)
	}
	if len(s.loadSyncTriggerSettings(ctx, user.ID).ScanModes) != 0 {
		t.Fatal("all disabled modes reenabled a webhook")
	}
	restarted := NewServer(s.cfg, db)
	engine := outbox.NewEngine(outbox.NewRepository(db.SQLDB()), nil)
	restarted.SetOutboxEngine(engine)
	if !restarted.isDryRun.Load() || !engine.IsDryRun() {
		t.Fatal("simulation mode lost on restart/engine attachment")
	}
	for _, path := range []string{"/api/v1/integrations", "/api/v1/integrations/sync-options"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, authenticatedRequest("GET", path, session, nil))
		var data map[string]any
		json.Unmarshal(w.Body.Bytes(), &data)
		if path == "/api/v1/integrations" {
			data = data["sync"].(map[string]any)
		}
		if data["rule_progress"] != false || data["rule_status"] != false || data["watchlist_sync"] != true || data["dry_run"] != true {
			t.Fatal(path, data)
		}
	}
	for _, body := range []string{`{"rule_progress":"false"}`, `{"auto_complete":false,"search_fallback_threshold":101}`, `{"excluded_tags":false}`, `{"search_fallback_threshold":85.7}`} {
		if w := request(body); w.Code != 400 {
			t.Fatalf("invalid settings accepted: %s %d", body, w.Code)
		}
	}
	export := httptest.NewRecorder()
	s.ServeHTTP(export, authenticatedRequest("GET", "/api/v1/config", session, nil))
	var snapshot struct {
		ImportSupported bool `json:"import_supported"`
		Sync            struct {
			AutoResume bool `json:"auto_resume_abandoned"`
		} `json:"sync"`
		Rules struct {
			Progress bool `json:"rule_progress"`
		} `json:"rules"`
	}
	body := export.Body.String()
	jsonStart := strings.Index(body, "{")
	if export.Code != 200 || jsonStart < 0 {
		t.Fatal("diagnostic export failed", export.Code, body)
	}
	if err := json.Unmarshal([]byte(body[jsonStart:]), &snapshot); err != nil || snapshot.ImportSupported || snapshot.Sync.AutoResume || snapshot.Rules.Progress {
		t.Fatal("diagnostic export misrepresented saved settings", snapshot, err)
	}
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER reject_preference BEFORE INSERT ON system_settings WHEN NEW.key='sync_triggers_` + user.ID + `' BEGIN SELECT RAISE(ABORT,'audit settings persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	w = request(`{"auto_complete":false,"rule_progress":true,"dry_run":false}`)
	if w.Code != 500 {
		t.Fatal(w.Code, w.Body.String())
	}
	settings, _ := db.GetSyncSettings(ctx, user.ID)
	rules, _ = db.GetSyncRules(ctx, user.ID)
	if !settings.AutoComplete || rules.ProgressEnabled() || !s.isDryRun.Load() {
		t.Fatalf("partial save escaped rollback: %+v %+v", settings, rules)
	}
}

func TestSettingsAuditWatchlistInheritsRoutesAndRechecksWorker(t *testing.T) {
	f := newWatchlistActivationFixture(t)
	ctx := context.Background()
	routes := map[string][]string{model.LibraryRouteKey("silo", "silo", "anime"): {"anilist"}, model.LibraryRouteKey("plex", "other", "anime"): {"myanimelist"}}
	raw, _ := json.Marshal(routes)
	if err := f.db.SetSetting(ctx, "sync_routing_"+f.user.ID, string(raw)); err != nil {
		t.Fatal(err)
	}
	if w := f.call("POST", "/api/v1/integrations/sync-options", `{"watchlist_sync":true,"scan_modes":["webhook"]}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	// Exercise the dedicated scheduled entry point, without a manual import.
	f.s.launchScheduledWatchlist(ctx, f.user, &sync.Map{})
	f.s.backgroundTasksWG.Wait()
	if f.reads.Load() != 2 {
		t.Fatal("scheduled fallback did not read both Silo lists", f.reads.Load())
	}
	items, err := f.db.GetOutboxEvents(ctx, f.user.ID, 20, 0)
	if err != nil || len(items) != 1 || items[0].Tracker != "anilist" {
		t.Fatal(items, err)
	}
	event := items[0].ID
	if ok, err := f.db.WatchlistIntentPolicyEnabled(ctx, event); err != nil || !ok {
		t.Fatal("inherited route not eligible", ok, err)
	}
	routes[model.LibraryRouteKey("silo", "silo", "anime")] = []string{}
	raw, _ = json.Marshal(routes)
	f.db.SetSetting(ctx, "sync_routing_"+f.user.ID, string(raw))
	if ok, err := f.db.WatchlistIntentPolicyEnabled(ctx, event); err != nil || ok {
		t.Fatal("disabled playback route still permitted planning", ok, err)
	}
	if w := f.call(http.MethodPost, "/api/v1/integrations/sync-options", `{"watchlist_sync":false}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if ok, err := f.db.WatchlistIntentPolicyEnabled(ctx, event); err != nil || ok {
		t.Fatal("disabled setting still permitted planning", ok, err)
	}
}
