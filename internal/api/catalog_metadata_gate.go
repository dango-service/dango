package api

import (
	"context"
	"errors"
	"sync"
	"time"
)

var errCatalogMetadataQueueFull = errors.New("catalog metadata queue is full")

// catalogMetadataGate applies one instance-wide request queue to catalog
// lookups, regardless of which user's API key initiated them. The counters
// include both queued and active requests, so HTTP callers cannot create an
// unbounded backlog while the upstream provider is being paced.
type catalogMetadataGate struct {
	mu            sync.Mutex
	active        chan struct{}
	maxTotal      int
	maxPerUser    int
	interval      time.Duration
	nextAllowedAt time.Time
	pendingTotal  int
	pendingByUser map[string]int
}

func newCatalogMetadataGate(maxTotal, maxPerUser int, interval time.Duration) *catalogMetadataGate {
	return &catalogMetadataGate{
		active:        make(chan struct{}, 1),
		maxTotal:      maxTotal,
		maxPerUser:    maxPerUser,
		interval:      interval,
		pendingByUser: make(map[string]int),
	}
}

// acquire reserves bounded queue capacity and waits for the global provider
// slot. Its release function must be called exactly once after the lookup.
func (g *catalogMetadataGate) acquire(ctx context.Context, userID string) (func(), error) {
	g.mu.Lock()
	if g.pendingTotal >= g.maxTotal || g.pendingByUser[userID] >= g.maxPerUser {
		g.mu.Unlock()
		return nil, errCatalogMetadataQueueFull
	}
	g.pendingTotal++
	g.pendingByUser[userID]++
	g.mu.Unlock()

	reserved := true
	decrementPending := func() {
		if !reserved {
			return
		}
		g.mu.Lock()
		g.pendingTotal--
		if g.pendingByUser[userID] <= 1 {
			delete(g.pendingByUser, userID)
		} else {
			g.pendingByUser[userID]--
		}
		g.mu.Unlock()
		reserved = false
	}

	select {
	case g.active <- struct{}{}:
	case <-ctx.Done():
		decrementPending()
		return nil, ctx.Err()
	}

	g.mu.Lock()
	wait := time.Until(g.nextAllowedAt)
	g.mu.Unlock()
	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			<-g.active
			decrementPending()
			return nil, ctx.Err()
		}
	}

	g.mu.Lock()
	g.nextAllowedAt = time.Now().Add(g.interval)
	g.mu.Unlock()
	reserved = false

	return func() {
		<-g.active
		g.mu.Lock()
		g.pendingTotal--
		if g.pendingByUser[userID] <= 1 {
			delete(g.pendingByUser, userID)
		} else {
			g.pendingByUser[userID]--
		}
		g.mu.Unlock()
	}, nil
}
