package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestExclusions_CollectionExcludedTestAndWarGenreInSeries(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	// Configure via real HTTP API: exclude collection "ExcludedTest" and genre "War".
	saveRec := httptest.NewRecorder()
	s.ServeHTTP(saveRec, authenticatedRequest(http.MethodPost, "/api/v1/integrations/sync-options", session, strings.NewReader(`{
		"excluded_collections": ["ExcludedTest"],
		"excluded_genres": ["War"]
	}`)))
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save exclusions failed: %d %s", saveRec.Code, saveRec.Body.String())
	}

	token, _ := crypto.Encrypt("tok", s.encKey)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		ID: "trakt-auth", UserID: user.ID, Tracker: "trakt", AccessToken: token, ClientID: "cid", IsEnabled: true, SyncShows: true, SyncAnime: true,
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("plex webhook excludes ExcludedTest collection and War / War & Politics genres but allows Star Wars", func(t *testing.T) {
		plexMeta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/library/metadata/show-excluded":
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"show-excluded","type":"show","title":"Ignored Collection Show","librarySectionID":1,"librarySectionTitle":"Series","Guid":[{"id":"tvdb://101"}],"Collection":[{"tag":"ExcludedTest"}]}]}}`)
			case "/library/metadata/show-war":
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"show-war","type":"show","title":"Band of Brothers","librarySectionID":1,"librarySectionTitle":"Series","Guid":[{"id":"tvdb://102"}],"Genre":[{"tag":"War"}]}]}}`)
			case "/library/metadata/show-war-politics":
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"show-war-politics","type":"show","title":"House of Cards","librarySectionID":1,"librarySectionTitle":"Series","Guid":[{"id":"tvdb://103"}],"Genre":[{"tag":"Drama"},{"tag":"War & Politics"}]}]}}`)
			case "/library/metadata/show-star-wars":
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"show-star-wars","type":"show","title":"Star Wars","librarySectionID":1,"librarySectionTitle":"Series","Guid":[{"id":"tvdb://104"}],"Collection":[{"tag":"BBBB"}],"Genre":[{"tag":"Sci-Fi & Fantasy"}]}]}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer plexMeta.Close()

		_ = db.UpsertConnection(ctx, &model.MediaConnection{
			ID: "plex-excl", UserID: user.ID, ServerType: "plex", ServerURL: plexMeta.URL,
			ServerToken: token, RemoteUserID: "u", RemoteUsername: user.Username, WebhookSecret: "excl-sec", IsActive: true,
		})

		postPlex := func(showKey, title string) (int, map[string]any) {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			field, _ := mw.CreateFormField("payload")
			_, _ = fmt.Fprintf(field, `{"event":"media.scrobble","Account":{"id":1,"title":%q},"Metadata":{"ratingKey":"ep-%s","type":"episode","index":1,"parentIndex":1,"title":"Ep 1","grandparentTitle":%q,"grandparentRatingKey":%q,"librarySectionID":1,"librarySectionTitle":"Series","lastViewedAt":%d}}`, user.Username, showKey, title, showKey, time.Now().Unix())
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/plex/excl-sec", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			var parsed map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
			return rec.Code, parsed
		}

		for _, tc := range []struct {
			key, title, wantStatus string
		}{
			{"show-excluded", "Ignored Collection Show", "ignored"},
			{"show-war", "Band of Brothers", "ignored"},
			{"show-war-politics", "House of Cards", "ignored"},
			{"show-star-wars", "Star Wars", "queued"},
		} {
			code, resp := postPlex(tc.key, tc.title)
			if code != http.StatusOK || resp["status"] != tc.wantStatus {
				t.Fatalf("plex %s (%s) => code=%d resp=%+v (want status=%q)", tc.key, tc.title, code, resp, tc.wantStatus)
			}
		}
	})

	t.Run("silo full scan marks ExcludedTest collection and Shogun War & Politics as superseded while queueing allowed series", func(t *testing.T) {
		siloToken, _ := crypto.Encrypt("sa_fixture", s.encKey)
		siloServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/user/libraries":
				fmt.Fprint(w, `{"items":[{"id":"lib-series","name":"Series","type":"series"}]}`)
			case "/api/v2/progress":
				fmt.Fprint(w, `{"items":[
					{"media_item_id":"ep-nightshift","completed":true,"updated_at":"2026-12-07T10:00:00Z"},
					{"media_item_id":"ep-makina","completed":true,"updated_at":"2026-12-07T10:01:00Z"},
					{"media_item_id":"ep-cia","completed":true,"updated_at":"2026-12-07T10:02:00Z"},
					{"media_item_id":"ep-shogun","completed":true,"updated_at":"2026-12-07T10:03:00Z"},
					{"media_item_id":"ep-ok","completed":true,"updated_at":"2026-12-07T10:04:00Z"}
				],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-nightshift":
				fmt.Fprint(w, `{"content_id":"ep-nightshift","type":"episode","title":"Ep 1","series_id":"s-nightshift","season_number":1,"episode_number":1,"tvdb_id":"1001"}`)
			case "/api/v2/catalog/items/s-nightshift":
				fmt.Fprint(w, `{"content_id":"s-nightshift","type":"series","title":"The Night Shift","year":2014,"tvdb_id":"2001","genres":["Drama"]}`)
			case "/api/v2/catalog/items/s-nightshift/collections":
				fmt.Fprint(w, `{"items":[{"title":"ExcludedTest"}],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-makina":
				fmt.Fprint(w, `{"content_id":"ep-makina","type":"episode","title":"Ep 1","series_id":"s-makina","season_number":1,"episode_number":1,"tvdb_id":"1004"}`)
			case "/api/v2/catalog/items/s-makina":
				fmt.Fprint(w, `{"content_id":"s-makina","type":"series","title":"Makina-san's a Love Bot?!","year":2025,"tvdb_id":"2004","genres":["Comedy"]}`)
			case "/api/v2/catalog/items/s-makina/collections":
				fmt.Fprint(w, `{"items":[{"title":"ExcludedTest"}],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-cia":
				fmt.Fprint(w, `{"content_id":"ep-cia","type":"episode","title":"Ep 1","series_id":"s-cia","season_number":1,"episode_number":1,"tvdb_id":"1005"}`)
			case "/api/v2/catalog/items/s-cia":
				fmt.Fprint(w, `{"content_id":"s-cia","type":"series","title":"CIA","year":2026,"tvdb_id":"2005","genres":["Crime","Drama"]}`)
			case "/api/v2/catalog/items/s-cia/collections":
				fmt.Fprint(w, `{"items":[{"title":"ExcludedTest"}],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-shogun":
				fmt.Fprint(w, `{"content_id":"ep-shogun","type":"episode","title":"Anjin","series_id":"s-shogun","season_number":1,"episode_number":1,"tvdb_id":"1002"}`)
			case "/api/v2/catalog/items/s-shogun":
				fmt.Fprint(w, `{"content_id":"s-shogun","type":"series","title":"Shōgun","year":2024,"tvdb_id":"2002","genres":["Drama","War & Politics"]}`)
			case "/api/v2/catalog/items/s-shogun/collections":
				fmt.Fprint(w, `{"items":[],"page":{"has_more":false}}`)
			case "/api/v2/catalog/items/ep-ok":
				fmt.Fprint(w, `{"content_id":"ep-ok","type":"episode","title":"Ep 1","series_id":"s-ok","season_number":1,"episode_number":1,"tvdb_id":"1003"}`)
			case "/api/v2/catalog/items/s-ok":
				fmt.Fprint(w, `{"content_id":"s-ok","type":"series","title":"Star Wars: Andor","year":2022,"tvdb_id":"2003","genres":["Sci-Fi & Fantasy"]}`)
			case "/api/v2/catalog/items/s-ok/collections":
				fmt.Fprint(w, `{"items":[{"title":"Sci-Fi"}],"page":{"has_more":false}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer siloServer.Close()

		_ = db.UpsertConnection(ctx, &model.MediaConnection{
			ID: "silo-excl", UserID: user.ID, ServerType: "silo", ServerURL: siloServer.URL,
			ServerToken: siloToken, RemoteUserID: "prof-1", RemoteUsername: user.Username, IsActive: true,
		})
		routeJSON, _ := json.Marshal(map[string][]string{
			model.LibraryRouteKey("silo", "silo-excl", "lib-series"): {"trakt"},
		})
		_ = db.SetSetting(ctx, "sync_routing_"+user.ID, string(routeJSON))

		beforePending, _ := s.outboxRepo.FetchPending(ctx, 50)
		scanRec := httptest.NewRecorder()
		s.ServeHTTP(scanRec, authenticatedRequest(http.MethodPost, "/api/v1/sync/full-scan?source=silo", session, nil))
		if scanRec.Code != http.StatusOK {
			t.Fatalf("silo full scan failed: %d %s", scanRec.Code, scanRec.Body.String())
		}
		var scanResp map[string]any
		_ = json.Unmarshal(scanRec.Body.Bytes(), &scanResp)
		if scanResp["queued_tasks"] != float64(1) || scanResp["skipped_count"] != float64(4) {
			t.Fatalf("expected 1 queued (Star Wars: Andor) and 4 skipped (3x ExcludedTest + Shogun), got %+v", scanResp)
		}
		afterPending, _ := s.outboxRepo.FetchPending(ctx, 50)
		if len(afterPending)-len(beforePending) != 1 {
			t.Fatalf("expected 1 new pending item, got delta=%d (%+v)", len(afterPending)-len(beforePending), afterPending)
		}
		foundAndor := false
		for _, it := range afterPending {
			if it.SeriesTitle == "The Night Shift" || it.SeriesTitle == "Makina-san's a Love Bot?!" || it.SeriesTitle == "CIA" || it.SeriesTitle == "Shōgun" {
				t.Fatalf("excluded Silo series was queued: %+v", it)
			}
			if it.SeriesTitle == "Star Wars: Andor" {
				foundAndor = true
			}
		}
		if !foundAndor {
			t.Fatalf("expected Star Wars: Andor in pending queue, got %+v", afterPending)
		}

		// Excluded watched items from Silo must appear at the top of Sync Timeline as SUPERSEDED with exclusion reason and server=Silo.
		evRec := httptest.NewRecorder()
		s.ServeHTTP(evRec, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=5", session, nil))
		if evRec.Code != http.StatusOK {
			t.Fatalf("events fetch failed: %d", evRec.Code)
		}
		var timeline []map[string]any
		if err := json.Unmarshal(evRec.Body.Bytes(), &timeline); err != nil {
			t.Fatal(err)
		}
		wantSuperseded := map[string]string{
			"The Night Shift":           "Excluded collection: ExcludedTest",
			"Makina-san's a Love Bot?!": "Excluded collection: ExcludedTest",
			"CIA":                       "Excluded collection: ExcludedTest",
			"Shōgun":                    "Excluded genre: War & Politics",
		}
		seenSuperseded := map[string]int{}
		for _, ev := range timeline {
			title := fmt.Sprint(ev["series_title"])
			wantErr, ok := wantSuperseded[title]
			if !ok {
				continue
			}
			if ev["status"] != "superseded" || ev["last_error"] != wantErr || ev["server"] != "Silo" {
				t.Fatalf("unexpected superseded timeline row for %q: %+v", title, ev)
			}
			seenSuperseded[title]++
		}
		for title := range wantSuperseded {
			if seenSuperseded[title] != 1 {
				t.Fatalf("expected 1 superseded Silo timeline entry for %q, got %d (timeline=%+v)", title, seenSuperseded[title], timeline)
			}
		}

		// Re-scanning must not duplicate superseded rows.
		scanRec2 := httptest.NewRecorder()
		s.ServeHTTP(scanRec2, authenticatedRequest(http.MethodPost, "/api/v1/sync/full-scan?source=silo", session, nil))
		if scanRec2.Code != http.StatusOK {
			t.Fatalf("second silo full scan failed: %d", scanRec2.Code)
		}
		evRec2 := httptest.NewRecorder()
		s.ServeHTTP(evRec2, authenticatedRequest(http.MethodGet, "/api/v1/events?limit=50", session, nil))
		var timeline2 []map[string]any
		_ = json.Unmarshal(evRec2.Body.Bytes(), &timeline2)
		countCIA := 0
		for _, ev := range timeline2 {
			if ev["series_title"] == "CIA" && ev["status"] == "superseded" {
				countCIA++
			}
		}
		if countCIA != 1 {
			t.Fatalf("rescanning duplicated superseded CIA timeline rows: count=%d", countCIA)
		}
	})

	t.Run("jellyfin webhook excludes ExcludedTest tag/collection and War / War & Politics genres", func(t *testing.T) {
		jfServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/Users/jf-u/Items/ep-jf-excluded":
				fmt.Fprint(w, `{"Id":"ep-jf-excluded","Type":"Episode","Name":"Ep 1","SeriesId":"jf-s-excluded","ParentId":"jf-s-excluded","IndexNumber":1,"ParentIndexNumber":1,"UserData":{"Played":true}}`)
			case "/Users/jf-u/Items/jf-s-excluded":
				fmt.Fprint(w, `{"Id":"jf-s-excluded","Type":"Series","Name":"JF ExcludedTest","ParentId":"jf-lib","ProviderIds":{"Tvdb":"3001"},"Tags":["ExcludedTest"],"Genres":["Drama"]}`)
			case "/Users/jf-u/Items/ep-jf-war":
				fmt.Fprint(w, `{"Id":"ep-jf-war","Type":"Episode","Name":"Ep 1","SeriesId":"jf-s-war","ParentId":"jf-s-war","IndexNumber":1,"ParentIndexNumber":1,"UserData":{"Played":true}}`)
			case "/Users/jf-u/Items/jf-s-war":
				fmt.Fprint(w, `{"Id":"jf-s-war","Type":"Series","Name":"JF War","ParentId":"jf-lib","ProviderIds":{"Tvdb":"3002"},"Genres":["War & Politics"]}`)
			case "/Users/jf-u/Items/jf-lib":
				fmt.Fprint(w, `{"Id":"jf-lib","Type":"CollectionFolder","Name":"Series"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer jfServer.Close()

		_ = db.UpsertConnection(ctx, &model.MediaConnection{
			ID: "jf-excl", UserID: user.ID, ServerType: "jellyfin", ServerURL: jfServer.URL,
			ServerToken: token, RemoteUserID: "jf-u", RemoteUsername: user.Username, WebhookSecret: "jf-excl-sec", IsActive: true,
		})

		for _, tc := range []struct {
			itemID, series string
		}{
			{"ep-jf-excluded", "JF ExcludedTest"},
			{"ep-jf-war", "JF War"},
		} {
			payload := fmt.Sprintf(`{"NotificationType":"PlaybackStop","UserId":"jf-u","Username":%q,"ItemId":%q,"ItemType":"Episode","Name":"Ep 1","SeriesName":%q,"SeasonNumber":1,"EpisodeNumber":1,"PlayedToCompletion":true}`, user.Username, tc.itemID, tc.series)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/jf-excl-sec", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			var resp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if rec.Code != http.StatusOK || resp["status"] != "ignored" {
				t.Fatalf("jellyfin %s (%s) should be ignored, got code=%d resp=%+v", tc.itemID, tc.series, rec.Code, resp)
			}
		}
	})
}
