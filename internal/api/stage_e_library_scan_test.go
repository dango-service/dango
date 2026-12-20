package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	jellyfinlib "github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	plexlib "github.com/dango-service/dango/internal/providers/libraries/plex"
	"github.com/dango-service/dango/internal/providers/registry"
	jfsdk "github.com/dango-service/go-jellyfin"
	plexsdk "github.com/dango-service/go-plex"
)

type stageECustomLibraryModule struct {
	reads atomic.Int32
}

func (m *stageECustomLibraryModule) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "kodi-ext",
		Role:        contracts.RoleLibrary,
		DisplayName: "Kodi Ext",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:       []contracts.MediaType{contracts.MediaTypeShow, contracts.MediaTypeMovie},
			SupportsScrobble: true,
		},
	}
}

func (m *stageECustomLibraryModule) OpenConnection(_ context.Context, _ contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}

func (m *stageECustomLibraryModule) Descriptor() contracts.ProviderDescriptor {
	return m.Describe()
}

func (m *stageECustomLibraryModule) ReadObservations(_ context.Context, _ contracts.ScanRequest) (contracts.ObservationPage, error) {
	m.reads.Add(1)
	now := time.Now().UTC()
	return contracts.ObservationPage{
		Observations: []model.PlaybackObservation{
			{
				MediaType:     "show",
				MediaItemID:   "tvdb:12345",
				SeriesTitle:   "Kodi Modular Show",
				SeasonNumber:  1,
				EpisodeNumber: 4,
				SourceKey:     "kodi:ep-4",
				WatchedAt:     &now,
				Historical:    true,
			},
		},
		HasMore: false,
	}, nil
}

func TestStageEPollAndScheduledScanDiscoverCustomLibraryViaRegistry(t *testing.T) {
	srv, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	libMod := &stageECustomLibraryModule{}
	reg := registry.New()
	if err := reg.RegisterLibrary(libMod); err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	srv.SetProviderRegistry(reg)

	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: "tok", ClientID: "cid",
		IsEnabled: true, SyncShows: true,
	}); err != nil {
		t.Fatalf("UpsertTrackerAuth: %v", err)
	}
	if err := db.UpsertConnection(ctx, &model.MediaConnection{
		ID: "kodi-conn", UserID: user.ID, ServerType: "kodi-ext", ServerName: "Kodi Living Room",
		ServerURL: "http://kodi.local:8080", RemoteUserID: "kodi-user", IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	// 1. Poll scan without ?source= query param should auto-discover registered custom library
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan", session, nil))
	if rec.Code != http.StatusOK || libMod.reads.Load() != 1 {
		t.Fatalf("poll-scan without explicit source failed: code=%d body=%s reads=%d", rec.Code, rec.Body.String(), libMod.reads.Load())
	}

	// 2. Scheduled maintenance scan runs registered custom library without hardcoding plex/jellyfin
	srv.launchScheduledScan(ctx, user, "poll", &sync.Map{})
	srv.backgroundTasksWG.Wait()
	if libMod.reads.Load() < 2 {
		t.Fatalf("expected scheduled user scan to execute custom library module, reads=%d", libMod.reads.Load())
	}
}

type stageEBuiltinLibraryProbe struct {
	id    string
	reads atomic.Int32
}

func (m *stageEBuiltinLibraryProbe) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          m.id,
		Role:        contracts.RoleLibrary,
		DisplayName: m.id,
		Available:   true,
	}
}

func (m *stageEBuiltinLibraryProbe) Descriptor() contracts.ProviderDescriptor { return m.Describe() }

func (m *stageEBuiltinLibraryProbe) OpenConnection(_ context.Context, _ contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}

func (m *stageEBuiltinLibraryProbe) ReadObservations(_ context.Context, _ contracts.ScanRequest) (contracts.ObservationPage, error) {
	m.reads.Add(1)
	now := time.Now().UTC()
	return contracts.ObservationPage{
		Observations: []model.PlaybackObservation{
			{
				MediaType:     "show",
				MediaItemID:   "tvdb:54321",
				SeriesTitle:   "Builtin Contract Show",
				SeasonNumber:  1,
				EpisodeNumber: 2,
				SourceKey:     m.id + ":ep-2",
				WatchedAt:     &now,
				Historical:    true,
			},
		},
		HasMore: false,
	}, nil
}

func TestStageEBuiltinPlexAndJellyfinConsumeLibraryContract(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()

			probe := &stageEBuiltinLibraryProbe{id: provider}
			reg := registry.New()
			if err := reg.RegisterLibrary(probe); err != nil {
				t.Fatalf("RegisterLibrary: %v", err)
			}
			srv.SetProviderRegistry(reg)

			encTok, err := crypto.Encrypt("tok-"+provider, srv.encKey)
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
				ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid",
				IsEnabled: true, SyncShows: true,
			}); err != nil {
				t.Fatalf("UpsertTrackerAuth: %v", err)
			}
			if err := db.UpsertConnection(ctx, &model.MediaConnection{
				ID: provider + "-conn", UserID: user.ID, ServerType: provider, ServerName: provider,
				ServerURL: "http://127.0.0.1:9", ServerToken: encTok,
				RemoteUserID: "prof-1", RemoteUsername: user.Username, IsActive: true,
			}); err != nil {
				t.Fatalf("UpsertConnection: %v", err)
			}

			for _, path := range []string{"/api/v1/sync/full-scan?source=" + provider, "/api/v1/sync/poll-scan?source=" + provider} {
				before := probe.reads.Load()
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, path, session, nil))
				if rec.Code != http.StatusOK || probe.reads.Load() <= before {
					t.Fatalf("%s via LibraryModule contract failed: code=%d reads_delta=%d body=%s", path, rec.Code, probe.reads.Load()-before, rec.Body.String())
				}
			}

			beforeSched := probe.reads.Load()
			srv.launchScheduledScan(ctx, user, "poll", &sync.Map{})
			srv.backgroundTasksWG.Wait()
			if probe.reads.Load() <= beforeSched {
				t.Fatalf("scheduled scan did not consume registered %s LibraryModule contract (reads=%d)", provider, probe.reads.Load())
			}
		})
	}
}

type stageECoverageProbe struct {
	id                string
	totalPages        int
	alwaysHasMore     bool
	failAtPage        int
	incompleteAtPage  int
	includeObsOnPage0 bool
	incompleteNoWarn  bool
	cancelAfterPage1  context.CancelFunc
	obsWatchedAt      time.Time
	reads             atomic.Int32
}

