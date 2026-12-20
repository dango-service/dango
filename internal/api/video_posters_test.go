package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
)

func TestShowPosterFallsBackByExactCatalogIdentity(t *testing.T) {
	s, db, _, _ := setupTestServer(t)
	defer db.Close()
	want := testPosterJPEG(t)
	const artwork = "https://artworks.thetvdb.com/banners/v4/series/42/posters/good.jpg"
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		status, mime := 200, "text/html"
		var body []byte
		switch r.URL.String() {
		case "https://plex.example.test/poster":
			status = 404
		case "https://api.tvmaze.com/lookup/shows?thetvdb=42":
			mime = "application/json"
			body = []byte(`{"externals":{"thetvdb":43},"image":{"medium":"https://static.tvmaze.com/uploads/images/wrong.jpg"}}`)
		case "https://thetvdb.com/dereferrer/series/42":
			body = []byte("https://artworks.thetvdb.com/banners/v4/series/43/posters/unrelated.jpg\n" + artwork)
		case artwork:
			mime, body = "image/jpeg", want
		default:
			t.Fatalf("unexpected poster request %s", r.URL)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
	})}
	got, mime, provider, err := s.resolvePosterImage(context.Background(), client, []posterSource{{Provider: "Plex", URL: "https://plex.example.test/poster"}}, posterIDs{TVDB: "42"}, []string{"Same title"}, "show", "")
	if err != nil || provider != "TheTVDB" || mime != "image/jpeg" || !bytes.Equal(got, want) {
		t.Fatalf("poster = %s, %s, %d bytes, %v", provider, mime, len(got), err)
	}
}
