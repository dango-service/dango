package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

// TestLogging_BufferLimitsAndChronology verifies buffer retention limits,
// dual buffer isolation, and monotonic arrival sequence ordering under timestamp ties.
func TestLogging_BufferLimitsAndChronology(t *testing.T) {
	maxSize := 10
	buf := NewLogBuffer(maxSize)

	// Fill operational and debug buffers beyond capacity
	for i := 0; i < 25; i++ {
		buf.Add("INFO", "CORE", fmt.Sprintf("operational-%d", i))
		buf.Add("DEBUG", "POLL", fmt.Sprintf("debug-%d", i))
	}

	if len(buf.operationalBuf) != maxSize {
		t.Fatalf("expected operationalBuf len %d, got %d", maxSize, len(buf.operationalBuf))
	}
	if len(buf.debugBuf) != maxSize {
		t.Fatalf("expected debugBuf len %d, got %d", maxSize, len(buf.debugBuf))
	}

	// Tie all visible timestamps to test sequence ordering
	for i := range buf.operationalBuf {
		buf.operationalBuf[i].Timestamp = "2026-11-23 12:00:00"
	}
	for i := range buf.debugBuf {
		buf.debugBuf[i].Timestamp = "2026-11-23 12:00:00"
	}

	all := buf.GetAll()
	if len(all) != 2*maxSize {
		t.Fatalf("expected %d entries, got %d", 2*maxSize, len(all))
	}

	// Verify monotonic sequence ordering
	for i := 1; i < len(all); i++ {
		if all[i-1].seq >= all[i].seq {
			t.Fatalf("expected strict arrival sequence ordering: entry %d (seq %d) >= entry %d (seq %d)",
				i-1, all[i-1].seq, i, all[i].seq)
		}
	}
}

// TestLogging_TitleDoesNotDistortSeverityOrModule verifies that media titles containing
// words like "fatal", "error", "debug", or "webhook" do not alter log levels or module tags.
func TestLogging_TitleDoesNotDistortSeverityOrModule(t *testing.T) {
	buf := NewLogBuffer(20)
	writer := &logWriter{buf: buf}

	lines := []struct {
		input       string
		expectedLvl string
		expectedMod string
	}{
		{
			input:       `outbox engine: sync completed tracker=trakt title="Fatal Error: The Movie" source=tvdb:100 S01E01 target=trakt:40 S01E01`,
			expectedLvl: "SYNC",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: sync needs review tracker=simkl title="Debugging Error in Tokyo" source=tvdb:200 S02E03: media match requires user review`,
			expectedLvl: "WARN",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: sync failed permanently tracker=mal title="Normal Title" source=tvdb:300 S01E01 target=mal:50: http 404`,
			expectedLvl: "ERROR",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: sync attempt failed tracker=anilist title="Webhook Story" source=tvdb:400 S01E01 target=al:60 attempt=1/3: timeout`,
			expectedLvl: "WARN",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: mark simulated error for evt-1: database is locked`,
			expectedLvl: "ERROR",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: supersede evt-2: database is locked`,
			expectedLvl: "ERROR",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: skip unlisted reading work evt-3: database is locked`,
			expectedLvl: "ERROR",
			expectedMod: "OUTBOX",
		},
		{
			input:       `outbox engine: skipped unlisted reading work tracker=simkl user=alice title="Unlisted Manga" chapter=5`,
			expectedLvl: "INFO",
			expectedMod: "OUTBOX",
		},
	}

	for _, tc := range lines {
		buf.mu.Lock()
		buf.operationalBuf = nil
		buf.debugBuf = nil
		buf.mu.Unlock()

		if _, err := writer.Write([]byte(tc.input)); err != nil {
			t.Fatal(err)
		}
		entries := buf.GetAll()
		if len(entries) != 1 {
			t.Fatalf("expected 1 entry for %q, got %d", tc.input, len(entries))
		}
		if entries[0].Level != tc.expectedLvl {
			t.Errorf("input %q: expected level %s, got %s", tc.input, tc.expectedLvl, entries[0].Level)
		}
		if entries[0].Module != tc.expectedMod {
			t.Errorf("input %q: expected module %s, got %s", tc.input, tc.expectedMod, entries[0].Module)
		}
	}
}

