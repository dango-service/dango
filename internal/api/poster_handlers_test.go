package api

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

type roundTripperFunc func(r *http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testPosterJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 20, 30))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPlexThumbURL(t *testing.T) {
	got, err := plexThumbURL("http://plex.example.test:32400/", "/library/metadata/830/thumb?width=300", "plex-token")
	if err != nil {
		t.Fatalf("plexThumbURL returned error: %v", err)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse resolved URL: %v", err)
	}
	if parsed.Scheme != "http" || parsed.Host != "plex.example.test:32400" || parsed.Path != "/library/metadata/830/thumb" {
		t.Errorf("unexpected resolved Plex URL: %s", got)
	}
	if parsed.Query().Get("width") != "300" || parsed.Query().Get("X-Plex-Token") != "plex-token" {
		t.Errorf("resolved URL did not preserve thumb query and append token: %s", got)
	}

	for _, invalidBase := range []string{"", "plex.example.test:32400", "ftp://plex.example.test"} {
		if _, err := plexThumbURL(invalidBase, "/library/metadata/830/thumb", "token"); err == nil {
			t.Errorf("expected invalid base URL %q to be rejected", invalidBase)
		}
	}
	for _, raw := range []string{"/library/metadata/830/thumb", "plex.example.test/thumb", "ftp://plex.example.test/poster"} {
		if isAbsoluteHTTPURL(raw) {
			t.Errorf("expected %q not to be treated as an absolute HTTP poster URL", raw)
		}
	}
	if !isAbsoluteHTTPURL("https://cdn.example.test/poster.jpg") {
		t.Fatal("expected HTTPS poster URL to be accepted")
	}
}

func TestPosterProxyAndCaching(t *testing.T) {
	server, db, adminUser, sessionToken := setupTestServer(t)
	defer db.Close()

	// Ensure clean temp data directory
	tempDataDir := t.TempDir()
	server.cfg.DataDir = tempDataDir
	cacheDir := filepath.Join(tempDataDir, "cache", "posters")
	_ = os.MkdirAll(cacheDir, 0755)

	fakeImageData := testPosterJPEG(t)
	remoteRequests := 0

	// Set up mock HTTP client with roundTripper (zero real-network calls)
	mockClient := &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			remoteRequests++
			if r.URL.Host == "graphql.anilist.co" {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(`{"data":{"Media":{"id":154587,"coverImage":{"extraLarge":"https://cdn.example.test/cover.jpg"}}}}`))}, nil
			}
			if r.URL.Host == "cdn.example.test" || r.URL.Host == "example.com" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:       io.NopCloser(bytes.NewReader(fakeImageData)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader([]byte("not found"))),
			}, nil
		}),
	}
	server.SetHTTPClient(mockClient)

	// 1. Initial proxy request downloads and caches
	t.Run("GET /api/v1/poster/anilist/154587 downloads and caches", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/poster/anilist/154587", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", rr.Code, rr.Body.String())
		}
		if rr.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("expected Content-Type image/jpeg, got %s", rr.Header().Get("Content-Type"))
		}
		if !bytes.Equal(rr.Body.Bytes(), fakeImageData) {
			t.Fatalf("expected binary data match, got %s", rr.Body.String())
		}

		cached, contentType, err := server.CatalogCache().GetPosterImage(context.Background(), "anilist_cover_154587.jpg")
		if err != nil || contentType != "image/jpeg" || !bytes.Equal(cached, fakeImageData) {
			t.Fatalf("expected poster persisted in catalog_cache.db: mime=%q error=%v", contentType, err)
		}
	})

	// 2. Subsequent request serves directly from SQLite without contacting AniList.
	t.Run("GET /api/v1/poster/anilist/154587 serves from database cache", func(t *testing.T) {
		// The second request must use the valid cached cover.
		before := remoteRequests

		req := httptest.NewRequest(http.MethodGet, "/api/v1/poster/anilist/154587", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", rr.Code)
		}
		if rr.Header().Get("Cache-Control") != "private, max-age=86400" {
			t.Fatalf("expected Cache-Control private, max-age=86400, got %s", rr.Header().Get("Cache-Control"))
		}
		if !bytes.Equal(rr.Body.Bytes(), fakeImageData) {
			t.Fatalf("expected cached disk data match, got %s", rr.Body.String())
		}
		if remoteRequests != before { t.Fatalf("cached poster caused %d remote requests", remoteRequests-before) }
	})

	// 3. Fallback SVG for unknown tracker / missing image
	t.Run("GET /api/v1/poster/unknown/999 serves SVG placeholder", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/poster/unknown/999", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", rr.Code)
		}
		if rr.Header().Get("Content-Type") != "image/svg+xml" {
			t.Fatalf("expected image/svg+xml, got %s", rr.Header().Get("Content-Type"))
		}
		if !bytes.Contains(rr.Body.Bytes(), []byte("No Poster")) {
			t.Fatalf("expected SVG fallback content, got %s", rr.Body.String())
		}
	})

	// 4. Invalid path traversal blocked
	t.Run("GET /api/v1/poster with traversal returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/poster/anilist/..%2Fsecret", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request, got %d", rr.Code)
		}
	})

	// 5. Covers Proxy
	t.Run("GET /api/v1/covers/{hash}", func(t *testing.T) {
		// Non-existent cover serves SVG fallback
		req := httptest.NewRequest(http.MethodGet, "/api/v1/covers/nonexistent.webp", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/svg+xml" {
			t.Fatalf("expected SVG fallback, got %d (%s)", rr.Code, rr.Header().Get("Content-Type"))
		}

		// Existing cover serves file
		coverPath := filepath.Join(cacheDir, "sample-hash.webp")
		_ = os.WriteFile(coverPath, []byte("webp-data"), 0644)

		req = httptest.NewRequest(http.MethodGet, "/api/v1/covers/sample-hash.webp", nil)
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), []byte("webp-data")) {
			t.Fatalf("expected webp-data, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	// 6. Purge Cache: POST /api/v1/admin/cache/posters/purge
	t.Run("POST /api/v1/admin/cache/posters/purge", func(t *testing.T) {
		// As admin
		adminUser.Role = "admin"
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/cache/posters/purge", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", rr.Code, rr.Body.String())
		}
		cached, _, err := server.CatalogCache().GetPosterImage(context.Background(), "anilist_cover_154587.jpg")
		if err != nil || len(cached) != 0 { t.Fatalf("purge retained database poster: bytes=%d error=%v", len(cached), err) }

		// As member (forbidden)
		_, _ = db.SQLDB().Exec("UPDATE users SET role = 'member' WHERE id = ?", adminUser.ID)
		req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/cache/posters/purge", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden for member role, got %d", rr.Code)
		}
	})

	// 7. Media Poster Proxy: GET /api/v1/poster/media/{id}
	t.Run("GET /api/v1/poster/media/{id}", func(t *testing.T) {
		// Insert entry into library_entries
		entry := &model.LibraryEntry{
			ID:        "entry-poster-test",
			UserID:    adminUser.ID,
			MediaType: "anime",
			Title:     "Sousou no Frieren",
			PosterURL: "https://example.com/frieren.jpg",
		}
		_ = db.UpsertLibraryEntry(context.Background(), entry)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/poster/media/entry-poster-test", nil)
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", rr.Code, rr.Body.String())
		}
		if !bytes.Equal(rr.Body.Bytes(), fakeImageData) {
			t.Fatalf("expected valid media poster, got %s", rr.Body.String())
		}
	})
}

