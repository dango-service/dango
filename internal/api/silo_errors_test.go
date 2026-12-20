package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	silosdk "github.com/dango-service/go-silo"
)

func TestSiloPublicErrorsDistinguishQuotaAuthTimeoutAndServerFailure(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		err        error
		status     int
	}{
		{"quota", "source_rate_limited", &silosdk.HTTPError{StatusCode: 429, Endpoint: "progress", RetryAfter: 3 * time.Second}, 429},
		{"authentication", "source_authentication_failed", &silosdk.HTTPError{StatusCode: 401, Endpoint: "progress"}, 502},
		{"permissions", "source_permission_denied", &silosdk.HTTPError{StatusCode: 403, Endpoint: "progress"}, 502},
		{"missing", "source_not_found", &silosdk.HTTPError{StatusCode: 404, Endpoint: "catalog/items/missing"}, 502},
		{"server", "source_unavailable", &silosdk.HTTPError{StatusCode: 503, Endpoint: "progress"}, 502},
		{"unsupported", "source_operation_unsupported", &silosdk.HTTPError{StatusCode: 501, Endpoint: "watchlist"}, 502},
		{"timeout", "source_timeout", context.DeadlineExceeded, 504},
		{"network", "source_unreachable", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, 502},
		{"cancelled", "source_request_cancelled", context.Canceled, 408},
		{"invalid_json", "source_invalid_response", io.ErrUnexpectedEOF, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			rr := httptest.NewRecorder()
			s.writeSiloError(rr, tc.err)
			var body map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rr.Code != tc.status || body["code"] != tc.code {
				t.Fatalf("HTTP %d %s", rr.Code, rr.Body.String())
			}
			if tc.name != "permissions" && strings.Contains(strings.ToLower(rr.Body.String()), "permissions") {
				t.Fatal("false permission advice", rr.Body.String())
			}
			if tc.name == "quota" && (rr.Header().Get("Retry-After") != "3" || body["retry_after_seconds"] != float64(3)) {
				t.Fatal("lost provider delay", rr.Header(), body)
			}
			if body["poll_checkpoint_advanced"] != false {
				t.Fatal("failed request confirmed coverage")
			}
		})
	}
}

func TestSiloCooldownRejectsConcurrentRequestsWithoutCallingUpstream(t *testing.T) {
	var calls atomic.Int64
	s := &Server{httpClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"60"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}}
	call := func() error {
		req, _ := http.NewRequest("GET", "http://silo.test/api/v2/progress", nil)
		req.Header.Set("X-Silo-Client", "Dango")
		resp, err := s.liveHTTPClient().Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 32 {
		group.Add(1)
		go func() {
			defer group.Done()
			var pause *siloCooldownError
			if err := call(); !errors.As(err, &pause) {
				t.Errorf("missing cooldown: %v", err)
			}
		}()
	}
	group.Wait()
	if calls.Load() != 1 {
		t.Fatalf("cooldown let concurrent requests reach Silo: %d", calls.Load())
	}
}

func TestSiloRequestGateHonorsRetryAfterDatesFallbackIsolationAndCancellation(t *testing.T) {
	for _, mode := range []string{"seconds", "date", "zero", "past_date", "missing", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
			gate := &siloRequestGate{blocked: map[string]time.Time{}, now: func() time.Time { return now }}
			header, delay := "5", 5*time.Second
			if mode == "date" {
				header = now.Add(delay).Format(http.TimeFormat)
			}
			if mode == "zero" {
				header, delay = "0", time.Second
			}
			if mode == "past_date" {
				header, delay = now.Add(-time.Second).Format(http.TimeFormat), time.Second
			}
			if mode == "missing" {
				header = ""
				delay = time.Minute
			}
			if mode == "invalid" {
				header = "invalid"
				delay = time.Minute
			}
			calls := 0
			s := &Server{siloRequestGate: gate, httpClient: &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {header}}, Body: io.NopCloser(strings.NewReader("private body"))}, nil
			})}}
			call := func(host string, silo bool, ctx context.Context) (*http.Response, error) {
				r, _ := http.NewRequestWithContext(ctx, "GET", host+"/api/v2/progress", nil)
				if silo {
					r.Header.Set("X-Silo-Client", "Dango")
				}
				return s.liveHTTPClient().Do(r)
			}
			resp, err := call("http://silo.test", true, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			_, err = call("http://silo.test", true, context.Background())
			var paused *siloCooldownError
			if !errors.As(err, &paused) || paused.delay != delay || calls != 1 {
				t.Fatalf("calls=%d error=%v", calls, err)
			}
			resp, err = call("http://other-silo.test", true, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			resp, err = call("http://silo.test", false, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if calls != 3 {
				t.Fatal("blocked unrelated origins or non-Silo requests", calls)
			}
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			_, err = call("http://silo.test", true, cancelled)
			if !errors.Is(err, context.Canceled) || calls != 3 {
				t.Fatal("lost cancellation", calls, err)
			}
			now = now.Add(delay + time.Second)
			resp, err = call("http://silo.test", true, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if calls != 4 {
				t.Fatal("did not resume after cooldown", calls)
			}
		})
	}
}

