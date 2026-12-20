package silo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	silosdk "github.com/dango-service/go-silo"
)

const listsAvailable = `{"membership_supported":false,"revision":"r1","state":"available","allowed":true}`

func watchlistBinding(base string) contracts.ConnectionBinding {
	return contracts.ConnectionBinding{ServerURL: base, Token: "sa_fixture", UserID: "u", ConnectionID: "c", ProfileID: "p"}
}

func TestSiloWatchlistReadsBothListsAndResumesAcrossConnections(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer sa_fixture" || r.Header.Get("X-Profile-Id") != "p" {
			t.Error("read lost profile or tried to mutate source")
		}
		mu.Lock()
		requests = append(requests, r.URL.Path+"?"+r.URL.Query().Get("cursor"))
		mu.Unlock()
		switch r.URL.Path {
		case "/prefix/api/v2/user/libraries":
			fmt.Fprint(w, `{"items":[{"id":"video","name":"Anime","type":"series"}]}`)
		case "/prefix/api/v2/capabilities/personal-lists":
			fmt.Fprint(w, listsAvailable)
		case "/prefix/api/v2/watchlist":
			if r.URL.Query().Get("limit") != "2" {
				t.Error("limit not retained")
			}
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprint(w, `{"items":[{"content_id":"series-1","type":"series","title":"La serie","tmdb_id":"00123","tvdb_id":"100","imdb_id":"tt0111161","status":"matched","added_at":"1990-01-01T00:00:00Z","user_state":{"in_watchlist":true,"played":false,"watched_count":2}}],"page":{"has_more":true,"next_cursor":"available/next+?"}}`)
			} else if r.URL.Query().Get("cursor") == "available/next+?" {
				fmt.Fprint(w, `{"items":[{"content_id":"unmatched","type":"movie","title":"Unmatched title","status":"unmatched"}],"page":{"has_more":false}}`)
			} else {
				t.Error("native available cursor changed")
				w.WriteHeader(400)
			}
		case "/prefix/api/v2/watchlist/titles":
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprint(w, `{"items":[{"media_type":"movie","tmdb_id":123,"title":"External movie","added_at":"2020-01-02T03:04:05.123456789+02:00","status":"active"}],"page":{"has_more":true,"next_cursor":"external/next+?"}}`)
			} else if r.URL.Query().Get("cursor") == "external/next+?" {
				fmt.Fprint(w, `{"items":[{"media_type":"series","tmdb_id":123,"title":"External series","added_at":"2020-01-02T03:04:05Z","status":"needs_review"},{"media_type":"movie","tmdb_id":124,"title":"Removed","added_at":"2020-01-02T03:04:05Z","status":"removed"}],"page":{"has_more":false}}`)
			} else {
				t.Error("available cursor leaked into external list")
				w.WriteHeader(400)
			}
		default:
			t.Error("unexpected source request", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	binding := watchlistBinding(srv.URL + "/prefix")
	open := func(binding contracts.ConnectionBinding) contracts.WatchlistReader {
		t.Helper()
		conn, err := NewModule(srv.Client()).OpenConnection(context.Background(), binding)
		if err != nil {
			t.Fatal(err)
		}
		reader, ok := conn.(contracts.WatchlistReader)
		if !ok || !conn.Descriptor().Capabilities.SupportsWatchlist {
			t.Fatal("reader capability not implemented")
		}
		return reader
	}
	reader := open(binding)
	first, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 2})
	if err != nil || !first.HasMore || len(first.Entries) != 1 {
		t.Fatal(first, err)
	}
	available := first.Entries[0]
	if available.MediaType != contracts.MediaTypeShow || available.State != contracts.WatchlistActive || available.CatalogScope != contracts.WatchlistCatalogAvailable || !available.HasPlayback || available.AddedAt != nil || len(available.LibraryIDs) != 0 {
		t.Fatalf("native evidence was fabricated or lost: %+v", available)
	}
	if available.ProviderIDs[1].ID != "123" {
		t.Fatal("numeric identity not normalized", available.ProviderIDs)
	}
	// Reopening the same source, even with different playback scopes, must
	// retain the personal-list continuation and its own native sublist cursor.
	binding.Scopes = []string{"video"}
	reader = open(binding)
	second, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 2, Cursor: first.NextCursor})
	if err != nil || !second.HasMore || second.Entries[0].State != contracts.WatchlistNeedsReview {
		t.Fatal(second, err)
	}
	third, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 2, Cursor: second.NextCursor})
	if err != nil || !third.HasMore || len(third.Entries) != 1 {
		t.Fatal(third, err)
	}
	external := third.Entries[0]
	if external.SourceItemID != "" || external.MediaType != contracts.MediaTypeMovie || external.CatalogScope != contracts.WatchlistCatalogExternal || len(external.LibraryIDs) > 0 || external.AddedAt == nil || external.AddedAt.Format(time.RFC3339Nano) != "2020-01-02T01:04:05.123456789Z" {
		t.Fatal("external title lost namespace/date", external)
	}
	last, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 2, Cursor: third.NextCursor})
	if err != nil || last.HasMore || last.NextCursor != "" || len(last.Entries) != 2 {
		t.Fatal(last, err)
	}
	if last.Entries[0].State != contracts.WatchlistNeedsReview || last.Entries[1].State != contracts.WatchlistRemoved || last.Entries[0].SourceEntryID == external.SourceEntryID {
		t.Fatal("membership state or movie/series namespace collapsed", last)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 9 {
		t.Fatal("unbounded or unexpected detail reads", requests)
	}
}

