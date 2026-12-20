package plex_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/libraries/plex"
	plexsdk "github.com/dango-service/go-plex"
)

func TestPlexLibraryModule_OpenConnectionValidation(t *testing.T) {
	mod := plex.NewModule()
	if _, err := mod.OpenConnection(context.Background(), contracts.ConnectionBinding{}); !errors.Is(err, contracts.ErrPermanentConfig) {
		t.Fatalf("expected ErrPermanentConfig for empty server URL, got %v", err)
	}
}

func TestPlexLibraryModule_RealReaderPaginationProfileCoordinatesAndSessions(t *testing.T) {
	nowUnix := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/sessions/history/all":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						// Matches alice, anime special S0E2 (episode Guid tvdb://900002 vs series tvdb://79895)
						{"ratingKey": "rk-anime-s0", "type": "episode", "title": "OVA 2", "viewedAt": nowUnix + 10, "userName": "alice"},
						// Different profile bob -> must be filtered out
						{"ratingKey": "rk-bob", "type": "movie", "title": "Bob Movie", "viewedAt": nowUnix + 20, "userName": "bob"},
						// Matches alice, wrong section scope (Documentary) -> must be filtered out
						{"ratingKey": "rk-wrong-sec", "type": "episode", "title": "Doc Ep", "viewedAt": nowUnix + 30, "userName": "alice"},
						// Matches alice, movie in Allowed scope
						{"ratingKey": "rk-movie", "type": "movie", "title": "Dango Film", "viewedAt": nowUnix + 40, "userName": "alice"},
					},
				},
			})
		case "/status/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "rk-live", "grandparentRatingKey": "series-frieren", "type": "episode", "title": "Live Finale",
							"grandparentTitle": "Frieren", "parentIndex": 1, "index": 28,
							"viewOffset": 900, "duration": 1000,
							"librarySectionID": "1", "librarySectionTitle": "Anime",
							"Guid":   []map[string]string{{"id": "tvdb://900099"}},
							"User":   map[string]string{"id": "1", "title": "alice"},
							"Player": map[string]string{"state": "playing"},
						},
					},
				},
			})
		case "/library/metadata/series-frieren":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "series-frieren", "type": "show", "title": "Sousou no Frieren",
							"librarySectionID": "1", "librarySectionTitle": "Anime",
							"Guid": []map[string]string{{"id": "tvdb://424536"}},
						},
					},
				},
			})
		case "/library/metadata/rk-anime-s0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "rk-anime-s0", "grandparentRatingKey": "series-gintama", "type": "episode", "title": "OVA 2",
							"grandparentTitle": "Gintama", "parentIndex": 0, "index": 2, "year": 2015,
							"librarySectionID": "1", "librarySectionTitle": "Anime",
							"Guid": []map[string]string{{"id": "tvdb://900002"}},
						},
					},
				},
			})
		case "/library/metadata/series-gintama":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "series-gintama", "type": "show", "title": "Gintama",
							"librarySectionID": "1", "librarySectionTitle": "Anime",
							"Guid": []map[string]string{{"id": "tvdb://79895"}},
						},
					},
				},
			})
		case "/library/metadata/rk-wrong-sec":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "rk-wrong-sec", "grandparentRatingKey": "series-doc", "type": "episode", "title": "Doc Ep",
							"grandparentTitle": "Planet Earth", "parentIndex": 1, "index": 1,
							"librarySectionID": "9", "librarySectionTitle": "Documentaries",
						},
					},
				},
			})
		case "/library/metadata/rk-movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "rk-movie", "type": "movie", "title": "Dango Film", "year": 2023,
							"librarySectionID": "2", "librarySectionTitle": "Movies",
							"Guid": []map[string]string{{"id": "tmdb://98765"}},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mod := plex.NewModule(plexsdk.WithHTTPClient(srv.Client()))
	conn, err := mod.OpenConnection(context.Background(), contracts.ConnectionBinding{
		ServerURL: srv.URL,
		Token:     "plex-tok",
		ProfileID: "alice",
		Scopes:    []string{"1", "Movies"},
	})
	if err != nil {
		t.Fatalf("OpenConnection: %v", err)
	}

	page1, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{
		Trigger: "poll",
		Since:   time.Unix(nowUnix, 0),
		Limit:   2,
	})
	if err != nil {
		t.Fatalf("ReadObservations page 1: %v", err)
	}
	if !page1.HasMore || page1.NextCursor != "2" || len(page1.Observations) != 2 {
		t.Fatalf("unexpected page 1: %+v", page1)
	}
	if page1.Observations[0].SeriesTitle != "Frieren" || page1.Observations[0].EpisodeNumber != 28 || page1.Observations[0].MediaItemID != "tvdb:424536" {
		t.Fatalf("expected series TVDB 424536 (not episode 900099), got %+v", page1.Observations[0])
	}
	if page1.Observations[1].SeriesTitle != "Gintama" || page1.Observations[1].MediaItemID != "tvdb:79895" || page1.Observations[1].SeasonNumber != 0 || page1.Observations[1].EpisodeNumber != 2 || page1.Observations[1].MediaType != "anime" {
		t.Fatalf("expected special S0E2 anime with series TVDB 79895, got %+v", page1.Observations[1])
	}

	page2, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{
		Trigger: "poll",
		Since:   time.Unix(nowUnix, 0),
		Cursor:  page1.NextCursor,
		Limit:   2,
	})
	if err != nil {
		t.Fatalf("ReadObservations page 2: %v", err)
	}
	if page2.HasMore || len(page2.Observations) != 1 {
		t.Fatalf("unexpected page 2: %+v", page2)
	}
	if page2.Observations[0].MediaType != "movie" || page2.Observations[0].MediaItemID != "tmdb:98765" || page2.Observations[0].SeasonNumber != 1 || page2.Observations[0].EpisodeNumber != 1 {
		t.Fatalf("unexpected movie observation: %+v", page2.Observations[0])
	}
}

