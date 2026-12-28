package historyutil

import (
	"fmt"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/outbox"
)

// AllCovered reports whether every requested episode (or the movie itself)
// is already marked as watched in state.
func AllCovered(state database.TrackerState, requested []database.TrackerEpisode, isMovie bool) bool {
	if isMovie {
		return state.EpisodeWatched
	}
	if len(requested) == 0 {
		return false
	}
	watched := make(map[database.TrackerEpisode]bool, len(state.Episodes))
	for _, ep := range state.Episodes {
		watched[ep] = true
	}
	for _, ep := range requested {
		if !watched[ep] {
			return false
		}
	}
	return true
}

// SupersedeConflict returns ErrSuperseded when a provider declines a write with
// HTTP 409 Conflict and the refreshed remote state already covers every requested item.
func SupersedeConflict(conflict bool, current database.TrackerState, requested []database.TrackerEpisode, isMovie bool, provider string) error {
	if conflict && AllCovered(current, requested, isMovie) {
		return fmt.Errorf("%w: %s declined a duplicate history write for already-watched item(s)", outbox.ErrSuperseded, provider)
	}
	return nil
}

// SupersedeDeduplicated returns ErrSuperseded when a history write added zero
// new plays, left history IDs unchanged, and every requested item was already
// watched both before and after the write.
func SupersedeDeduplicated(added int, before, after database.TrackerState, requested []database.TrackerEpisode, isMovie bool, provider string) error {
	if added == 0 && SameIDs(after.HistoryIDs, before.HistoryIDs) &&
		AllCovered(before, requested, isMovie) && AllCovered(after, requested, isMovie) {
		return fmt.Errorf("%w: %s already has the requested episode(s) marked as watched", outbox.ErrSuperseded, provider)
	}
	return nil
}

// Difference returns IDs present in after that were not in before.
func Difference(after, before []int64) []int64 {
	seen := make(map[int64]bool, len(before))
	for _, id := range before {
		seen[id] = true
	}
	var added []int64
	for _, id := range after {
		if !seen[id] {
			added = append(added, id)
		}
	}
	return added
}

// Contains reports whether every ID in wanted is present in have.
func Contains(have, wanted []int64) bool {
	seen := make(map[int64]bool, len(have))
	for _, id := range have {
		seen[id] = true
	}
	for _, id := range wanted {
		if !seen[id] {
			return false
		}
	}
	return true
}

// SameIDs reports whether left and right have the same length and contain the same IDs.
func SameIDs(left, right []int64) bool {
	return len(left) == len(right) && Contains(left, right)
}