// TestLogging_QueueDoesNotEmitSYNC verifies that enqueueing playback (webhooks, polls)
// records operational/debug events but NEVER records remote success (SYNC).
func TestLogging_QueueDoesNotEmitSYNC(t *testing.T) {
	buf := NewLogBuffer(20)
	s := &Server{logBuf: buf}

	// Webhook enqueue
	s.Log("INFO", "WEBHOOK", `Plex scrobble queued: "Frieren" reported S01E01, catalog S01E01 for user "alice" (1 queued, 0 awaiting review; trackers [trakt])`)
	// Poll enqueue
	s.Log("DEBUG", "POLL", `Poll scan queued active playback: "Frieren" S01E01 for user "alice"`)

	syncEntries := buf.GetFiltered("SYNC", "")
	if len(syncEntries) > 0 {
		t.Fatalf("expected 0 SYNC entries from queueing, got %d: %v", len(syncEntries), syncEntries)
	}

	infoEntries := buf.GetFiltered("INFO", "")
	if len(infoEntries) != 1 || infoEntries[0].Module != "WEBHOOK" {
		t.Fatalf("expected 1 INFO WEBHOOK entry, got %v", infoEntries)
	}

	debugEntries := buf.GetFiltered("DEBUG", "")
	if len(debugEntries) != 1 || debugEntries[0].Module != "POLL" {
		t.Fatalf("expected 1 DEBUG POLL entry, got %v", debugEntries)
	}
}

