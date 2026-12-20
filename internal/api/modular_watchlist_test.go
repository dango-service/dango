package api

import (
	"context"
	"errors"
	"testing"

	"github.com/dango-service/dango/internal/providers/contracts"
)

type futureWatchlistModule struct {
	read func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error)
}

func (*futureWatchlistModule) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "future-list", Role: contracts.RoleLibrary, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeShow}, SupportsWatchlist: true}}
}
func (m *futureWatchlistModule) OpenConnection(context.Context, contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *futureWatchlistModule) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (*futureWatchlistModule) ReadObservations(context.Context, contracts.ScanRequest) (contracts.ObservationPage, error) {
	return contracts.ObservationPage{}, errors.New("watchlist must not read playback")
}
func (m *futureWatchlistModule) ReadWatchlist(ctx context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
	return m.read(ctx, req)
}

func TestModularWatchlistCoordinatorAcceptsIndependentReader(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	plexWatchlistFixture(t, s, user)
	reads := 0
	mod := &futureWatchlistModule{read: func(ctx context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		reads++
		entry := contracts.WatchlistEntry{SourceEntryID: "native-intention", MediaType: contracts.MediaTypeShow, Title: "Neutral title", ProviderIDs: []contracts.WatchlistIdentifier{{Provider: "tvdb", ID: "100"}}}
		if reads%2 == 1 {
			if req.Cursor != "" {
				t.Error("unexpected initial cursor")
			}
			return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{entry}, HasMore: true, NextCursor: "opaque-native"}, nil
		}
		if req.Cursor != "opaque-native" {
			t.Error("cursor was parsed or rewritten")
		}
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{entry}}, nil
	}}
	reg := s.ProviderRegistry()
	if err := reg.RegisterLibrary(mod); err != nil {
		t.Fatal(err)
	}
	registered, ok := reg.GetLibrary("future-list")
	if !ok {
		t.Fatal("fake provider missing")
	}
	conn, err := registered.OpenConnection(context.Background(), contracts.ConnectionBinding{UserID: user.ID})
	if err != nil {
		t.Fatal(err)
	}
	reader, ok := conn.(contracts.WatchlistReader)
	if !ok {
		t.Fatal("fake public capability missing")
	}
	result, err := s.syncWatchlistReader(context.Background(), user, reader, "future-watchlist")
	if err != nil || result.Checked != 1 || result.Queued != 3 || reads != 2 {
		t.Fatal(result, err, reads)
	}
	items, err := db.GetOutboxEvents(context.Background(), user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.MediaType != "plan_anime" || item.EpisodeNumber != 0 {
			t.Fatal("planning became playback", item)
		}
		obs, err := db.GetPlaybackObservation(context.Background(), item.ID)
		if err != nil || obs != nil {
			t.Fatal("planning created a watch observation", obs, err)
		}
	}
	repeat, err := s.syncWatchlistReader(context.Background(), user, reader, "future-watchlist")
	if err != nil || repeat.Queued != 0 {
		t.Fatal("repeat enqueued another intention", repeat, err)
	}
}

func TestModularWatchlistDoesNotCertifyIncompleteOrRepeatingPages(t *testing.T) {
	for _, kind := range []string{"incomplete", "cursor", "entry"} {
		t.Run(kind, func(t *testing.T) {
			s, db, user, _ := setupTestServer(t)
			defer db.Close()
			reader := &futureWatchlistModule{read: func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
				return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{{SourceEntryID: "same", Title: "Unknown", MediaType: contracts.MediaTypeShow}}, HasMore: true, NextCursor: "same", IncompleteCoverage: kind == "incomplete"}, nil
			}}
			if kind == "entry" {
				n := 0
				reader.read = func(context.Context, contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
					n++
					return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{{SourceEntryID: "same", Title: "Unknown", MediaType: contracts.MediaTypeShow}}, HasMore: true, NextCursor: string(rune('a' + n))}, nil
				}
			}
			if _, err := s.syncWatchlistReader(context.Background(), user, reader, "future-watchlist"); err == nil {
				t.Fatal("bad coverage was announced complete")
			}
		})
	}
}

func TestModularWatchlistCrossesEmptyPagesAndSkipsNonActiveEntries(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	plexWatchlistFixture(t, s, user)
	reads := 0
	reader := &futureWatchlistModule{read: func(_ context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
		reads++
		if reads == 1 {
			return contracts.WatchlistPage{HasMore: true, NextCursor: "external-boundary", SkippedEntries: 2}, nil
		}
		if req.Cursor != "external-boundary" {
			t.Error("empty available list lost the external continuation")
		}
		return contracts.WatchlistPage{Entries: []contracts.WatchlistEntry{
			{SourceEntryID: "active", Title: "Active", MediaType: contracts.MediaTypeShow, ProviderIDs: []contracts.WatchlistIdentifier{{Provider: "tvdb", ID: "100"}}, State: contracts.WatchlistActive},
			{SourceEntryID: "review", Title: "Review", MediaType: contracts.MediaTypeShow, ProviderIDs: []contracts.WatchlistIdentifier{{Provider: "tvdb", ID: "101"}}, State: contracts.WatchlistNeedsReview},
			{SourceEntryID: "removed", Title: "Removed", MediaType: contracts.MediaTypeShow, ProviderIDs: []contracts.WatchlistIdentifier{{Provider: "tvdb", ID: "101"}}, State: contracts.WatchlistRemoved},
		}}, nil
	}}
	result, err := s.syncWatchlistReader(context.Background(), user, reader, "future-watchlist")
	if err != nil || reads != 2 || result.Checked != 5 || result.Skipped != 4 || result.Queued != 3 {
		t.Fatal(result, err, reads)
	}
	items, err := db.GetOutboxEvents(context.Background(), user.ID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.MediaItemID != "anilist:200" {
			t.Fatal("non-active source state was planned", item)
		}
	}
}
