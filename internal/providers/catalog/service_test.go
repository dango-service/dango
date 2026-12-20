package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	goanilist "github.com/dango-service/go-anilist"
)

func TestSharedCatalogService_EmptySourceReturnsError(t *testing.T) {
	svc := catalog.NewSharedCatalogService(nil)
	_, err := svc.ResolveCrossIdentity(context.Background(), "", "anilist")
	if err == nil {
		t.Error("expected error for empty source ID")
	}
}

func TestSharedCatalogService_MissingMappingReturnsErrCatalogMissing(t *testing.T) {
	svc := catalog.NewSharedCatalogService(nil)
	_, err := svc.ResolveCrossIdentity(context.Background(), "tvdb:999999", "anilist")
	if err != contracts.ErrCatalogMissing {
		t.Errorf("expected ErrCatalogMissing, got %v", err)
	}
}

func TestSharedCatalogService_MetadataMissingReturnsErrCatalogMissing(t *testing.T) {
	svc := catalog.NewSharedCatalogService(nil)
	_, _, err := svc.LookupMetadata(context.Background(), "unknown:1", "anime")
	if err != contracts.ErrCatalogMissing {
		t.Errorf("expected ErrCatalogMissing, got %v", err)
	}
}

func TestSharedCatalogService_MALScopesAnimeAndMangaIndependently(t *testing.T) {
	for _, order := range []string{"anime_then_manga", "manga_then_anime"} {
		t.Run(order, func(t *testing.T) {
			var queries []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatalf("decode graphql request: %v", err)
				}
				mediaType, _ := req.Variables["type"].(string)
				queries = append(queries, mediaType)
				w.Header().Set("Content-Type", "application/json")
				if mediaType == "MANGA" {
					_, _ = w.Write([]byte(`{"data":{"Media":{"id":30013,"idMal":13,"type":"MANGA","format":"MANGA","title":{"romaji":"One Piece Manga"}}}}`))
					return
				}
				if mediaType == "ANIME" {
					_, _ = w.Write([]byte(`{"data":{"Media":{"id":21,"idMal":13,"type":"ANIME","format":"TV","title":{"romaji":"One Piece Anime"}}}}`))
					return
				}
				t.Fatalf("missing MediaType variable in query %q (vars=%v)", req.Query, req.Variables)
			}))
			defer srv.Close()

			svc := catalog.NewSharedCatalogServiceWithClient(nil, srv.Client(), goanilist.WithBaseURL(srv.URL))

			if _, err := svc.LookupRecord(context.Background(), "mal:13", ""); !errors.Is(err, contracts.ErrCatalogMissing) {
				t.Fatalf("expected untyped mal LookupRecord to fail with ambiguity error wrapping ErrCatalogMissing, got %v", err)
			}
			if _, err := svc.ResolveCrossIdentity(context.Background(), "mal:13", "anilist"); !errors.Is(err, contracts.ErrCatalogMissing) {
				t.Fatalf("expected untyped ResolveCrossIdentity(mal:13) to fail with ErrCatalogMissing, got %v", err)
			}

			firstType, secondType := "anime", "manga"
			if order == "manga_then_anime" {
				firstType, secondType = "manga", "anime"
			}

			rec1, err := svc.LookupRecord(context.Background(), "mal:13", firstType)
			if err != nil {
				t.Fatalf("first lookup (%s): %v", firstType, err)
			}
			rec2, err := svc.LookupRecord(context.Background(), "mal:13", secondType)
			if err != nil {
				t.Fatalf("second lookup (%s): %v", secondType, err)
			}

			if firstType == "anime" {
				if rec1.AniListID != 21 || rec1.MediaType != "anime" || !strings.Contains(rec1.Title, "Anime") {
					t.Fatalf("unexpected anime record: %+v", rec1)
				}
				if rec2.AniListID != 30013 || rec2.MediaType != "manga" || !strings.Contains(rec2.Title, "Manga") {
					t.Fatalf("unexpected manga record: %+v", rec2)
				}
			} else {
				if rec1.AniListID != 30013 || rec1.MediaType != "manga" || !strings.Contains(rec1.Title, "Manga") {
					t.Fatalf("unexpected manga record: %+v", rec1)
				}
				if rec2.AniListID != 21 || rec2.MediaType != "anime" || !strings.Contains(rec2.Title, "Anime") {
					t.Fatalf("unexpected anime record: %+v", rec2)
				}
			}

			aniID, err := svc.ResolveCrossIdentityScoped(context.Background(), "mal:13", "manga", "anilist")
			if err != nil || aniID != "30013" {
				t.Fatalf("ResolveCrossIdentityScoped(manga) = %q, %v; want 30013", aniID, err)
			}
			aniIDAnime, err := svc.ResolveCrossIdentityScoped(context.Background(), "mal:13", "anime", "anilist")
			if err != nil || aniIDAnime != "21" {
				t.Fatalf("ResolveCrossIdentityScoped(anime) = %q, %v; want 21", aniIDAnime, err)
			}
		})
	}
}

func TestSharedCatalogService_RejectsMismatchedRemoteMediaType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Intentionally return ANIME even though caller asked for manga
		_, _ = w.Write([]byte(`{"data":{"Media":{"id":21,"idMal":21,"type":"ANIME","format":"TV","title":{"romaji":"Wrong Type"}}}}`))
	}))
	defer srv.Close()

	svc := catalog.NewSharedCatalogServiceWithClient(nil, srv.Client(), goanilist.WithBaseURL(srv.URL))
	if _, err := svc.LookupRecord(context.Background(), "mal:21", "manga"); !errors.Is(err, contracts.ErrCatalogMissing) {
		t.Fatalf("expected type mismatch error wrapping ErrCatalogMissing, got %v", err)
	}
}