func TestSiloPollRateLimitPausesRequestsKeepsCheckpointAndThenRecovers(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	s.siloRequestGate = &siloRequestGate{blocked: map[string]time.Time{}, now: func() time.Time { return time.Unix(0, clock.Load()) }}
	var calls atomic.Int64
	var limited atomic.Bool
	limited.Store(true)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"lib","name":"Series","type":"series"}]}`)
		case "/api/v2/progress":
			if limited.Load() {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(429)
				return
			}
			fmt.Fprintf(w, `{"items":[{"media_item_id":"ep","completed":true,"updated_at":%q}]}`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))
		case "/api/v2/catalog/items/ep":
			fmt.Fprint(w, `{"content_id":"ep","type":"episode","title":"Episode","series_id":"series","season_number":1,"episode_number":1}`)
		case "/api/v2/catalog/items/series":
			fmt.Fprint(w, `{"content_id":"series","type":"series","title":"Show","tvdb_id":"100"}`)
		default:
			t.Errorf("unexpected source request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer source.Close()
	cipher, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "rate-conn", UserID: user.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "profile", IsActive: true, AllowedLibs: "[]"}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "rate-trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncShows: true}); err != nil {
		t.Fatal(err)
	}
	routes, _ := json.Marshal(map[string][]string{model.LibraryRouteKey("silo", conn.ID, "lib"): {"trakt"}})
	if err := db.SetSetting(ctx, "sync_routing_"+user.ID, string(routes)); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/sync/poll-scan?source=silo"
	first := siloCall(s, session, "POST", path, nil)
	if first.Code != 429 || first.Header().Get("Retry-After") != "5" || strings.Contains(first.Body.String(), "permissions") {
		t.Fatal(first.Code, first.Body.String())
	}
	before := calls.Load()
	second := siloCall(s, session, "POST", path, nil)
	if second.Code != 429 || calls.Load() != before || !strings.Contains(second.Body.String(), `"cooldown_active":true`) {
		t.Fatalf("cooldown still called source: %d -> %d, HTTP %d %s", before, calls.Load(), second.Code, second.Body.String())
	}
	checkpointKey := "silo_playback_checkpoint_" + user.ID + "_" + conn.ID
	if checkpoint, err := db.GetSetting(ctx, checkpointKey); err != nil || checkpoint != "" {
		t.Fatal("429 advanced checkpoint", checkpoint, err)
	}
	// Repeated scheduled attempts are expected pauses, not new WARN failures.
	var running sync.Map
	s.launchScheduledScan(ctx, user, "poll", &running)
	s.backgroundTasksWG.Wait()
	sawDeferred := false
	for _, entry := range s.logBuf.GetAll() {
		if strings.Contains(entry.Message, "(silo) deferred:") {
			sawDeferred = true
			if entry.Level != "DEBUG" {
				t.Fatal("cooldown spammed operational logs", entry)
			}
		}
	}
	if !sawDeferred {
		t.Fatal("scheduled cooldown did not produce a diagnostic entry")
	}
	if calls.Load() != before {
		t.Fatal("scheduled pause contacted source")
	}
	limited.Store(false)
	clock.Add(int64(6 * time.Second))
	third := siloCall(s, session, "POST", path, nil)
	if third.Code != 200 || !strings.Contains(third.Body.String(), `"poll_checkpoint_advanced":true`) {
		t.Fatal(third.Code, third.Body.String())
	}
	if checkpoint, err := db.GetSetting(ctx, checkpointKey); err != nil || checkpoint == "" {
		t.Fatal("recovered scan did not advance", checkpoint, err)
	}
	items, err := db.GetOutboxEvents(ctx, user.ID, 20, 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("unexpected recovered tasks=%d err=%v", len(items), err)
	}
}