func TestPlexLibraryModule_SeriesIdentityFailureAndIsolation(t *testing.T) {
	nowUnix := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/sessions/history/all":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						// Series parent fails 404 -> episode Guid must NEVER be promoted
						{"ratingKey": "ep-fail-parent", "type": "episode", "title": "Fail Parent Ep", "viewedAt": nowUnix + 1, "userName": "alice"},
						// Series has no external IDs + localized title
						{"ratingKey": "ep-local", "type": "episode", "title": "Loc Ep", "viewedAt": nowUnix + 2, "userName": "alice"},
					},
				},
			})
		case "/library/metadata/ep-fail-parent":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "ep-fail-parent", "grandparentRatingKey": "missing-series", "type": "episode",
							"grandparentTitle": "Broken Series", "parentIndex": 1, "index": 3,
							"Guid": []map[string]string{{"id": "tvdb://999888"}},
						},
					},
				},
			})
		case "/library/metadata/ep-local":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "ep-local", "grandparentRatingKey": "10", "type": "episode",
							"grandparentTitle": "Título Localizado", "parentIndex": 2, "index": 4,
							"Guid": []map[string]string{{"id": "tvdb://777666"}},
						},
					},
				},
			})
		case "/library/metadata/10":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{"ratingKey": "10", "type": "show", "title": "Título Localizado", "originalTitle": "Original Japanese Title"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mod := plex.NewModule(plexsdk.WithHTTPClient(srv.Client()))
	conn, err := mod.OpenConnection(context.Background(), contracts.ConnectionBinding{
		ConnectionID: "c1", ServerURL: srv.URL, Token: "tok", ProfileID: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual", Limit: 10})
	if err != nil {
		t.Fatalf("ReadObservations: %v", err)
	}
	if !page.IncompleteCoverage || len(page.CoverageWarnings) == 0 {
		t.Fatalf("expected IncompleteCoverage on missing parent metadata, got %+v", page)
	}
	if len(page.Observations) != 2 {
		t.Fatalf("expected 2 observations, got %+v", page.Observations)
	}
	if page.Observations[0].MediaItemID == "tvdb:999888" || page.Observations[0].MediaItemID != "" {
		t.Fatalf("episode ID must NOT become series MediaItemID when parent fails, got %q", page.Observations[0].MediaItemID)
	}
	if page.Observations[0].ScanMeta == nil || page.Observations[0].ScanMeta.EpisodeProviderIDs["tvdb"] != "999888" {
		t.Fatalf("expected episode ID preserved separately in ScanMeta, got %+v", page.Observations[0].ScanMeta)
	}
	if page.Observations[1].MediaItemID != "plex:10" || page.Observations[1].ScanMeta.OriginalSeriesTitle != "Original Japanese Title" {
		t.Fatalf("expected plex:10 native series fallback with OriginalSeriesTitle, got %+v", page.Observations[1])
	}

	// Second independent server using colliding ratingKey "10" must NEVER read conn1's cache
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/sessions/history/all":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "ep-s2", "type": "episode", "viewedAt": nowUnix + 5, "userName": "bob"}}}})
		case "/library/metadata/ep-s2":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "ep-s2", "grandparentRatingKey": "10", "type": "episode", "grandparentTitle": "Server Two Show", "parentIndex": 1, "index": 1}}}})
		case "/library/metadata/10":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "10", "type": "show", "title": "Server Two Show", "Guid": []map[string]string{{"id": "tvdb://22222"}}}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()
	conn2, _ := plex.NewModule(plexsdk.WithHTTPClient(srv2.Client())).OpenConnection(context.Background(), contracts.ConnectionBinding{ConnectionID: "c2", ServerURL: srv2.URL, Token: "t2", ProfileID: "bob"})
	p2, err := conn2.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual"})
	if err != nil || len(p2.Observations) != 1 || p2.Observations[0].MediaItemID != "tvdb:22222" {
		t.Fatalf("expected isolated connection cache to resolve tvdb:22222, got %+v err=%v", p2, err)
	}
}

