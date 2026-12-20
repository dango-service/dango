package silo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
)

func TestSiloNativeReaderPreservesScopeSeriesIdentitySpecialsAndDates(t *testing.T) {
	ctx := context.Background()
	progressReads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa_fixture" || r.Header.Get("X-Profile-Id") != "profile-a" {
			t.Errorf("credentials/profile not scoped")
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/prefix/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"lib-a","name":"Anime","type":"series"},{"id":"lib-b","name":"Movies","type":"movies"}]}`)
		case "/prefix/api/v2/progress":
			progressReads++
			if r.URL.Query().Get("status") != "completed" || r.URL.Query().Get("library_id") != "lib-a" {
				t.Errorf("unscoped progress: %s", r.URL)
			}
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprint(w, `{"items":[{"media_item_id":"ep-18","completed":true,"updated_at":"2020-01-02T03:04:05.123456789Z"}],"page":{"has_more":true,"next_cursor":"native-2"}}`)
			} else {
				fmt.Fprint(w, `{"items":[{"media_item_id":"ep-19","completed":true,"updated_at":"2020-01-03T03:04:05Z"}],"page":{"has_more":false}}`)
			}
		case "/prefix/api/v2/catalog/items/ep-18", "/prefix/api/v2/catalog/items/ep-19":
			id := strings.TrimPrefix(r.URL.Path, "/prefix/api/v2/catalog/items/")
			fmt.Fprintf(w, `{"content_id":%q,"type":"episode","series_id":"series-a","title":"A special","tvdb_id":"999999","season_number":0,"episode_number":18}`, id)
		case "/prefix/api/v2/catalog/items/series-a":
			fmt.Fprint(w, `{"content_id":"series-a","type":"series","title":"Canonical series","tvdb_id":"100","tmdb_id":"200","year":2020}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	m := NewModule(srv.Client())
	b := contracts.ConnectionBinding{ServerURL: srv.URL + "/prefix", Token: "sa_fixture", ConnectionID: "conn", UserID: "u", ProfileID: "profile-a", Scopes: []string{"lib-a"}}
	c, err := m.OpenConnection(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	page, err := c.ReadObservations(ctx, contracts.ScanRequest{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Observations) != 1 || !page.HasMore {
		t.Fatalf("page=%+v", page)
	}
	obs := page.Observations[0]
	if obs.MediaItemID != "tvdb:100" || obs.SeasonNumber != 0 || obs.EpisodeNumber != 18 || obs.SeriesTitle != "Canonical series" || obs.MediaType != "anime" {
		t.Fatalf("identity or coordinates lost: %+v", obs)
	}
	if obs.WatchedAt == nil || obs.WatchedAt.Format(time.RFC3339Nano) != "2020-01-02T03:04:05.123456789Z" || !obs.Historical {
		t.Fatalf("source date changed: %+v", obs)
	}
	if obs.ScanMeta.EpisodeProviderIDs["tvdb"] != "999999" {
		t.Fatal("episode ID lost")
	}
	other := b
	other.ConnectionID = "other"
	otherConn, err := m.OpenConnection(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherConn.ReadObservations(ctx, contracts.ScanRequest{Cursor: page.NextCursor}); err == nil {
		t.Fatal("cross-connection cursor accepted")
	}
	second, err := c.ReadObservations(ctx, contracts.ScanRequest{Cursor: page.NextCursor})
	if err != nil || len(second.Observations) != 1 || second.HasMore {
		t.Fatalf("second=%+v err=%v", second, err)
	}
	until, _ := time.Parse(time.RFC3339, "2019-01-01T00:00:00Z")
	filtered, err := c.ReadObservations(ctx, contracts.ScanRequest{Until: until})
	if err != nil || len(filtered.Observations) != 0 || !filtered.HasMore {
		t.Fatalf("upper-bound filtering lost pagination: %+v %v", filtered, err)
	}
	b.Scopes = nil
	empty, err := m.OpenConnection(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	before := progressReads
	emptyPage, err := empty.ReadObservations(ctx, contracts.ScanRequest{})
	if err != nil || len(emptyPage.Observations) > 0 || progressReads != before {
		t.Fatal("empty selection read every library")
	}
}

func TestSiloReaderErrorsNeverPretendCoverageIsComplete(t *testing.T) {
	for _, mode := range []string{"invalid_envelope", "metadata_503", "missing_parent", "invalid_date", "stalled_cursor", "unplayed"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/user/libraries":
					fmt.Fprint(w, `{"items":[{"id":"lib","name":"Series","type":"series"}]}`)
				case "/api/v2/progress":
					if mode == "invalid_envelope" {
						fmt.Fprint(w, `{"data":[]}`)
						return
					}
					date := "2020-01-01T00:00:00Z"
					if mode == "invalid_date" {
						date = "bad"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"media_item_id": "ep", "completed": mode != "unplayed", "updated_at": date}}, "page": map[string]any{"has_more": mode == "stalled_cursor"}})
				case "/api/v2/catalog/items/ep":
					if mode == "metadata_503" {
						w.WriteHeader(503)
						return
					}
					if mode == "stalled_cursor" {
						fmt.Fprint(w, `{"content_id":"ep","type":"movie","title":"Movie"}`)
						return
					}
					fmt.Fprint(w, `{"content_id":"ep","type":"episode","season_number":1,"episode_number":1}`)
				default:
					t.Errorf("unexpected %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			c, err := NewModule(srv.Client()).OpenConnection(context.Background(), contracts.ConnectionBinding{ServerURL: srv.URL, Token: "sa_fixture", ConnectionID: "c", UserID: "u", ProfileID: "p", Scopes: []string{"lib"}})
			if err != nil {
				t.Fatal(err)
			}
			page, err := c.ReadObservations(context.Background(), contracts.ScanRequest{})
			if mode == "invalid_date" {
				if err == nil && !page.IncompleteCoverage {
					t.Fatal("invalid date accepted")
				}
			} else if mode == "unplayed" {
				if err != nil || len(page.Observations) > 0 {
					t.Fatal("unplayed item emitted")
				}
			} else if err == nil {
				t.Fatalf("%s silently accepted: %+v", mode, page)
			}
		})
	}
}