func (m *stageECoverageProbe) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: m.id, Role: contracts.RoleLibrary, DisplayName: m.id, Available: true}
}
func (m *stageECoverageProbe) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *stageECoverageProbe) OpenConnection(_ context.Context, _ contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *stageECoverageProbe) ReadObservations(ctx context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	if err := ctx.Err(); err != nil {
		return contracts.ObservationPage{}, err
	}
	m.reads.Add(1)
	pageIdx, _ := strconv.Atoi(req.Cursor)
	if m.failAtPage > 0 && pageIdx+1 == m.failAtPage {
		return contracts.ObservationPage{}, errors.New("injected page error")
	}
	var obs []model.PlaybackObservation
	if m.includeObsOnPage0 && pageIdx == 0 {
		watched := m.obsWatchedAt
		if watched.IsZero() {
			watched = time.Now().UTC().Truncate(time.Second)
		}
		obs = []model.PlaybackObservation{{
			MediaType: "show", MediaItemID: "tvdb:100", SeriesTitle: "Coverage Probe Show",
			SeasonNumber: 1, EpisodeNumber: 1, SourceKey: m.id + ":probe-ep-1",
			WatchedAt: &watched, Historical: true,
		}}
	}
	var page contracts.ObservationPage
	page.Observations = obs
	if m.incompleteAtPage > 0 && pageIdx+1 == m.incompleteAtPage {
		page.IncompleteCoverage = true
		if !m.incompleteNoWarn {
			page.CoverageWarnings = []string{"custom warning without known prefix"}
		}
	}
	if m.alwaysHasMore || (m.totalPages > 0 && pageIdx+1 < m.totalPages) {
		page.HasMore = true
		page.NextCursor = strconv.Itoa(pageIdx + 1)
	}
	if pageIdx == 0 && m.cancelAfterPage1 != nil {
		m.cancelAfterPage1()
	}
	return page, nil
}

func TestStageEScanCoverageBudgetAndRetryGuarantees(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			setup := func(t *testing.T, probe *stageECoverageProbe) (*Server, string, func() string, func() int) {
				t.Helper()
				srv, db, user, session := setupTestServer(t)
				t.Cleanup(func() { db.Close() })
				ctx := context.Background()
				if provider == "plex" {
					srv.SetHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "plex.tv" {
							body := `{"users":[{"id":123,"username":"testuser","title":"testuser","admin":true}]}`
							if r.URL.Path == "/api/v2/user" {
								body = `{"id":123,"username":"testuser","title":"testuser"}`
							}
							return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
						}
						return nil, errors.New("unexpected external HTTP call in probe")
					})})
				}
				reg := registry.New()
				if err := reg.RegisterLibrary(probe); err != nil {
					t.Fatalf("RegisterLibrary: %v", err)
				}
				srv.SetProviderRegistry(reg)
				encTok, err := crypto.Encrypt("tok-"+provider, srv.encKey)
				if err != nil {
					t.Fatalf("Encrypt: %v", err)
				}
				connID := provider + "-cov"
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
					ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid",
					IsEnabled: true, SyncShows: true,
				}); err != nil {
					t.Fatalf("UpsertTrackerAuth: %v", err)
				}
				if err := db.UpsertConnection(ctx, &model.MediaConnection{
					ID: connID, UserID: user.ID, ServerType: provider, ServerName: provider,
					ServerURL: "http://127.0.0.1:9", ServerToken: encTok,
					RemoteUserID: "prof-1", RemoteUsername: user.Username, IsActive: true,
				}); err != nil {
					t.Fatalf("UpsertConnection: %v", err)
				}
				key := "jellyfin_playback_checkpoint_" + user.ID + "_" + connID
				if provider == "plex" {
					key = "poll_history_checkpoint_" + user.ID + "_" + connID
				}
				if err := db.SetSetting(ctx, key, "1700000000"); err != nil {
					t.Fatalf("SetSetting: %v", err)
				}
				return srv, session, func() string {
						v, _ := db.GetSetting(ctx, key)
						return v
					}, func() int {
						items, _ := outbox.NewRepository(db.SQLDB()).FetchPending(ctx, 20)
						return len(items)
					}
			}
			scanPath := "/api/v1/sync/poll-scan?source=" + provider
			if provider == "plex" {
				scanPath = "/api/v1/sync/full-scan?source=plex&recent_history=1"
			}

			t.Run("exact_200_pages_exhausted_advances", func(t *testing.T) {
				probe := &stageECoverageProbe{id: provider, totalPages: 200}
				srv, session, cp, _ := setup(t, probe)
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, scanPath, session, nil))
				if rec.Code != http.StatusOK || probe.reads.Load() != 200 || cp() == "1700000000" {
					t.Fatalf("expected 200 exhausted pages to advance checkpoint: code=%d reads=%d cp=%s body=%s", rec.Code, probe.reads.Load(), cp(), rec.Body.String())
				}
			})

			t.Run("page_201_pending_holds_checkpoint_and_retry_completes_once", func(t *testing.T) {
				probe := &stageECoverageProbe{id: provider, alwaysHasMore: true, includeObsOnPage0: true, obsWatchedAt: time.Now().UTC().Truncate(time.Second)}
				srv, session, cp, outboxCount := setup(t, probe)
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, scanPath, session, nil))
				var body map[string]any
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				if rec.Code != http.StatusOK || body["status"] != "partial" || cp() != "1700000000" || outboxCount() != 1 {
					t.Fatalf("unexpected truncated scan state: code=%d cp=%s outbox=%d body=%s", rec.Code, cp(), outboxCount(), rec.Body.String())
				}

				// Retry once full coverage finishes within budget: advances once without duplicating queued item
				probe.alwaysHasMore = false
				probe.totalPages = 1
				rec2 := httptest.NewRecorder()
				srv.ServeHTTP(rec2, authenticatedRequest(http.MethodPost, scanPath, session, nil))
				if rec2.Code != http.StatusOK || cp() == "1700000000" || outboxCount() != 1 {
					t.Fatalf("retry after truncation failed: code=%d cp=%s outbox=%d body=%s", rec2.Code, cp(), outboxCount(), rec2.Body.String())
				}
			})

			t.Run("multipage_incomplete_coverage_not_cleared_by_clean_tail_page", func(t *testing.T) {
				probe := &stageECoverageProbe{id: provider, totalPages: 2, incompleteAtPage: 1, incompleteNoWarn: true, includeObsOnPage0: true, obsWatchedAt: time.Now().UTC().Truncate(time.Second)}
				srv, session, cp, outboxCount := setup(t, probe)
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, scanPath, session, nil))
				if rec.Code != http.StatusOK || cp() != "1700000000" || outboxCount() != 1 {
					t.Fatalf("clean page 2 must not clear IncompleteCoverage from page 1: code=%d cp=%s outbox=%d body=%s", rec.Code, cp(), outboxCount(), rec.Body.String())
				}

				// Retry clean: completes and advances checkpoint once with no duplicate task
				probe.incompleteAtPage = 0
				rec2 := httptest.NewRecorder()
				srv.ServeHTTP(rec2, authenticatedRequest(http.MethodPost, scanPath, session, nil))
				if rec2.Code != http.StatusOK || cp() == "1700000000" || outboxCount() != 1 {
					t.Fatalf("recovery retry failed: code=%d cp=%s outbox=%d body=%s", rec2.Code, cp(), outboxCount(), rec2.Body.String())
				}
			})

			t.Run("page_error_and_cancellation_hold_checkpoint", func(t *testing.T) {
				probeErr := &stageECoverageProbe{id: provider, totalPages: 3, failAtPage: 2}
				srv1, session1, cp1, _ := setup(t, probeErr)
				rec1 := httptest.NewRecorder()
				srv1.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, scanPath, session1, nil))
				if rec1.Code != http.StatusBadGateway || cp1() != "1700000000" {
					t.Fatalf("page failure must return 502 and hold checkpoint: code=%d cp=%s", rec1.Code, cp1())
				}

				cancelCtx, cancel := context.WithCancel(context.Background())
				probeCancel := &stageECoverageProbe{id: provider, totalPages: 3, cancelAfterPage1: cancel}
				srv2, session2, cp2, _ := setup(t, probeCancel)
				req := authenticatedRequest(http.MethodPost, scanPath, session2, nil).WithContext(cancelCtx)
				rec2 := httptest.NewRecorder()
				srv2.ServeHTTP(rec2, req)
				if rec2.Code != http.StatusRequestTimeout || cp2() != "1700000000" {
					t.Fatalf("cancelled scan must return 408 and hold checkpoint: code=%d cp=%s body=%s", rec2.Code, cp2(), rec2.Body.String())
				}
			})
		})
	}
}

