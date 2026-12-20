package mal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestMALReadingTitleSearchFindsLongAndPartialTitlesSafely(t *testing.T) {
	const full = "Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru ～Shinshi na Doryoku de Saikyou to nari Fuguu na Oshikyara Tasukemakuru～"
	const main = "Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru"
	const canonical = "Sono Akuyaku Kizoku, Mama Heroine ga Suki Sugiru: Shinshi na Doryoku de Saikyou to Nari Fuguu na Oshi Chara Tasukemakuru"
	for _, mode := range []string{"full", "main", "alias", "ambiguous", "fragment_is_not_evidence", "disabled", "strict_threshold", "http_401", "invalid_long_query"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
				t.Fatal(err)
			}
			if mode == "disabled" || mode == "strict_threshold" {
				rules, err := db.GetSyncRules(ctx, "reader")
				if err != nil {
					t.Fatal(err)
				}
				rules.SearchFallbackThreshold = -1
				if mode == "strict_threshold" {
					rules.SearchFallbackThreshold = 99
				}
				if err := db.SaveSyncRules(ctx, "reader", rules); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls > 4 {
					t.Error("unbounded title search")
				}
				if r.URL.Path != "/manga" {
					t.Errorf("wrong resource: %s", r.URL.Path)
				}
				if !strings.Contains(r.URL.Query().Get("fields"), "alternative_titles") {
					t.Error("MAL aliases were not requested")
				}
				query := r.URL.Query().Get("q")
				w.Header().Set("Content-Type", "application/json")
				if mode == "http_401" {
					w.WriteHeader(401)
					_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
					return
				}
				if mode == "invalid_long_query" && query == full {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_query"}`))
					return
				}
				data := []any{}
				if query == "Sono Akuyaku Kizoku" {
					title := canonical
					if mode == "fragment_is_not_evidence" {
						title = "Sono Akuyaku Kizoku"
					}
					entry := map[string]any{"id": 177767, "media_type": "manga", "title": title}
					if mode == "alias" {
						entry["title"] = "An English localized title"
						entry["alternative_titles"] = map[string]any{"synonyms": []string{title}}
					}
					data = append(data, map[string]any{"node": entry})
					if mode == "ambiguous" {
						data = append(data, map[string]any{"node": map[string]any{"id": 999, "media_type": "manga", "title": title}})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer server.Close()
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{UserID: "reader", MediaType: "manga", SeriesTitle: full, SeasonNumber: 1, EpisodeNumber: 2}
			if mode == "main" || mode == "strict_threshold" {
				item.SeriesTitle = main
			}
			id, err := d.resolveMangaID(ctx, gomal.NewClient("fixture", gomal.WithHTTPClient(server.Client()), gomal.WithBaseURL(server.URL)), item)
			success := mode == "full" || mode == "main" || mode == "alias" || mode == "invalid_long_query"
			if success && (err != nil || id != 177767) {
				t.Fatalf("id=%d err=%v", id, err)
			}
			if !success && (err == nil || id != 0) {
				t.Fatalf("unsafe resolution: id=%d err=%v", id, err)
			}
			if mode == "ambiguous" || mode == "fragment_is_not_evidence" || mode == "disabled" || mode == "strict_threshold" {
				if !errors.Is(err, resolution.ErrNeedsReview) {
					t.Fatalf("expected review, got %v", err)
				}
			}
			if mode == "disabled" && calls != 0 {
				t.Fatalf("disabled search made %d requests", calls)
			}
			if mode == "http_401" && calls != 1 {
				t.Fatalf("auth failure retried with fragments: %d requests", calls)
			}
		})
	}
}
