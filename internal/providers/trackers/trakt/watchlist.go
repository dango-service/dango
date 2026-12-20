package trakt

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	gotrakt "github.com/dango-service/go-trakt"
)

func (a *Account) watchlistContains(ctx context.Context, kind string, id int) (bool, error) {
	seen := map[int]bool{}
	for page := 1; page <= 100; page++ {
		entries, response, err := a.client.Sync.GetWatchlist(ctx, kind, gotrakt.WithSyncPage(page), gotrakt.WithSyncLimit(100))
		if err != nil {
			return false, err
		}
		fresh := 0
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			actual := 0
			if kind == "movies" && entry.Movie != nil {
				actual = entry.Movie.IDs.Trakt
			} else if kind == "shows" && entry.Show != nil {
				actual = entry.Show.IDs.Trakt
			}
			if actual == id {
				return true, nil
			}
			if actual > 0 && !seen[actual] {
				seen[actual] = true
				fresh++
			}
		}
		total := 0
		if response != nil && response.Response != nil {
			total, _ = strconv.Atoi(response.Header.Get("X-Pagination-Page-Count"))
		}
		if total > 0 && page >= total || total == 0 && len(entries) < 100 {
			return false, nil
		}
		if fresh == 0 {
			return false, errors.New("Trakt repeated a watchlist page")
		}
	}
	return false, errors.New("Trakt watchlist exceeded the page budget")
}

// Watchlist membership never changes history, progress, ratings or list order.
func (a *Account) executeWatchlist(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	id, err := strconv.Atoi(strings.TrimPrefix(req.TargetMediaID, "trakt:"))
	if err != nil || id <= 0 || !strings.HasPrefix(req.TargetMediaID, "trakt:") {
		return contracts.SyncResult{}, errors.New("Trakt planning requires a verified Trakt ID")
	}
	kind := "shows"
	input := &gotrakt.SyncItems{Shows: []*gotrakt.SyncShow{{IDs: gotrakt.IDs{Trakt: id}}}}
	switch req.MediaType {
	case "plan_movie":
		kind = "movies"
		input = &gotrakt.SyncItems{Movies: []*gotrakt.SyncMovie{{IDs: gotrakt.IDs{Trakt: id}}}}
	case "plan_anime", "plan_show":
	default:
		return contracts.SyncResult{}, contracts.ErrNotSupported
	}
	fail := func(err error) (contracts.SyncResult, error) {
		return bridge.SyncResultFromError(req.TargetMediaID, err)
	}
	// A watched title must not be reintroduced as a fresh planning intention.
	history, _, err := a.client.Sync.GetItemHistory(ctx, kind, strconv.Itoa(id), gotrakt.WithSyncLimit(1))
	if err != nil {
		return fail(err)
	}
	if len(history) > 0 {
		return fail(outbox.ErrSuperseded)
	}
	present, err := a.watchlistContains(ctx, kind, id)
	if err != nil {
		return fail(err)
	}
	snapshot, err := a.module.dispatcher.Database().GetUndoSnapshot(ctx, req.EventID)
	if err != nil {
		return fail(err)
	}
	if snapshot != nil && snapshot.TargetMediaID != req.TargetMediaID {
		return fail(errors.New("Trakt watchlist target contradicts its frozen snapshot"))
	}
	if present {
		if snapshot != nil && snapshot.After.Status == "PLANNING" {
			return fail(nil)
		}
		return fail(outbox.ErrSuperseded)
	}
	if err := a.module.dispatcher.Database().SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: req.EventID, TargetMediaID: req.TargetMediaID, Before: database.TrackerState{}, After: database.TrackerState{Exists: true, Status: "PLANNING"}}); err != nil {
		return fail(err)
	}
	result, _, err := a.client.Sync.AddWatchlist(ctx, input)
	if err != nil {
		return fail(err)
	}
	rejected := false
	if result != nil {
		for _, value := range result.NotFound {
			if value == nil {
				continue
			}
			if entries, ok := value.([]any); ok && len(entries) == 0 {
				continue
			}
			rejected = true
		}
	}
	if result == nil || rejected || result.Added[kind] != 1 {
		return fail(fmt.Errorf("Trakt did not confirm watchlist addition for %s:%d", kind, id))
	}
	present, err = a.watchlistContains(ctx, kind, id)
	if err != nil {
		return fail(err)
	}
	if !present {
		return fail(errors.New("Trakt watchlist addition was not visible on verification"))
	}
	return fail(nil)
}