type stageEFiniteResumeProbe struct {
	id         string
	totalPages int
	failPage   int
	mu         sync.Mutex
	pageReads  map[int]int
	sinceSeen  []int64
	untilSeen  []int64
}

func (m *stageEFiniteResumeProbe) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: m.id, Role: contracts.RoleLibrary, DisplayName: m.id, Available: true}
}
func (m *stageEFiniteResumeProbe) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *stageEFiniteResumeProbe) OpenConnection(_ context.Context, _ contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *stageEFiniteResumeProbe) ReadObservations(_ context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	if req.IncludeActiveSessions {
		return contracts.ObservationPage{}, nil
	}
	index := 0
	if req.Cursor != "" {
		var err error
		index, err = strconv.Atoi(req.Cursor)
		if err != nil || index < 0 || index >= m.totalPages {
			return contracts.ObservationPage{}, errors.New("invalid cursor")
		}
	}
	if m.failPage > 0 && index+1 == m.failPage {
		return contracts.ObservationPage{}, errors.New("transient resume failure")
	}
	m.mu.Lock()
	m.pageReads[index]++
	if !req.Since.IsZero() {
		m.sinceSeen = append(m.sinceSeen, req.Since.Unix())
	}
	if !req.Until.IsZero() {
		m.untilSeen = append(m.untilSeen, req.Until.Unix())
	}
	m.mu.Unlock()

	var obs []model.PlaybackObservation
	if index == 0 || index == 250 || index == m.totalPages-1 {
		at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC).Add(time.Duration(index) * time.Second)
		obs = []model.PlaybackObservation{{
			MediaType:     "show",
			MediaItemID:   "tvdb:" + strconv.Itoa(100+index),
			SeriesTitle:   "Finite Page " + strconv.Itoa(index),
			SeasonNumber:  1,
			EpisodeNumber: 1,
			SourceKey:     m.id + ":finite:" + strconv.Itoa(index),
			WatchedAt:     &at,
			Historical:    true,
		}}
	}
	page := contracts.ObservationPage{Observations: obs, HasMore: index+1 < m.totalPages}
	if page.HasMore {
		page.NextCursor = strconv.Itoa(index + 1)
	}
	return page, nil
}

