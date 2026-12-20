package plex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type watchlistRoundTripFunc func(*http.Request) (*http.Response, error)

func (f watchlistRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestServiceGetWatchlistPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/library/sections/watchlist/all" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		for _, key := range []string{"includeGuids", "includeCollections", "includeExternalMedia"} {
			if r.URL.Query().Get(key) != "1" {
				t.Errorf("query %s = %q, want 1", key, r.URL.Query().Get(key))
			}
		}
		if r.Header.Get("X-Plex-Token") != "fixture-account-token" || r.Header.Get("X-Plex-Client-Identifier") != "watchlist-fixture" || r.Header.Get("Accept") != "application/json" {
			t.Error("missing account authorization or client headers")
		}
		if r.Header.Get("X-Plex-Container-Size") != "1" {
			t.Errorf("page size = %q, want 1", r.Header.Get("X-Plex-Container-Size"))
		}
		start := r.Header.Get("X-Plex-Container-Start")
		w.Header().Set("Content-Type", "application/json")
		switch start {
		case "0":
			_, _ = io.WriteString(w, `{"MediaContainer":{"size":1,"totalSize":2,"Metadata":[{"ratingKey":"cloud-show","guid":"plex://show/cloud-show","type":"show","title":"Fixture anime","year":2026,"Guid":[{"id":"tvdb://123"},{"id":"tmdb://456"},{"id":"imdb://tt1234567"}]}]}}`)
		case "1":
			_, _ = io.WriteString(w, `{"MediaContainer":{"size":1,"totalSize":2,"Metadata":[{"ratingKey":"cloud-movie","guid":"plex://movie/cloud-movie","type":"movie","title":"Fixture movie"}]}}`)
		default:
			t.Errorf("unexpected start = %q", start)
			http.Error(w, "invalid page", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: watchlistRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "discover.provider.plex.tv" {
			t.Errorf("watchlist used an unexpected endpoint: %s", req.URL)
		}
		if strings.Contains(req.URL.String(), "fixture-account-token") {
			t.Error("account token leaked into the URL")
		}
		forward := req.Clone(req.Context())
		forward.URL.Scheme, forward.URL.Host = "http", strings.TrimPrefix(server.URL, "http://")
		return server.Client().Transport.RoundTrip(forward)
	})}
	service := NewService("watchlist-fixture")
	first, err := service.GetWatchlist(context.Background(), client, " fixture-account-token ", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Total != 2 || first.Size != 1 || len(first.Items) != 1 || first.Items[0].TVDB() != "123" || first.Items[0].TMDB() != "456" || first.Items[0].IMDb() != "tt1234567" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second, err := service.GetWatchlist(context.Background(), client, "fixture-account-token", first.Size, 1)
	if err != nil {
		t.Fatal(err)
	}
	if second.Total != 2 || second.Size != 1 || len(second.Items) != 1 || second.Items[0].Type != "movie" || len(second.Items[0].Guids) != 0 {
		t.Fatalf("unexpected second page: %+v", second)
	}
}

func TestServiceGetWatchlistResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantErr string
		status              int
	}{
		{name: "empty watchlist", status: http.StatusOK, body: `{"MediaContainer":{"size":0,"totalSize":0}}`},
		{name: "omitted page size", status: http.StatusOK, body: `{"MediaContainer":{"Metadata":[{"type":"show","title":"Unmapped fixture"}]}}`},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"error":"fixture-account-token"}`, wantErr: "HTTP 401"},
		{name: "server error", status: http.StatusServiceUnavailable, body: `fixture-account-token`, wantErr: "HTTP 503"},
		{name: "invalid JSON", status: http.StatusOK, body: `{`, wantErr: "decode watchlist"},
		{name: "missing container", status: http.StatusOK, body: `{}`, wantErr: "omitted MediaContainer"},
		{name: "invalid pagination", status: http.StatusOK, body: `{"MediaContainer":{"totalSize":-1}}`, wantErr: "invalid pagination"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := false
			client := &http.Client{Transport: watchlistRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Body: &watchlistTestBody{Reader: strings.NewReader(tc.body), closed: &closed}, Header: make(http.Header)}, nil
			})}
			page, err := NewService("fixture").GetWatchlist(context.Background(), client, "fixture-account-token", 0, 25)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), "fixture-account-token") {
					t.Fatalf("token leaked in error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if page.Size != len(page.Items) {
				t.Fatalf("page size = %d, items = %d", page.Size, len(page.Items))
			}
			if !closed {
				t.Error("response body was not closed")
			}
		})
	}
}

type watchlistTestBody struct {
	io.Reader
	closed *bool
}

func (b *watchlistTestBody) Close() error {
	*b.closed = true
	return nil
}

func TestServiceGetWatchlistRejectsInvalidInput(t *testing.T) {
	client := &http.Client{Transport: watchlistRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatal("invalid input reached the transport")
		return nil, errors.New("unexpected request")
	})}
	for _, tc := range []struct {
		token        string
		start, limit int
	}{{token: " ", limit: 25}, {token: "fixture", start: -1, limit: 25}, {token: "fixture", limit: 0}} {
		if _, err := NewService("fixture").GetWatchlist(context.Background(), client, tc.token, tc.start, tc.limit); err == nil {
			t.Fatal("invalid watchlist input was accepted")
		}
	}
}

func TestServiceGetWatchlistPaginationHeader(t *testing.T) {
	client := &http.Client{Transport: watchlistRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("X-Plex-Container-Total-Size", "10")
		return &http.Response{StatusCode: http.StatusOK, Header: header,
			Body: io.NopCloser(strings.NewReader(`{"MediaContainer":{"Metadata":[{"type":"show","title":"Fixture"}]}}`))}, nil
	})}
	page, err := NewService("fixture").GetWatchlist(context.Background(), client, "fixture", 0, 25)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 10 || page.Size != 1 {
		t.Fatalf("pagination = total %d size %d, want total 10 size 1", page.Total, page.Size)
	}
}

func TestServiceGetWatchlistHonorsContextAndBodyLimit(t *testing.T) {
	t.Run("context canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := &http.Client{Transport: watchlistRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Context() != ctx {
				t.Error("request did not preserve its context")
			}
			return nil, req.Context().Err()
		})}
		_, err := NewService("fixture").GetWatchlist(ctx, client, "fixture", 0, 25)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
	t.Run("bounded response", func(t *testing.T) {
		body := fmt.Sprintf(`{"MediaContainer":{"size":1,"Metadata":[{"title":%s}]}}`, strconv.Quote(strings.Repeat("x", 8<<20)))
		client := &http.Client{Transport: watchlistRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}
		if _, err := NewService("fixture").GetWatchlist(context.Background(), client, "fixture", 0, 25); err == nil || !strings.Contains(err.Error(), "decode watchlist") {
			t.Fatalf("error = %v, want bounded decode failure", err)
		}
	})
}
