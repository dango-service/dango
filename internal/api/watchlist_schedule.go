package api

import (
	"context"
	"fmt"
	"sync"

	"github.com/dango-service/dango/internal/model"
)

// A watchlist has its own polling fallback even when playback uses webhooks only.
func (s *Server) launchScheduledWatchlist(ctx context.Context, user *model.User, running *sync.Map) {
	if s.isPaused.Load() {
		return
	}
	key := user.ID + ":watchlist"
	if _, loaded := running.LoadOrStore(key, true); loaded {
		return
	}
	copy := *user
	s.backgroundTasksWG.Add(1)
	go func() {
		defer s.backgroundTasksWG.Done()
		defer running.Delete(key)
		result, err := s.syncRegisteredWatchlists(ctx, &copy, "", "")
		if err != nil {
			s.Log("WARN", "SCAN", fmt.Sprintf("scheduled watchlist sync for %q failed: %v", copy.Username, err))
			return
		}
		if result.Created > 0 || result.Queued > 0 || result.Reviews > 0 {
			s.Log("DEBUG", "SCAN", fmt.Sprintf("scheduled watchlist sync for %q: %d local entries, %d tracker updates, %d reviews", copy.Username, result.Created, result.Queued, result.Reviews))
		}
	}()
}