func TestStageEScanResumeFiniteMultiBudgetRestartScopeAndErrors(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()

			mockPlexTV := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "plex.tv" {
					body := `{"users":[{"id":123,"username":"testuser","title":"testuser","admin":true}]}`
					if r.URL.Path == "/api/v2/user" {
						body = `{"id":123,"username":"testuser","title":"testuser"}`
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				return nil, errors.New("unexpected network call")
			})}
			if provider == "plex" {
				srv.SetHTTPClient(mockPlexTV)
			}

			probe := &stageEFiniteResumeProbe{id: provider, totalPages: 401, pageReads: make(map[int]int)}
			reg := registry.New()
			if err := reg.RegisterLibrary(probe); err != nil {
				t.Fatalf("RegisterLibrary: %v", err)
			}
			srv.SetProviderRegistry(reg)

			encTok, err := crypto.Encrypt("tok-"+provider, srv.encKey)
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			conn := &model.MediaConnection{
				ID: provider + "-resume", UserID: user.ID, ServerType: provider, ServerName: provider,
				ServerURL: "http://127.0.0.1:9", ServerToken: encTok,
				RemoteUserID: "prof-1", RemoteUsername: user.Username, IsActive: true,
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
				ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid",
				IsEnabled: true, SyncShows: true,
			}); err != nil {
				t.Fatalf("UpsertTrackerAuth: %v", err)
			}
			if err := db.UpsertConnection(ctx, conn); err != nil {
				t.Fatalf("UpsertConnection: %v", err)
			}
			cpKey := "jellyfin_playback_checkpoint_" + user.ID + "_" + conn.ID
			if provider == "plex" {
				cpKey = "poll_history_checkpoint_" + user.ID + "_" + conn.ID
			}
			if err := db.SetSetting(ctx, cpKey, "1700000000"); err != nil {
				t.Fatalf("SetSetting: %v", err)
			}

			scanPath := "/api/v1/sync/poll-scan?source=" + provider
			if provider == "plex" {
				scanPath = "/api/v1/sync/full-scan?source=plex&recent_history=1"
			}

			// Attempt 1: pages 0..199 -> partial, checkpoint stays 1700000000
			rec1 := httptest.NewRecorder()
			srv.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, scanPath, session, nil))
			if rec1.Code != http.StatusOK {
				t.Fatalf("attempt 1 code=%d body=%s", rec1.Code, rec1.Body.String())
			}
			var b1 map[string]any
			_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
			if b1["status"] != "partial" || b1["next_cursor"] != "200" {
				t.Fatalf("attempt 1 expected partial with next_cursor=200, got %+v", b1)
			}
			if cp, _ := db.GetSetting(ctx, cpKey); cp != "1700000000" {
				t.Fatalf("checkpoint advanced early: %s", cp)
			}

			// Simulate transient failure during Attempt 2 (pages 199.. -> fails at page 201) -> preserves continuation!
			probe.failPage = 202
			recFail := httptest.NewRecorder()
			srv.ServeHTTP(recFail, authenticatedRequest(http.MethodPost, scanPath, session, nil))
			if recFail.Code != http.StatusBadGateway {
				t.Fatalf("expected 502 on mid-resume read error, got %d body=%s", recFail.Code, recFail.Body.String())
			}
			probe.failPage = 0

			// Simulate process restart: new Server instance reading same DB!
			srv2 := NewServer(srv.cfg, db)
			srv2.SetProviderRegistry(reg)
			if provider == "plex" {
				srv2.SetHTTPClient(mockPlexTV)
			}

			// Attempt 2 via scheduled poll (no ?cursor=): resumes from saved overlap cursor 199, reads 199..398
			srv2.launchScheduledScan(ctx, user, "poll", &sync.Map{})
			srv2.backgroundTasksWG.Wait()
			if cp, _ := db.GetSetting(ctx, cpKey); cp != "1700000000" {
				t.Fatalf("checkpoint advanced after budget 2 while 2 pages remain: %s", cp)
			}

			// Attempt 3 (without ?cursor=): resumes automatically, reaches final page 400 and advances checkpoint!
			rec3 := httptest.NewRecorder()
			srv2.ServeHTTP(rec3, authenticatedRequest(http.MethodPost, scanPath, session, nil))
			if rec3.Code != http.StatusOK {
				t.Fatalf("attempt 3 code=%d body=%s", rec3.Code, rec3.Body.String())
			}
			var b3 map[string]any
			_ = json.Unmarshal(rec3.Body.Bytes(), &b3)
			if b3["status"] != "ok" || b3["has_more"] != false {
				t.Fatalf("attempt 3 expected converged status=ok/has_more=false, got %+v", b3)
			}
			if cp, _ := db.GetSetting(ctx, cpKey); cp == "1700000000" {
				t.Fatalf("expected checkpoint to advance after completing all 401 pages")
			}

			probe.mu.Lock()
			firstReads := probe.pageReads[0]
			midReads := probe.pageReads[100]
			tailReads := probe.pageReads[400]
			sinceFirst, untilFirst := probe.sinceSeen[0], probe.untilSeen[0]
			sinceLast, untilLast := probe.sinceSeen[len(probe.sinceSeen)-1], probe.untilSeen[len(probe.untilSeen)-1]
			probe.mu.Unlock()
			if midReads != 1 || firstReads > 4 || tailReads == 0 {
				t.Fatalf("expected prefix not re-scanned and final page reached: page0=%d page100=%d page400=%d", firstReads, midReads, tailReads)
			}
			if sinceFirst != sinceLast || untilFirst != untilLast {
				t.Fatalf("continuation did not preserve Since/Until scope across attempts: since (%d vs %d) until (%d vs %d)", sinceFirst, sinceLast, untilFirst, untilLast)
			}

			items, err := outbox.NewRepository(db.SQLDB()).FetchPending(ctx, 20)
			if err != nil || len(items) != 3 {
				t.Fatalf("expected exactly 3 converged outbox items (pages 0, 250, 400), got %d err=%v", len(items), err)
			}

			// Scope change guard: start fresh 201-page scan at cursor 200, then alter AllowedLibs -> stale cursor must be rejected (409) and non-cursor scan restarts from 0
			probe.mu.Lock()
			probe.totalPages = 201
			probe.pageReads = make(map[int]int)
			probe.mu.Unlock()
			_ = db.SetSetting(ctx, cpKey, "1700000000")
			recScope1 := httptest.NewRecorder()
			srv2.ServeHTTP(recScope1, authenticatedRequest(http.MethodPost, scanPath, session, nil))
			var bScope map[string]any
			_ = json.Unmarshal(recScope1.Body.Bytes(), &bScope)
			if bScope["next_cursor"] != "200" {
				t.Fatalf("expected next_cursor=200 before scope change, got %+v", bScope)
			}
			conn.AllowedLibs = `["lib-changed"]`
			if err := db.UpsertConnection(ctx, conn); err != nil {
				t.Fatalf("UpsertConnection scope change: %v", err)
			}
			recStale := httptest.NewRecorder()
			srv2.ServeHTTP(recStale, authenticatedRequest(http.MethodPost, scanPath+"&cursor=200", session, nil))
			if recStale.Code != http.StatusConflict {
				t.Fatalf("expected 409 Conflict when reusing cursor across changed library scope, got %d body=%s", recStale.Code, recStale.Body.String())
			}
			// Retry without cursor starts cleanly from page 0
			recFresh := httptest.NewRecorder()
			srv2.ServeHTTP(recFresh, authenticatedRequest(http.MethodPost, scanPath, session, nil))
			if recFresh.Code != http.StatusOK {
				t.Fatalf("fresh scan after scope change code=%d body=%s", recFresh.Code, recFresh.Body.String())
			}
			probe.mu.Lock()
			freshPage0 := probe.pageReads[0]
			probe.mu.Unlock()
			if freshPage0 < 2 {
				t.Fatalf("expected non-cursor scan after scope change to restart from page 0, got page0 reads=%d", freshPage0)
			}
		})
	}
}

