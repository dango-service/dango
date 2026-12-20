package anilist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	goanilist "github.com/dango-service/go-anilist"
)

func TestAniListReadingTitleSearchFindsLongAndPartialTitlesSafely(t *testing.T) {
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
				var request struct {
					Variables struct {
						Search string `json:"search"`
						Type   string `json:"type"`
					} `json:"variables"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request.Variables.Type != "MANGA" {
					t.Error("search escaped manga scope")
				}
				w.Header().Set("Content-Type", "application/json")
				if mode == "http_401" {
					w.WriteHeader(401)
					_, _ = w.Write([]byte(`{"errors":[{"message":"Unauthorized","status":401}]}`))
					return
				}
				if mode == "invalid_long_query" && request.Variables.Search == full {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"errors":[{"message":"Query too long","status":400}]}`))
					return
				}
				data := []any{}
				if request.Variables.Search == "Sono Akuyaku Kizoku" {
					title := canonical
					if mode == "fragment_is_not_evidence" {
						title = "Sono Akuyaku Kizoku"
					}
					entry := map[string]any{"id": 186330, "type": "MANGA", "title": map[string]string{"romaji": title}}
					if mode == "alias" {
						entry["title"] = map[string]string{"romaji": "An English localized title"}
						entry["synonyms"] = []string{title}
					}
					data = append(data, entry)
					if mode == "ambiguous" {
						data = append(data, map[string]any{"id": 999, "type": "MANGA", "title": map[string]string{"romaji": title}})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Page": map[string]any{"media": data}}})
			}))
			defer server.Close()
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{UserID: "reader", MediaType: "manga", SeriesTitle: full, SeasonNumber: 1, EpisodeNumber: 2}
			if mode == "main" || mode == "strict_threshold" {
				item.SeriesTitle = main
			}
			media, err := d.resolveMedia(ctx, goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL)), item)
			success := mode == "full" || mode == "main" || mode == "alias" || mode == "invalid_long_query"
			if success && (err != nil || media == nil || media.ID != 186330) {
				t.Fatalf("media=%+v err=%v", media, err)
			}
			if !success && (err == nil || media != nil) {
				t.Fatalf("unsafe resolution: media=%+v err=%v", media, err)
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
