package jellyfin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	jfsdk "github.com/dango-service/go-jellyfin"
)

func TestJellyfinLibraryModule_OpenConnectionValidation(t *testing.T) {
	mod := jellyfin.NewModule()
	if _, err := mod.OpenConnection(context.Background(), contracts.ConnectionBinding{ServerURL: "http://jf.local"}); !errors.Is(err, contracts.ErrPermanentConfig) {
		t.Fatalf("expected ErrPermanentConfig when profile missing, got %v", err)
	}
}

func TestJellyfinLibraryModule_RealReaderPaginationNestedScopeAndSeriesIdentity(t *testing.T) {
	cutoff := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/jf-user-1/Items":
			startIndex := r.URL.Query().Get("startIndex")
			if startIndex == "" || startIndex == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 4,
					"Items": []map[string]any{
						{
							"Id":                "ep-1",
							"ParentId":          "season-2",
							"SeriesId":          "series-anime",
							"Type":              "Episode",
							"Name":              "Episode Missing Number",
							"SeriesName":        "Anime Example",
							"ParentIndexNumber": 2,
							"IndexNumber":       0,
							"ProductionYear":    2024,
							"ProviderIds":       map[string]string{"Tvdb": "900111"}, // Episode ID, NOT Series ID
							"Genres":            []string{"Anime"},
							"UserData": map[string]any{
								"Played":         true,
								"PlayCount":      1,
								"LastPlayedDate": "2026-03-01T11:00:00Z",
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 4,
				"Items": []map[string]any{
					{
						"Id":                "ep-other-lib",
						"ParentId":          "season-other",
						"SeriesId":          "series-other",
						"Type":              "Episode",
						"Name":              "Other Library Ep",
						"SeriesName":        "Drama Show",
						"ParentIndexNumber": 1,
						"IndexNumber":       3,
						"UserData":          map[string]any{"Played": true, "LastPlayedDate": "2026-03-01T11:30:00Z"},
					},
					{
						"Id":             "mov-2",
						"ParentId":       "lib-movies",
						"Type":           "Movie",
						"Name":           "Stale Skipped Movie",
						"ProductionYear": 2020,
						"ProviderIds":    map[string]string{"Tmdb": "111"},
						"UserData": map[string]any{
							"Played":         true,
							"PlayCount":      1,
							"LastPlayedDate": "2026-02-01T00:00:00Z", // before cutoff
						},
					},
					{
						"Id":          "mov-3",
						"ParentId":    "lib-anime",
						"Type":        "Movie",
						"Name":        "Timestamp-less Marked Film",
						"ProviderIds": map[string]string{"Imdb": "tt9999999"},
						"UserData":    map[string]any{"Played": true},
					},
				},
			})
		case "/Users/jf-user-1/Items/season-2":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "season-2", "Type": "Season", "ParentId": "series-anime"})
		case "/Users/jf-user-1/Items/series-anime":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "series-anime", "Type": "Series", "Name": "Anime Example", "ParentId": "lib-anime", "ProviderIds": map[string]string{"Tvdb": "555111"}})
		case "/Users/jf-user-1/Items/lib-anime":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "lib-anime", "Name": "Anime", "Type": "CollectionFolder"})
		case "/Users/jf-user-1/Items/season-other":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "season-other", "Type": "Season", "ParentId": "series-other"})
		case "/Users/jf-user-1/Items/series-other":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "series-other", "Type": "Series", "Name": "Drama Show", "ParentId": "lib-drama", "ProviderIds": map[string]string{"Tvdb": "777"}})
		case "/Users/jf-user-1/Items/lib-drama":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "lib-drama", "Name": "Drama", "Type": "CollectionFolder"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mod := jellyfin.NewModule(jfsdk.WithHTTPClient(srv.Client()))
	conn, err := mod.OpenConnection(context.Background(), contracts.ConnectionBinding{
		ConnectionID: "dango-conn-uuid",
		ServerURL:    srv.URL,
		Token:        "jf-key",
		ProfileID:    "jf-user-1",
		Scopes:       []string{"lib-anime"},
	})
	if err != nil {
		t.Fatalf("OpenConnection: %v", err)
	}

	// Page 1: verifies nested season-2 -> series-anime -> lib-anime ancestry + uses Series Tvdb 555111 (NOT Episode Tvdb 900111)
	p1, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{
		Trigger:   "scheduled",
		LibraryID: "dango-conn-uuid", // Must NOT confuse Dango ConnectionID with remote Jellyfin library ID!
		Since:     cutoff,
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("ReadObservations page 1: %v", err)
	}
	if !p1.HasMore || p1.NextCursor != "1" || len(p1.Observations) != 1 {
		t.Fatalf("unexpected page 1: %+v", p1)
	}
	if p1.Observations[0].MediaType != "anime" || p1.Observations[0].SeasonNumber != 2 || p1.Observations[0].EpisodeNumber != 0 || p1.Observations[0].MediaItemID != "tvdb:555111" {
		t.Fatalf("expected series tvdb:555111 (not episode 900111) S2E0 anime, got %+v", p1.Observations[0])
	}
	if p1.Observations[0].ScanMeta == nil || p1.Observations[0].ScanMeta.EpisodeProviderIDs["tvdb"] != "900111" || p1.Observations[0].ScanMeta.LibraryID != "lib-anime" {
		t.Fatalf("expected episode ID preserved separately + resolved LibraryID=lib-anime, got %+v", p1.Observations[0].ScanMeta)
	}

	// Page 2: excludes ep-other-lib (verified lib-drama), excludes stale mov-2, keeps mov-3 inside lib-anime
	p2, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{
		Trigger: "scheduled",
		Since:   cutoff,
		Cursor:  p1.NextCursor,
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("ReadObservations page 2: %v", err)
	}
	if p2.HasMore || len(p2.Observations) != 1 {
		t.Fatalf("unexpected page 2 (expected mov-3 only): %+v", p2)
	}
	if p2.Observations[0].MediaItemID != "imdb:tt9999999" || p2.Observations[0].WatchedAt != nil || !p2.Observations[0].Historical {
		t.Fatalf("unexpected timestamp-less movie observation: %+v", p2.Observations[0])
	}
}