func TestCompressPosterConvertsLargePNGToJPEG(t *testing.T) {
	imageSource := image.NewRGBA(image.Rect(0, 0, 400, 600))
	seed := uint32(17)
	for y := 0; y < imageSource.Bounds().Dy(); y++ {
		for x := 0; x < imageSource.Bounds().Dx(); x++ {
			seed = seed*1664525 + 1013904223
			imageSource.Set(x, y, color.RGBA{R: uint8(seed >> 24), G: uint8(seed >> 16), B: uint8(seed >> 8), A: 255})
		}
	}
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, imageSource); err != nil {
		t.Fatal(err)
	}
	compressed, contentType := compressPoster(pngData.Bytes())
	if contentType != "image/jpeg" {
		t.Fatalf("expected compressed JPEG, got %q", contentType)
	}
	if len(compressed) >= pngData.Len() {
		t.Fatalf("expected compressed poster smaller than PNG: got %d bytes from %d", len(compressed), pngData.Len())
	}
}

func TestEvictExpiredPosterCacheRemovesImageAndSidecar(t *testing.T) {
	cacheDir := t.TempDir()
	stale := filepath.Join(cacheDir, "stale.jpg")
	active := filepath.Join(cacheDir, "active.jpg")
	for _, path := range []string{stale, stale + ".mime", active, active + ".mime"} {
		if err := os.WriteFile(path, []byte("poster-cache-data"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale+".mime", old, old); err != nil {
		t.Fatal(err)
	}
	if deleted := evictExpiredPosterCache(cacheDir, time.Now().Add(-24*time.Hour)); deleted != 1 {
		t.Fatalf("expected one stale poster to be removed, got %d", deleted)
	}
	for _, path := range []string{stale, stale + ".mime"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected stale cache file %s removed; stat error=%v", path, err)
		}
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("active poster was removed: %v", err)
	}
}