func TestSiloWatchlistEmptyOrFilteredAvailableListStillReachesExternal(t *testing.T) {
	for _, available := range []string{`[]`, `[{"content_id":"episode","type":"episode","title":"Not a series"},{"content_id":"removed","type":"movie","title":"Absent","user_state":{"in_watchlist":false}}]`} {
		t.Run(available, func(t *testing.T) {
			var libraryReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/user/libraries":
					libraryReads.Add(1)
					w.WriteHeader(403)
				case "/api/v2/capabilities/personal-lists":
					fmt.Fprint(w, listsAvailable)
				case "/api/v2/watchlist":
					fmt.Fprintf(w, `{"items":%s}`, available)
				case "/api/v2/watchlist/titles":
					fmt.Fprint(w, `{"items":[{"media_type":"series","tmdb_id":50,"title":"Not in a library","status":"future_state","added_at":"2020-01-01T00:00:00Z"}]}`)
				default:
					t.Error("unexpected playback/detail read")
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			conn, err := NewModule(srv.Client()).OpenConnection(context.Background(), watchlistBinding(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			reader := conn.(contracts.WatchlistReader)
			first, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 2})
			if err != nil || len(first.Entries) != 0 || !first.HasMore || first.IncompleteCoverage {
				t.Fatal(first, err)
			}
			last, err := reader.ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 2, Cursor: first.NextCursor})
			if err != nil || last.HasMore || len(last.Entries) != 1 || last.Entries[0].State != contracts.WatchlistActive || libraryReads.Load() != 0 {
				t.Fatal(last, err, libraryReads.Load())
			}
		})
	}
}

