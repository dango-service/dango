package anilist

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
	goanilist "github.com/dango-service/go-anilist"
)

func TestReadingFormatBlocksWrongDirectCatalogIDBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		source, format string
		reject         bool
	}{
		{"novel", "MANGA", true}, {"novel", "", true}, {"manga", "NOVEL", true}, {"novel", "NOVEL", false},
	} {
		t.Run(tc.source+"_"+tc.format, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
				t.Fatal(err)
			}
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query string `json:"query"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				if strings.Contains(request.Query, "mutation") {
					writes++
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{"id": 188249, "type": "MANGA", "format": tc.format, "title": map[string]string{"romaji": "Guimi Zhi Zhu"}}}})
			}))
			defer server.Close()
			d := NewDispatcher(db, nil, server.Client())
			client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
			item := &model.OutboxItem{UserID: "reader", MediaType: tc.source, MediaItemID: "anilist:188249", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: 162}
			if tc.reject {
				err = d.dispatchWithClient(ctx, client, item, nil)
				if !errors.Is(err, resolution.ErrNeedsReview) {
					t.Fatalf("wrong format must require review: %v", err)
				}
			} else {
				media, resolveErr := d.resolveMedia(ctx, client, item)
				if resolveErr != nil || media == nil {
					t.Fatalf("valid novel rejected: %v", resolveErr)
				}
			}
			if writes != 0 {
				t.Fatalf("unexpected catalog mutations: %d", writes)
			}
		})
	}
}

func TestNovelTitleSearchNeverSubstitutesItsComicAdaptation(t *testing.T) {
	for _, includeNovel := range []bool{false, true} {
		t.Run(map[bool]string{false: "only comic exists", true: "novel and comic share a title"}[includeNovel], func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				media := []any{map[string]any{"id": 188249, "type": "MANGA", "format": "MANGA", "title": map[string]string{"romaji": "Lord of Mysteries"}}}
				if includeNovel {
					media = append(media, map[string]any{"id": 777666, "type": "MANGA", "format": "NOVEL", "title": map[string]string{"romaji": "Lord of Mysteries"}})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Page": map[string]any{"media": media}}})
			}))
			defer server.Close()
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{UserID: "reader", MediaType: "novel", MediaItemID: "Lord of Mysteries", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: 162}
			media, err := d.resolveMedia(ctx, goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL)), item)
			if !errors.Is(err, resolution.ErrNeedsReview) || media != nil {
				t.Fatalf("unverified novel edition: %+v %v", media, err)
			}
		})
	}
}

func TestExplicitReadingMALIDCannotFallBackToComicTitleSearch(t *testing.T) {
	for _, kind := range []string{"manga", "novel"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
				t.Fatal(err)
			}
			searches, writes := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query string `json:"query"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				if strings.Contains(request.Query, "mutation") {
					writes++
				}
				if strings.Contains(request.Query, "Page") {
					searches++
					_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":188249,"type":"MANGA","format":"MANGA","title":{"romaji":"Lord of Mysteries"}}]}}}`))
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"errors":[{"message":"Not Found.","status":404}],"data":{"Media":null}}`))
			}))
			defer server.Close()
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{UserID: "reader", MediaType: kind, MediaItemID: "mal:162032", SeriesTitle: "Lord of Mysteries", SeasonNumber: 1, EpisodeNumber: 164}
			err = d.dispatchWithClient(ctx, goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL)), item, nil)
			if !errors.Is(err, resolution.ErrNeedsReview) || searches != 0 || writes != 0 {
				t.Fatalf("explicit identity was replaced: error=%v searches=%d writes=%d", err, searches, writes)
			}
			reviews, err := db.GetReviews(ctx, "reader")
			if err != nil || len(reviews) != 1 || reviews[0].SourceID != "162032" || reviews[0].CandidateTargetID != "" {
				t.Fatalf("missing identity review: %+v %v", reviews, err)
			}
		})
	}
}

func TestConflictingPairCannotReplaceVerifiedNovelOrWrite(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "reading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader"}); err != nil {
		t.Fatal(err)
	}
	rules, err := db.GetSyncRules(ctx, "reader")
	if err != nil {
		t.Fatal(err)
	}
	rules.NovelSkipMissingReview = true
	if err := db.SaveSyncRules(ctx, "reader", rules); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfirmReadingIDPair(ctx, "reader", "novel", 101, 102); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Query, "mutation") {
			t.Error("wrong edition was written")
		}
		_, _ = w.Write([]byte(`{"data":{"Media":{"id":101,"idMal":103,"type":"MANGA","format":"NOVEL","title":{"romaji":"Shared"}}}}`))
	}))
	defer server.Close()
	d := NewDispatcher(db, nil, server.Client())
	item := &model.OutboxItem{UserID: "reader", MediaType: "novel", MediaItemID: "reading-pair:101:103", SeriesTitle: "Shared", SeasonNumber: 1, EpisodeNumber: 10}
	media, err := d.resolveMedia(ctx, goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL)), item)
	if media != nil || !errors.Is(err, resolution.ErrNeedsReview) {
		t.Fatalf("conflicting pair: %+v %v", media, err)
	}
	if id, err := db.ReadingMALID(ctx, "reader", "novel", 101); err != nil || id != 102 {
		t.Fatalf("verified link changed: %d %v", id, err)
	}
	reviews, err := db.GetReviews(ctx, "reader")
	if err != nil || len(reviews) != 1 || reviews[0].SourceProvider != "reading-pair" || reviews[0].SourceID != "101:103" {
		t.Fatalf("incorrect review scope: %+v %v", reviews, err)
	}
}