func TestJellyfinLibraryModule_MissingAncestryAndTransientMetadataErrors(t *testing.T) {
	for _, scenario := range []string{"missing_parent_with_scope", "transient_series_failure", "absent_series_external_id"} {
		t.Run(scenario, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/Users/alice/Items":
					parent := "season-1"
					if scenario == "missing_parent_with_scope" {
						parent = ""
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"TotalRecordCount": 1,
						"Items": []map[string]any{
							{
								"Id": "ep-1", "Type": "Episode", "Name": "Ep", "SeriesId": "series-1",
								"SeriesName": "Localized Name", "ParentId": parent,
								"ParentIndexNumber": 1, "IndexNumber": 4,
								"ProviderIds": map[string]string{"Tvdb": "999111"},
								"UserData":    map[string]any{"Played": true},
							},
						},
					})
				case "/Users/alice/Items/season-1":
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "season-1", "Type": "Season", "ParentId": "series-1"})
				case "/Users/alice/Items/series-1":
					if scenario == "transient_series_failure" {
						http.Error(w, "upstream 500", http.StatusInternalServerError)
						return
					}
					if scenario == "absent_series_external_id" {
						_ = json.NewEncoder(w).Encode(map[string]any{"Id": "series-1", "Type": "Series", "Name": "Localized Name", "ParentId": "lib-1"})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "series-1", "Type": "Series", "Name": "Series", "ParentId": "lib-1", "ProviderIds": map[string]string{"Tvdb": "100"}})
				case "/Users/alice/Items/lib-1":
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "lib-1", "Type": "CollectionFolder", "Name": "Anime"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			var scopes []string
			if scenario == "missing_parent_with_scope" {
				scopes = []string{"lib-1"}
			}
			conn, err := jellyfin.NewModule(jfsdk.WithHTTPClient(srv.Client())).OpenConnection(context.Background(), contracts.ConnectionBinding{
				ServerURL: srv.URL, Token: "tok", ProfileID: "alice", Scopes: scopes,
			})
			if err != nil {
				t.Fatal(err)
			}
			page, err := conn.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual"})
			switch scenario {
			case "missing_parent_with_scope":
				if err == nil && len(page.Observations) > 0 {
					t.Fatalf("expected error or zero observations when ancestry missing, got page=%+v", page)
				}
			case "transient_series_failure":
				if !page.IncompleteCoverage || (len(page.Observations) > 0 && page.Observations[0].MediaItemID == "tvdb:999111") {
					t.Fatalf("expected IncompleteCoverage and no episode-ID promotion on series outage, got %+v", page)
				}
			case "absent_series_external_id":
				if err != nil || len(page.Observations) != 1 || page.Observations[0].MediaItemID != "jellyfin:series-1" {
					t.Fatalf("expected jellyfin:series-1 fallback (not tvdb:999111), got %+v err=%v", page, err)
				}
			}
		})
	}
}