func TestStageEBuiltinModulesMutationSafeResumeWithDeletionsAndInsertions(t *testing.T) {
	t.Run("jellyfin_builtin_http_deletions_greater_than_overlap_and_backdated_insertion", func(t *testing.T) {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
				srv, db, user, session := setupTestServer(t)
				defer db.Close()
				srv.testScanPageBudget = 3
				ctx := context.Background()

				baseTime := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
				var mu sync.Mutex
				type jfRow struct {
					id   string
					ep   int
					tvdb string
					at   time.Time
				}
				rows := []jfRow{
					{id: "jf-e1", ep: 1, tvdb: "7001", at: baseTime.Add(1 * time.Minute)},
					{id: "jf-e2", ep: 2, tvdb: "7002", at: baseTime.Add(2 * time.Minute)},
					{id: "jf-e3", ep: 3, tvdb: "7003", at: baseTime.Add(3 * time.Minute)},
					{id: "jf-e4", ep: 4, tvdb: "7004", at: baseTime.Add(4 * time.Minute)},
					{id: "jf-e5", ep: 5, tvdb: "7005", at: baseTime.Add(5 * time.Minute)},
				}
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					mu.Lock()
					defer mu.Unlock()
					if r.URL.Path == "/Users/prof-jf/Items" {
						start, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
						total := len(rows)
						if start >= total {
							_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": total, "Items": []any{}})
							return
						}
						row := rows[start]
						_ = json.NewEncoder(w).Encode(map[string]any{
							"TotalRecordCount": total,
							"Items": []map[string]any{{
								"Id": row.id, "Type": "Episode", "Name": fmt.Sprintf("Ep %d", row.ep),
								"SeriesId": "series-" + row.id, "SeriesName": "Show " + row.id, "ParentId": "lib-1",
								"ParentIndexNumber": 1, "IndexNumber": row.ep,
								"UserData": map[string]any{"Played": true, "PlayCount": 1, "LastPlayedDate": row.at.Format(time.RFC3339Nano)},
							}},
						})
						return
					}
					if strings.HasPrefix(r.URL.Path, "/Users/prof-jf/Items/series-") {
						id := strings.TrimPrefix(r.URL.Path, "/Users/prof-jf/Items/series-")
						for _, row := range rows {
							if row.id == id {
								_ = json.NewEncoder(w).Encode(map[string]any{
									"Id": "series-" + row.id, "Type": "Series", "Name": "Show " + row.id,
									"ParentId": "lib-1", "ProviderIds": map[string]string{"Tvdb": row.tvdb},
								})
								return
							}
						}
						http.NotFound(w, r)
						return
					}
					if r.URL.Path == "/Users/prof-jf/Items/lib-1" {
						_ = json.NewEncoder(w).Encode(map[string]any{"Id": "lib-1", "Type": "CollectionFolder", "Name": "Shows"})
						return
					}
					http.NotFound(w, r)
				}))
				defer remote.Close()

				reg := registry.New()
				if err := reg.RegisterLibrary(jellyfinlib.NewModule(jfsdk.WithHTTPClient(remote.Client()))); err != nil {
					t.Fatal(err)
				}
				srv.SetProviderRegistry(reg)

				encTok, _ := crypto.Encrypt("jf-tok", srv.encKey)
				_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid", IsEnabled: true, SyncShows: true})
				_ = db.UpsertConnection(ctx, &model.MediaConnection{ID: "jf-mut", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encTok, RemoteUserID: "prof-jf", RemoteUsername: user.Username, WebhookSecret: "secret", IsActive: true})
				cpKey := "jellyfin_playback_checkpoint_" + user.ID + "_jf-mut"
				_ = db.SetSetting(ctx, cpKey, strconv.FormatInt(baseTime.Unix(), 10))

				path := "/api/v1/sync/poll-scan?source=jellyfin"
				rec1 := httptest.NewRecorder()
				srv.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, path, session, nil))
				var b1 map[string]any
				_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
				if rec1.Code != http.StatusOK || b1["status"] != "partial" || b1["next_cursor"] != "3" {
					t.Fatalf("attempt 1 unexpected: code=%d body=%s", rec1.Code, rec1.Body.String())
				}
				if cp, _ := db.GetSetting(ctx, cpKey); cp != strconv.FormatInt(baseTime.Unix(), 10) {
					t.Fatalf("checkpoint advanced early: %s", cp)
				}

				// Mutate prefix beyond 1-page overlap (delete jf-e1, jf-e2) + backdated insertion inside window
				mu.Lock()
				rows = append([]jfRow{
					{id: "jf-e0", ep: 9, tvdb: "7000", at: baseTime.Add(30 * time.Second)},
				}, rows[2:]...)
				mu.Unlock()

				for attempt := 1; attempt <= 2; attempt++ {
					callPath := path
					if explicit && attempt == 1 {
						callPath += "&cursor=" + b1["next_cursor"].(string)
					}
					rec := httptest.NewRecorder()
					srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, callPath, session, nil))
					if rec.Code != http.StatusOK {
						t.Fatalf("resume attempt=%d code=%d body=%s", attempt, rec.Code, rec.Body.String())
					}
					var body map[string]any
					_ = json.Unmarshal(rec.Body.Bytes(), &body)
					if body["status"] == "ok" {
						break
					}
				}

				// Both surviving pending episodes (tvdb:7004, tvdb:7005) and inserted backdated (tvdb:7000) must exist once each
				for _, wantID := range []string{"tvdb:7000", "tvdb:7003", "tvdb:7004", "tvdb:7005"} {
					var cnt int
					if err := db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_item_id=?", wantID).Scan(&cnt); err != nil || cnt != 1 {
						t.Fatalf("expected 1 outbox row for %s after mutation-safe resume, got %d (err=%v)", wantID, cnt, err)
					}
				}
				if cp, _ := db.GetSetting(ctx, cpKey); cp == strconv.FormatInt(baseTime.Unix(), 10) {
					t.Fatalf("expected checkpoint to advance after all surviving items were verified")
				}
			})
		}
	})

	t.Run("plex_builtin_http_deletions_greater_than_overlap_and_insertion", func(t *testing.T) {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
				srv, db, user, session := setupTestServer(t)
				defer db.Close()
				srv.testScanPageBudget = 2 // 500/page -> 1000 items first pass on 1050-item history
				ctx := context.Background()

				baseTime := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
				var mu sync.Mutex
				const totalInit = 1050
				type plexRow struct {
					rk   string
					tvdb string
					at   int64
				}
				rows := make([]plexRow, totalInit)
				metaByRK := make(map[string]plexRow, totalInit+2)
				for i := 0; i < totalInit; i++ {
					row := plexRow{
						rk:   fmt.Sprintf("rk-%04d", i),
						tvdb: strconv.Itoa(20000 + i),
						at:   baseTime.Unix() + int64(i+1),
					}
					rows[i] = row
					metaByRK[row.rk] = row
				}

				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					mu.Lock()
					defer mu.Unlock()
					switch {
					case r.URL.Path == "/status/sessions/history/all":
						meta := make([]map[string]any, len(rows))
						for i, row := range rows {
							meta[i] = map[string]any{"ratingKey": row.rk, "type": "movie", "title": "Film " + row.rk, "viewedAt": row.at, "userName": "testuser"}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": meta}})
					case r.URL.Path == "/library/sections":
						_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Directory": []any{}}})
					case strings.HasPrefix(r.URL.Path, "/library/metadata/"):
						rk := strings.TrimPrefix(r.URL.Path, "/library/metadata/")
						row, ok := metaByRK[rk]
						if !ok {
							http.NotFound(w, r)
							return
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{
							"Metadata": []map[string]any{{
								"ratingKey": row.rk, "type": "movie", "title": "Film " + row.rk,
								"Guid": []map[string]string{{"id": "tvdb://" + row.tvdb}},
							}},
						}})
					default:
						http.NotFound(w, r)
					}
				}))
				defer remote.Close()
				remoteClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "plex.tv" {
						body := `{"users":[{"id":123,"username":"testuser","title":"testuser","admin":true}]}`
						if r.URL.Path == "/api/v2/user" {
							body = `{"id":123,"username":"testuser","title":"testuser"}`
						}
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
					}
					return remote.Client().Transport.RoundTrip(r)
				})}
				srv.SetHTTPClient(remoteClient)

				reg := registry.New()
				if err := reg.RegisterLibrary(plexlib.NewModule(plexsdk.WithHTTPClient(remoteClient))); err != nil {
					t.Fatal(err)
				}
				srv.SetProviderRegistry(reg)

				encTok, _ := crypto.Encrypt("plex-tok", srv.encKey)
				_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid", IsEnabled: true, SyncShows: true})
				_ = db.UpsertConnection(ctx, &model.MediaConnection{ID: "plex-mut", UserID: user.ID, ServerType: "plex", ServerURL: remote.URL, ServerToken: encTok, RemoteUserID: "testuser", RemoteUsername: "testuser", IsActive: true})
				cpKey := "poll_history_checkpoint_" + user.ID + "_plex-mut"
				_ = db.SetSetting(ctx, cpKey, strconv.FormatInt(baseTime.Unix(), 10))

				path := "/api/v1/sync/full-scan?source=plex&recent_history=1"
				rec1 := httptest.NewRecorder()
				srv.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, path, session, nil))
				var b1 map[string]any
				_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
				if rec1.Code != http.StatusOK || b1["status"] != "partial" || b1["next_cursor"] != "1000" {
					t.Fatalf("attempt 1 unexpected: code=%d body=%s", rec1.Code, rec1.Body.String())
				}

				// Delete 600 (> 1 full 500-item page!) processed items + insert 1 future (> Until) item
				mu.Lock()
				futureRow := plexRow{rk: "rk-future", tvdb: "99999", at: time.Now().UTC().Add(10 * time.Minute).Unix()}
				metaByRK[futureRow.rk] = futureRow
				rows = append(append([]plexRow(nil), rows[600:]...), futureRow)
				mu.Unlock()

				retryPath := path
				if explicit {
					retryPath += "&cursor=" + b1["next_cursor"].(string)
				}
				rec2 := httptest.NewRecorder()
				srv.ServeHTTP(rec2, authenticatedRequest(http.MethodPost, retryPath, session, nil))
				if rec2.Code != http.StatusOK {
					t.Fatalf("resume failed: code=%d body=%s", rec2.Code, rec2.Body.String())
				}
				var b2 map[string]any
				_ = json.Unmarshal(rec2.Body.Bytes(), &b2)
				if b2["status"] != "ok" {
					t.Fatalf("expected completion after realignment, got %+v", b2)
				}

				// Last pending survivor rk-1049 (tvdb:21049) must be queued exactly once; future item (> Until) excluded; already-processed rk-0600 deduplicated
				var cntTail, cntDup, cntFuture int
				_ = db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_item_id='tvdb:21049'").Scan(&cntTail)
				_ = db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_item_id='tvdb:20600'").Scan(&cntDup)
				_ = db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_item_id='tvdb:99999'").Scan(&cntFuture)
				if cntTail != 1 || cntDup != 1 || cntFuture != 0 {
					t.Fatalf("unexpected plex built-in mutation counts: tail=%d dup=%d future=%d", cntTail, cntDup, cntFuture)
				}
				if cp, _ := db.GetSetting(ctx, cpKey); cp == strconv.FormatInt(baseTime.Unix(), 10) {
					t.Fatalf("expected plex checkpoint to advance once realigned exhaustion completed")
				}
			})
		}
	})
}