func TestSiloWatchlistRejectsForeignOrInvalidCursorsBeforeHTTP(t *testing.T) {
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if strings.HasSuffix(r.URL.Path, "personal-lists") {
			fmt.Fprint(w, listsAvailable)
		} else {
			fmt.Fprint(w, `{"items":[]}`)
		}
	}))
	defer srv.Close()
	binding := watchlistBinding(srv.URL)
	conn, _ := NewModule(srv.Client()).OpenConnection(context.Background(), binding)
	page, err := conn.(contracts.WatchlistReader).ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, dimension := range []string{"user", "connection", "profile", "server"} {
		t.Run(dimension, func(t *testing.T) {
			other := binding
			switch dimension {
			case "user":
				other.UserID = "other"
			case "connection":
				other.ConnectionID = "other"
			case "profile":
				other.ProfileID = "other"
			case "server":
				other.ServerURL += "/other"
			}
			c, err := NewModule(srv.Client()).OpenConnection(context.Background(), other)
			if err != nil {
				t.Fatal(err)
			}
			before := reads.Load()
			if _, err := c.(contracts.WatchlistReader).ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1, Cursor: page.NextCursor}); err == nil || reads.Load() != before {
				t.Fatal("foreign source cursor reached native API", err)
			}
		})
	}
	var decoded personalListCursor
	raw, _ := base64.RawURLEncoding.DecodeString(page.NextCursor)
	_ = json.Unmarshal(raw, &decoded)
	decoded.List = "arbitrary-endpoint"
	bad, _ := json.Marshal(decoded)
	for _, cursor := range []string{"bad", strings.Repeat("x", maxWatchlistCursorBytes+1), base64.RawURLEncoding.EncodeToString(bad)} {
		before := reads.Load()
		if _, err := conn.(contracts.WatchlistReader).ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1, Cursor: cursor}); err == nil || reads.Load() != before {
			t.Fatal("invalid cursor reached API", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := reads.Load()
	if _, err := conn.(contracts.WatchlistReader).ReadWatchlist(ctx, contracts.WatchlistRequest{Limit: 1}); !errors.Is(err, context.Canceled) || reads.Load() != before {
		t.Fatal("cancelled read reached source", err)
	}
}

func TestSiloWatchlistErrorsNeverPretendEmptyComplete(t *testing.T) {
	for _, mode := range []string{"cap_unsupported", "cap_forbidden", "cap_404", "cap_invalid", "list_403", "list_503", "list_429", "envelope", "stalled", "bad_identity", "bad_position"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "personal-lists") {
					switch mode {
					case "cap_unsupported":
						fmt.Fprint(w, `{"membership_supported":false,"revision":"r","state":"unsupported","allowed":true}`)
					case "cap_forbidden":
						fmt.Fprint(w, `{"membership_supported":true,"revision":"r","state":"available","allowed":false}`)
					case "cap_404":
						w.WriteHeader(404)
					case "cap_invalid":
						fmt.Fprint(w, `{}`)
					default:
						fmt.Fprint(w, listsAvailable)
					}
					return
				}
				switch mode {
				case "list_403":
					w.WriteHeader(403)
				case "list_503":
					w.WriteHeader(503)
				case "list_429":
					w.Header().Set("Retry-After", "4")
					w.WriteHeader(429)
				case "envelope":
					fmt.Fprint(w, `{}`)
				case "stalled":
					fmt.Fprint(w, `{"items":[],"page":{"has_more":true}}`)
				case "bad_identity":
					fmt.Fprint(w, `{"items":[{"content_id":"i","type":"series","title":"Bad","status":"matched","tmdb_id":"not-numeric"}]}`)
				case "bad_position":
					fmt.Fprint(w, `{"items":[{"content_id":"i","type":"movie","title":"Bad","position_seconds":-1}]}`)
				default:
					t.Error("list read after failed capability")
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()
			conn, err := NewModule(srv.Client()).OpenConnection(context.Background(), watchlistBinding(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			page, err := conn.(contracts.WatchlistReader).ReadWatchlist(context.Background(), contracts.WatchlistRequest{Limit: 1})
			if err == nil {
				t.Fatal("error became an empty completed list", page)
			}
			switch mode {
			case "cap_unsupported", "cap_404":
				if !errors.Is(err, contracts.ErrNotSupported) {
					t.Fatal(err)
				}
			case "cap_forbidden", "list_403":
				if !errors.Is(err, contracts.ErrPermanentConfig) {
					t.Fatal(err)
				}
			case "list_429":
				var quota *contracts.RateLimitError
				if !errors.Is(err, contracts.ErrRateLimited) || !errors.As(err, &quota) || quota.Delay != 4*time.Second {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestSiloWatchlistNormalizationNeverInfersAnimeOrWatchDates(t *testing.T) {
	started := 12.0
	entry, include, err := normalizeAvailableWatchlist(silosdk.WatchlistItem{Item: silosdk.Item{ID: "m", Type: "movie", Title: "Anime in Spanish", TMDB: "50", Genres: []string{"Animation"}}, MetadataStatus: "matched", CatalogAddedAt: "1990-01-01T00:00:00Z", PositionSeconds: &started})
	if err != nil || !include || entry.MediaType != contracts.MediaTypeMovie || entry.AddedAt != nil || !entry.HasPlayback || len(entry.LibraryIDs) > 0 {
		t.Fatal(entry, include, err)
	}
}
