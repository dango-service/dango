package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func TestReadingWebhookWorkerUsesDedicatedRouteWithLegacyFlagOff(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	secret, err := crypto.Encrypt("fixture-access", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "reading-" + tracker, UserID: user.ID, Tracker: tracker, AccessToken: secret, IsEnabled: true, SyncManga: false}); err != nil {
			t.Fatal(err)
		}
	}
	token := "dango_tok_reading_worker_routes_fixture"
	if err := db.CreateUserToken(ctx, &model.UserToken{TokenHash: auth.HashToken(token), UserID: user.ID, Name: "reader", TokenPrefix: token[:16]}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"title":"Cómo criar villanos correctamente","media_type":"manga","chapter":30,"identifiers":{"mal":188109},"trackers":["myanimelist"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("webhook: %d %s", rr.Code, rr.Body.String())
	}
	items, err := s.outboxRepo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("queued=%v err=%v", items, err)
	}
	item := items[0]
	var writes atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !strings.Contains(req.URL.Host, "myanimelist") {
			return nil, fmt.Errorf("unexpected provider: %s", req.URL.Host)
		}
		state := map[string]any{"status": "reading", "num_chapters_read": 29, "num_volumes_read": 0, "start_date": "2026-11-01"}
		if req.Method != http.MethodGet {
			if req.Method != http.MethodPatch {
				return nil, fmt.Errorf("unexpected mutation method: %s", req.Method)
			}
			if err := req.ParseForm(); err != nil {
				return nil, err
			}
			if req.Form.Get("num_chapters_read") != "30" {
				return nil, fmt.Errorf("wrong chapter payload: %v", req.Form)
			}
			state["num_chapters_read"] = 30
			writes.Add(1)
			data, _ := json.Marshal(state)
			return watchlistResponse(req, string(data)), nil
		}
		data, _ := json.Marshal(map[string]any{"id": 188109, "title": "Fixture", "num_chapters": 100, "my_list_status": state})
		return watchlistResponse(req, string(data)), nil
	})}
	dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, client, nil, nil, nil, nil)
	// Both accounts must agree with webhook ingress despite the old false flag.
	for _, tracker := range []string{"anilist", "myanimelist", "mal"} {
		probe := item
		probe.Tracker = tracker
		if eligible, err := dispatcher.IsEligible(ctx, &probe); err != nil || !eligible {
			t.Fatalf("tracker=%s eligible=%v err=%v", tracker, eligible, err)
		}
	}
	for _, kind := range []string{"manhwa", "manhua", "novel", "oneshot", "reading", "chapter"} {
		probe := item
		probe.MediaType = kind
		if eligible, err := dispatcher.IsEligible(ctx, &probe); err != nil || !eligible {
			t.Fatalf("reading kind=%s eligible=%v err=%v", kind, eligible, err)
		}
	}
	for _, kind := range []string{"anime", "rate_manga"} {
		probe := item
		probe.MediaType = kind
		if eligible, err := dispatcher.IsEligible(ctx, &probe); err != nil || eligible {
			t.Fatalf("unrelated permission changed: kind=%s eligible=%v err=%v", kind, eligible, err)
		}
	}
	storedAuth, err := db.GetTrackerAuth(ctx, user.ID, "myanimelist")
	if err != nil {
		t.Fatal(err)
	}
	storedAuth.IsEnabled = false
	if err := db.UpsertTrackerAuth(ctx, storedAuth); err != nil {
		t.Fatal(err)
	}
	if eligible, err := dispatcher.IsEligible(ctx, &item); err != nil || eligible {
		t.Fatalf("disabled account eligible=%v err=%v", eligible, err)
	}
	storedAuth.IsEnabled = true
	if err := db.UpsertTrackerAuth(ctx, storedAuth); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{`); err != nil {
		t.Fatal(err)
	}
	if eligible, err := dispatcher.IsEligible(ctx, &item); err != nil || !eligible {
		t.Fatalf("route read failure must reach worker retry handling: eligible=%v err=%v", eligible, err)
	}
	if err := dispatcher.Dispatch(ctx, &item); err == nil || writes.Load() != 0 {
		t.Fatalf("invalid routes wrote: err=%v", err)
	}
	invalidReq := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
	invalidReq.Header.Set("Authorization", "Bearer "+token)
	invalidResponse := httptest.NewRecorder()
	s.ServeHTTP(invalidResponse, invalidReq)
	if invalidResponse.Code != http.StatusInternalServerError {
		t.Fatalf("invalid routes: %d %s", invalidResponse.Code, invalidResponse.Body.String())
	}
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"__manga_reading__":[]}`); err != nil {
		t.Fatal(err)
	}
	if eligible, err := dispatcher.IsEligible(ctx, &item); err != nil || eligible {
		t.Fatalf("disabled route eligible=%v err=%v", eligible, err)
	}
	if err := dispatcher.Dispatch(ctx, &item); err == nil || writes.Load() != 0 {
		t.Fatalf("disabled route wrote: err=%v writes=%d", err, writes.Load())
	}
	blocked := httptest.NewRecorder()
	blockedReq := httptest.NewRequest(http.MethodPost, "/api/v1/scrobble/reading", bytes.NewReader(body))
	blockedReq.Header.Set("Authorization", "Bearer "+token)
	s.ServeHTTP(blocked, blockedReq)
	if blocked.Code != http.StatusConflict {
		t.Fatalf("disabled route: %d %s", blocked.Code, blocked.Body.String())
	}
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, `{"__manga_reading__":["mal"]}`); err != nil {
		t.Fatal(err)
	}
	// The already queued task must recover without requeueing or changing auth.
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET updated_at=? WHERE id=?`, time.Now().UTC().Add(-20*time.Minute), item.ID); err != nil {
		t.Fatal(err)
	}
	engine := outbox.NewEngine(s.outboxRepo, dispatcher)
	engine.Start(ctx)
	defer engine.Stop()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id=?`, item.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "completed" {
			if writes.Load() != 1 {
				t.Fatalf("writes=%d", writes.Load())
			}
			stored, err := db.GetTrackerAuth(ctx, user.ID, "myanimelist")
			if err != nil || stored.SyncManga {
				t.Fatalf("legacy flag was mutated: %v %v", stored, err)
			}
			return
		}
		if status != "pending" && status != "processing" {
			t.Fatalf("unexpected status: %s", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("accepted chapter stayed pending instead of completing")
}