func TestPlexLibraryModule_UntilUpperBoundStabilizesOffsetPagination(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	includeAfter := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/sessions/history/all":
			items := []map[string]any{
				{"ratingKey": "m1", "type": "movie", "title": "First", "viewedAt": t0.Unix() + 10, "userName": "alice"},
				{"ratingKey": "m2", "type": "movie", "title": "Second", "viewedAt": t0.Unix() + 20, "userName": "alice"},
			}
			if includeAfter {
				items = append([]map[string]any{
					{"ratingKey": "m3", "type": "movie", "title": "After Until", "viewedAt": t0.Unix() + 90, "userName": "alice"},
				}, items...)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": items}})
		case "/library/metadata/m1":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "m1", "type": "movie", "title": "First"}}}})
		case "/library/metadata/m2":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "m2", "type": "movie", "title": "Second"}}}})
		case "/library/metadata/m3":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "m3", "type": "movie", "title": "After Until"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, _ := plex.NewModule(plexsdk.WithHTTPClient(srv.Client())).OpenConnection(context.Background(), contracts.ConnectionBinding{
		ServerURL: srv.URL, Token: "t", ProfileID: "alice",
	})
	until := time.Unix(t0.Unix()+30, 0).UTC()
	p1, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual", Since: t0, Until: until, Limit: 1})
	if err != nil || !p1.HasMore || len(p1.Observations) != 1 || p1.Observations[0].SeriesTitle != "First" {
		t.Fatalf("unexpected page 1: %+v err=%v", p1, err)
	}
	includeAfter = true
	p2, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual", Since: t0, Until: until, Cursor: p1.NextCursor, Limit: 1})
	if err != nil || p2.HasMore || len(p2.Observations) != 1 || p2.Observations[0].SeriesTitle != "Second" {
		t.Fatalf("post-Until item shifted offset or leaked into window: %+v err=%v", p2, err)
	}
}