// TestLogging_BothProviderCounterKeys verifies that scan endpoints for both Plex and Jellyfin
// return both "queued_tasks" and "tasks_queued" as well as "reviews_created".
func TestLogging_BothProviderCounterKeys(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			token, err := crypto.Encrypt("fixture", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			_ = db.SaveSyncRules(ctx, user.ID, &model.SyncRules{})
			_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", AccessToken: token, IsEnabled: true, SyncShows: true})

			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/status/sessions", "/status/sessions/history/all":
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
				case "/library/sections":
					fmt.Fprint(w, `{"MediaContainer":{"Directory":[]}}`)
				case "/Users/profile/Items":
					fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()

			_ = db.UpsertConnection(ctx, &model.MediaConnection{
				ID: "conn1", UserID: user.ID, ServerType: provider,
				ServerURL: remote.URL, ServerToken: token, RemoteUserID: "profile",
				RemoteUsername: user.Username, WebhookSecret: "fixture", IsActive: true,
			})
			s.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"users":[{"id":1,"username":%q,"title":%q,"admin":true}]}`, user.Username, user.Username)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			s.logBuf = NewLogBuffer(100)

			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/sync/poll-scan?source=%s&scheduled=true", provider), nil)
			req = req.WithContext(withUser(ctx, user))
			rec := httptest.NewRecorder()
			s.handleSyncPollScan(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
			}

			var resp map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to decode json: %v", err)
			}

			if _, ok := resp["queued_tasks"]; !ok {
				t.Errorf("%s response missing 'queued_tasks': %v", provider, resp)
			}
			if _, ok := resp["tasks_queued"]; !ok {
				t.Errorf("%s response missing 'tasks_queued': %v", provider, resp)
			}
			if _, ok := resp["reviews_created"]; !ok {
				t.Errorf("%s response missing 'reviews_created': %v", provider, resp)
			}
		})
	}
}

// TestLogging_SingleSummaryPerExecution verifies that a scan execution produces exactly one summary.
func TestLogging_SingleSummaryPerExecution(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		for _, scheduled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/scheduled=%t", provider, scheduled), func(t *testing.T) {
				s, db, user, _ := setupTestServer(t)
				defer db.Close()
				ctx := context.Background()
				token, err := crypto.Encrypt("fixture", s.encKey)
				if err != nil {
					t.Fatal(err)
				}
				_ = db.SaveSyncRules(ctx, user.ID, &model.SyncRules{})
				_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", AccessToken: token, IsEnabled: true, SyncShows: true})

				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/status/sessions", "/status/sessions/history/all":
						fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
					case "/library/sections":
						fmt.Fprint(w, `{"MediaContainer":{"Directory":[]}}`)
					case "/Users/profile/Items":
						fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
					default:
						http.NotFound(w, r)
					}
				}))
				defer remote.Close()

				_ = db.UpsertConnection(ctx, &model.MediaConnection{
					ID: "conn1", UserID: user.ID, ServerType: provider,
					ServerURL: remote.URL, ServerToken: token, RemoteUserID: "profile",
					RemoteUsername: user.Username, WebhookSecret: "fixture", IsActive: true,
				})
				s.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body := fmt.Sprintf(`{"users":[{"id":1,"username":%q,"title":%q,"admin":true}]}`, user.Username, user.Username)
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				s.logBuf = NewLogBuffer(100)

				req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/sync/poll-scan?source=%s&scheduled=%t", provider, scheduled), nil)
				req = req.WithContext(withUser(ctx, user))
				rec := httptest.NewRecorder()
				s.handleSyncPollScan(rec, req)

				if rec.Code != http.StatusOK {
					t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
				}

				allLogs := s.logBuf.GetAll()
				var completionSummaries []LogEntry
				for _, entry := range allLogs {
					if strings.Contains(entry.Message, "completed") || strings.Contains(entry.Message, "idle") {
						completionSummaries = append(completionSummaries, entry)
					}
				}

				if len(completionSummaries) != 1 {
					t.Fatalf("expected exactly 1 completion summary, got %d: %v", len(completionSummaries), completionSummaries)
				}

				summary := completionSummaries[0]
				if scheduled && summary.Level != "DEBUG" {
					t.Errorf("scheduled poll summary must be DEBUG, got %s", summary.Level)
				}
				if !scheduled && summary.Level != "INFO" {
					t.Errorf("manual poll summary must be INFO, got %s", summary.Level)
				}
			})
		}
	}
}

// TestLogging_ActiveSessionWithHistoryPassDoesNotDuplicateSummary verifies that when an active session
// triggers a subsequent history check, IsNestedScan prevents duplicate completion summaries.
func TestLogging_ActiveSessionWithHistoryPassDoesNotDuplicateSummary(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	token, err := crypto.Encrypt("fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.SaveSyncRules(ctx, user.ID, &model.SyncRules{})
	_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", AccessToken: token, IsEnabled: true, SyncShows: true})

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/sessions":
			// Return 1 active playing session
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"101","title":"Episode 1","type":"episode","grandparentTitle":"Anime Series","parentIndex":1,"index":1,"viewOffset":900000,"duration":1000000,"User":{"title":"`+user.Username+`","id":"1"},"Player":{"state":"playing"}}]}}`)
		case "/status/sessions/history/all":
			// History pass returns 0 items
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/library/sections":
			fmt.Fprint(w, `{"MediaContainer":{"Directory":[{"key":"1","title":"Anime","type":"show"}]}}`)
		case "/library/metadata/101":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"101","guid":"plex://episode/101"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()

	_ = db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "conn_plex", UserID: user.ID, ServerType: "plex",
		ServerURL: remote.URL, ServerToken: token, RemoteUserID: "1",
		RemoteUsername: user.Username, WebhookSecret: "fixture", IsActive: true,
	})
	s.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"users":[{"id":1,"username":%q,"title":%q,"admin":true}]}`, user.Username, user.Username)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	s.logBuf = NewLogBuffer(100)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=plex&scheduled=true", nil)
	req = req.WithContext(withUser(ctx, user))
	rec := httptest.NewRecorder()
	s.handleSyncPollScan(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	allLogs := s.logBuf.GetAll()
	var summaries []LogEntry
	for _, entry := range allLogs {
		if strings.Contains(entry.Message, "completed") || strings.Contains(entry.Message, "idle") {
			summaries = append(summaries, entry)
		}
	}

	// Exactly 1 completion summary despite 2 passes (session + history)
	if len(summaries) != 1 {
		t.Fatalf("expected exactly 1 completion summary across session and history subpass, got %d: %v", len(summaries), summaries)
	}

	// Because it is a scheduled poll, zero INFO logs must be emitted
	infoLogs := s.logBuf.GetFiltered("INFO", "")
	if len(infoLogs) > 0 {
		t.Fatalf("expected 0 INFO logs for scheduled poll with session, got %d: %v", len(infoLogs), infoLogs)
	}
}