func TestStageEBuiltinJellyfinFilteredPagesProgressAndMutationSafeResume(t *testing.T) {
	baseTime := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)

	t.Run("static_filtered_pages_progress_via_raw_anchors", func(t *testing.T) {
		type jfRow struct {
			id      string
			ep      int
			watched time.Time
		}
		rows := []jfRow{
			{id: "old-0", ep: 1, watched: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
			{id: "old-1", ep: 2, watched: time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)},
			{id: "old-2", ep: 3, watched: time.Date(2020, 1, 3, 0, 0, 0, 0, time.UTC)},
			{id: "old-3", ep: 4, watched: time.Date(2020, 1, 4, 0, 0, 0, 0, time.UTC)},
			{id: "win-4", ep: 5, watched: baseTime.Add(30 * time.Minute)},
		}
		var startZeroReads, startOneReads atomic.Int32
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/Users/jf-user/Items":
				startIdx, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
				if strings.Contains(strings.ToLower(r.URL.RawQuery), "isplayed") && r.URL.Query().Get("startIndex") != "" {
					switch startIdx {
					case 0:
						startZeroReads.Add(1)
					case 1:
						startOneReads.Add(1)
					}
				}
				if startIdx >= len(rows) {
					_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": len(rows)})
					return
				}
				row := rows[startIdx]
				item := jfsdk.BaseItemDto{
					ID:                row.id,
					Type:              "Episode",
					Name:              fmt.Sprintf("Filtered Ep %d", row.ep),
					SeriesName:        "Jellyfin Filtered Show",
					SeriesID:          "series-jf-filt",
					ParentID:          "lib-shows",
					ParentIndexNumber: 1,
					IndexNumber:       row.ep,
					ProviderIds:       map[string]string{"Tvdb": "77001"},
					UserData:          &jfsdk.UserItemDataDto{Played: true, PlayCount: 1, LastPlayedDate: row.watched.Format(time.RFC3339Nano)},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []jfsdk.BaseItemDto{item}, "TotalRecordCount": len(rows)})
			case r.URL.Path == "/Users/jf-user/Items/series-jf-filt":
				_ = json.NewEncoder(w).Encode(jfsdk.BaseItemDto{ID: "series-jf-filt", Type: "Series", Name: "Jellyfin Filtered Show", ParentID: "lib-shows", ProviderIds: map[string]string{"Tvdb": "77001"}})
			case strings.HasPrefix(r.URL.Path, "/Users/jf-user/Items/"):
				_ = json.NewEncoder(w).Encode(jfsdk.BaseItemDto{ID: "lib-shows", Type: "CollectionFolder", Name: "Shows"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer remote.Close()

		srv, db, user, session := setupTestServer(t)
		defer db.Close()
		srv.testScanPageBudget = 3
		ctx := context.Background()

		reg := registry.New()
		if err := reg.RegisterLibrary(jellyfinlib.NewModule(jfsdk.WithHTTPClient(remote.Client()))); err != nil {
			t.Fatal(err)
		}
		srv.SetProviderRegistry(reg)

		encTok, _ := crypto.Encrypt("jf-tok", srv.encKey)
		_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid", IsEnabled: true, SyncShows: true})
		_ = db.UpsertConnection(ctx, &model.MediaConnection{ID: "jf-filt-static", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encTok, WebhookSecret: "secret", RemoteUserID: "jf-user", RemoteUsername: "testuser", IsActive: true})
		cpKey := "jellyfin_playback_checkpoint_" + user.ID + "_jf-filt-static"
		_ = db.SetSetting(ctx, cpKey, strconv.FormatInt(baseTime.Unix(), 10))

		rec1 := httptest.NewRecorder()
		srv.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=jellyfin", session, nil))
		var b1 map[string]any
		_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
		if rec1.Code != http.StatusOK || b1["status"] != "partial" || b1["next_cursor"] != "3" {
			t.Fatalf("attempt 1 unexpected: code=%d body=%s", rec1.Code, rec1.Body.String())
		}

		// Raw anchors must have been saved even though 0 observations survived the date filter.
		contKey := scanContinuationKey("jellyfin", "recent_history", user.ID, "jf-filt-static")
		rawCont, err := db.GetSetting(ctx, contKey)
		if err != nil {
			t.Fatal(err)
		}
		var st scanContinuationState
		if err := json.Unmarshal([]byte(rawCont), &st); err != nil || len(st.Anchors) != 3 {
			t.Fatalf("expected 3 raw anchors on filtered pages, got err=%v state=%+v", err, st)
		}

		// Retry on static filtered source: must verify anchors and advance from cursor 2 without repeating 0..1.
		rec2 := httptest.NewRecorder()
		srv.ServeHTTP(rec2, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=jellyfin", session, nil))
		var b2 map[string]any
		_ = json.Unmarshal(rec2.Body.Bytes(), &b2)
		if rec2.Code != http.StatusOK || b2["status"] != "ok" {
			t.Fatalf("attempt 2 should reach filtered tail via raw anchors: code=%d body=%s", rec2.Code, rec2.Body.String())
		}
		if startZeroReads.Load() != 2 || startOneReads.Load() != 1 {
			t.Fatalf("expected startIndex=0 read twice (attempt 1 + head probe) and startIndex=1 read once (no prefix re-walk), got start0=%d start1=%d", startZeroReads.Load(), startOneReads.Load())
		}
		var queuedTail int
		_ = db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_item_id='tvdb:77001'").Scan(&queuedTail)
		if queuedTail != 1 {
			t.Fatalf("expected 1 tail task after filtered static resume, got %d", queuedTail)
		}
		if cp, _ := db.GetSetting(ctx, cpKey); cp == strconv.FormatInt(baseTime.Unix(), 10) {
			t.Fatalf("expected checkpoint to advance after reaching tail")
		}
	})

	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("mutable_filtered_prefix_deletions_exceeding_overlap/explicit=%t", explicit), func(t *testing.T) {
			type jfRow struct {
				id      string
				ep      int
				watched time.Time
			}
			var mu sync.Mutex
			rows := []jfRow{
				{id: "old-0", ep: 1, watched: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
				{id: "old-1", ep: 2, watched: time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)},
				{id: "old-2", ep: 3, watched: time.Date(2020, 1, 3, 0, 0, 0, 0, time.UTC)},
				{id: "old-3", ep: 4, watched: time.Date(2020, 1, 4, 0, 0, 0, 0, time.UTC)},
				{id: "win-4", ep: 5, watched: baseTime.Add(30 * time.Minute)},
			}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/Users/jf-user/Items":
					startIdx, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
					mu.Lock()
					snapshot := append([]jfRow(nil), rows...)
					mu.Unlock()
					if startIdx >= len(snapshot) {
						_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": len(snapshot)})
						return
					}
					row := snapshot[startIdx]
					item := jfsdk.BaseItemDto{
						ID: row.id, Type: "Episode", Name: fmt.Sprintf("Mutable Filtered Ep %d", row.ep),
						SeriesName: "Jellyfin Mutable Filtered Show", SeriesID: "series-jf-mfilt", ParentID: "lib-shows",
						ParentIndexNumber: 1, IndexNumber: row.ep, ProviderIds: map[string]string{"Tvdb": "77002"},
						UserData: &jfsdk.UserItemDataDto{Played: true, PlayCount: 1, LastPlayedDate: row.watched.Format(time.RFC3339Nano)},
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Items": []jfsdk.BaseItemDto{item}, "TotalRecordCount": len(snapshot)})
				case r.URL.Path == "/Users/jf-user/Items/series-jf-mfilt":
					_ = json.NewEncoder(w).Encode(jfsdk.BaseItemDto{ID: "series-jf-mfilt", Type: "Series", Name: "Jellyfin Mutable Filtered Show", ParentID: "lib-shows", ProviderIds: map[string]string{"Tvdb": "77002"}})
				case strings.HasPrefix(r.URL.Path, "/Users/jf-user/Items/"):
					_ = json.NewEncoder(w).Encode(jfsdk.BaseItemDto{ID: "lib-shows", Type: "CollectionFolder", Name: "Shows"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()

			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			srv.testScanPageBudget = 3
			ctx := context.Background()

			reg := registry.New()
			if err := reg.RegisterLibrary(jellyfinlib.NewModule(jfsdk.WithHTTPClient(remote.Client()))); err != nil {
				t.Fatal(err)
			}
			srv.SetProviderRegistry(reg)

			encTok, _ := crypto.Encrypt("jf-tok", srv.encKey)
			_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid", IsEnabled: true, SyncShows: true})
			_ = db.UpsertConnection(ctx, &model.MediaConnection{ID: "jf-filt-mut", UserID: user.ID, ServerType: "jellyfin", ServerURL: remote.URL, ServerToken: encTok, WebhookSecret: "secret", RemoteUserID: "jf-user", RemoteUsername: "testuser", IsActive: true})
			cpKey := "jellyfin_playback_checkpoint_" + user.ID + "_jf-filt-mut"
			_ = db.SetSetting(ctx, cpKey, strconv.FormatInt(baseTime.Unix(), 10))

			rec1 := httptest.NewRecorder()
			srv.ServeHTTP(rec1, authenticatedRequest(http.MethodPost, "/api/v1/sync/poll-scan?source=jellyfin", session, nil))
			var b1 map[string]any
			_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
			if rec1.Code != http.StatusOK || b1["status"] != "partial" {
				t.Fatalf("attempt 1 failed: %s", rec1.Body.String())
			}

			// Delete 2 (> 1-page overlap) old filtered raw items before resuming.
			mu.Lock()
			rows = append([]jfRow(nil), rows[2:]...)
			mu.Unlock()

			path2 := "/api/v1/sync/poll-scan?source=jellyfin"
			if explicit {
				path2 += "&cursor=" + b1["next_cursor"].(string)
			}
			rec2 := httptest.NewRecorder()
			srv.ServeHTTP(rec2, authenticatedRequest(http.MethodPost, path2, session, nil))
			var b2 map[string]any
			_ = json.Unmarshal(rec2.Body.Bytes(), &b2)
			if rec2.Code != http.StatusOK || b2["status"] != "ok" {
				t.Fatalf("mutable filtered resume failed: code=%d body=%s", rec2.Code, rec2.Body.String())
			}
			var queuedTail int
			_ = db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_item_id='tvdb:77002'").Scan(&queuedTail)
			if queuedTail != 1 {
				t.Fatalf("expected surviving tail episode to be queued once, got %d", queuedTail)
			}
		})
	}
}

func TestStageEUnanchoredAndLegacyContinuationCannotTrustOffset(t *testing.T) {
	for _, provider := range []string{"plex", "jellyfin"} {
		t.Run(provider+"/legacy_unanchored_restarts_safely", func(t *testing.T) {
			probe := &stageEFiniteResumeProbe{
				id:         provider,
				totalPages: 401,
				pageReads:  make(map[int]int),
			}
			srv, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()

			mockPlexTV := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "plex.tv" {
					body := `{"users":[{"id":123,"username":"testuser","title":"testuser","admin":true}]}`
					if r.URL.Path == "/api/v2/user" {
						body = `{"id":123,"username":"testuser","title":"testuser"}`
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				return nil, errors.New("unexpected network call")
			})}
			if provider == "plex" {
				srv.SetHTTPClient(mockPlexTV)
			}

			reg := registry.New()
			if err := reg.RegisterLibrary(probe); err != nil {
				t.Fatal(err)
			}
			srv.SetProviderRegistry(reg)

			encTok, _ := crypto.Encrypt("tok", srv.encKey)
			_ = db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: encTok, ClientID: "cid", IsEnabled: true, SyncShows: true})
			_ = db.UpsertConnection(ctx, &model.MediaConnection{
				ID: provider + "-legacy-cont", UserID: user.ID, ServerType: provider, ServerURL: "http://127.0.0.1:9",
				ServerToken: encTok, RemoteUserID: "prof-1", RemoteUsername: "testuser", IsActive: true,
			})
			cpKey := "poll_history_checkpoint_" + user.ID + "_" + provider + "-legacy-cont"
			path := "/api/v1/sync/full-scan?source=" + provider + "&recent_history=1"
			if provider == "jellyfin" {
				cpKey = "jellyfin_playback_checkpoint_" + user.ID + "_" + provider + "-legacy-cont"
				path = "/api/v1/sync/poll-scan?source=jellyfin"
			}
			since := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC).Unix()
			_ = db.SetSetting(ctx, cpKey, strconv.FormatInt(since, 10))

			// Attempt 1 persists a real continuation, then strip its anchors to simulate
			// a pre-anchor legacy continuation pointing to cursor "200".
			firstRec := httptest.NewRecorder()
			srv.ServeHTTP(firstRec, authenticatedRequest(http.MethodPost, path, session, nil))
			if firstRec.Code != http.StatusOK {
				t.Fatalf("seed partial scan failed: code=%d body=%s", firstRec.Code, firstRec.Body.String())
			}
			contKey := scanContinuationKey(provider, "recent_history", user.ID, provider+"-legacy-cont")
			rawCont, err := db.GetSetting(ctx, contKey)
			if err != nil {
				t.Fatal(err)
			}
			var st scanContinuationState
			if err := json.Unmarshal([]byte(rawCont), &st); err != nil {
				t.Fatal(err)
			}
			st.Anchors = nil
			legacyBytes, _ := json.Marshal(st)
			if err := db.SetSetting(ctx, contKey, string(legacyBytes)); err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, path+"&cursor=200", session, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("legacy unanchored resume failed: code=%d body=%s", rec.Code, rec.Body.String())
			}
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body["status"] != "partial" {
				t.Fatalf("expected safe restart from page 0 (bounded budget partial), got %+v", body)
			}
			// Must have restarted from cursor 0 (so page 0 was read >= 2 times) instead of skipping straight to 200.
			probe.mu.Lock()
			page0Reads := probe.pageReads[0]
			probe.mu.Unlock()
			if page0Reads < 2 {
				t.Fatalf("expected legacy unanchored continuation to restart from page 0, page0Reads=%d", page0Reads)
			}
		})
	}
}
