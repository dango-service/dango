package simkl

import (
	"net/url"
	"time"
)

// SyncOption customizes a sync query.
type SyncOption func(url.Values)

// WithEpisodeWatchedAt includes per-episode history in all-items responses.
func WithEpisodeWatchedAt() SyncOption {
	return func(v url.Values) { v.Set("episode_watched_at", "yes") }
}

// WithAllEpisodes includes watched episode rows for completed and dropped items.
// "original" excludes episodes synthesized from a bulk completion.
func WithAllEpisodes(mode string) SyncOption {
	return func(v url.Values) { v.Set("include_all_episodes", mode) }
}

// WithDateFrom filters items modified since the specified timestamp.
func WithDateFrom(t time.Time) SyncOption {
	return func(v url.Values) {
		if !t.IsZero() {
			v.Set("date_from", t.UTC().Format(time.RFC3339))
		}
	}
}

// WithNextWatchInfo requests next-episode watch metadata in watchlists.
func WithNextWatchInfo(include bool) SyncOption {
	return func(v url.Values) {
		if include {
			v.Set("next_watch_info", "yes")
		}
	}
}
