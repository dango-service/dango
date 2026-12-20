package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

// UndoDate dereferences an optional date string pointer safely.
func UndoDate(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// UndoPlaybackFieldChanged reports whether a tracked playback metadata field was
// explicitly modified by this sync snapshot.
func UndoPlaybackFieldChanged(snapshot *database.UndoSnapshot, field string) bool {
	if snapshot == nil {
		return false
	}
	touched := false
	for _, written := range snapshot.After.PlaybackFields {
		if written == field {
			touched = true
			break
		}
	}
	if !touched {
		return false
	}
	switch field {
	case "started_at":
		return UndoDate(snapshot.Before.StartedAt) != UndoDate(snapshot.After.StartedAt)
	case "finished_at":
		return UndoDate(snapshot.Before.FinishedAt) != UndoDate(snapshot.After.FinishedAt)
	case "repeats":
		return snapshot.Before.Repeats != snapshot.After.Repeats
	case "rewatching":
		return snapshot.Before.Rewatching != snapshot.After.Rewatching
	}
	return false
}

// ValidateUndoPlayback verifies that playback fields owned by this sync were not
// independently modified on the tracker afterwards.
func ValidateUndoPlayback(snapshot *database.UndoSnapshot, current database.TrackerState) error {
	if UndoPlaybackFieldChanged(snapshot, "started_at") && UndoDate(current.StartedAt) != UndoDate(snapshot.After.StartedAt) ||
		UndoPlaybackFieldChanged(snapshot, "finished_at") && UndoDate(current.FinishedAt) != UndoDate(snapshot.After.FinishedAt) ||
		UndoPlaybackFieldChanged(snapshot, "repeats") && current.Repeats != snapshot.After.Repeats ||
		UndoPlaybackFieldChanged(snapshot, "rewatching") && current.Rewatching != snapshot.After.Rewatching {
		return errors.New("tracker playback fields changed after this sync; undo was not applied")
	}
	return nil
}

// ValidLibraryScore validates scores within 0..10 with at most one decimal digit.
func ValidLibraryScore(score float64) bool {
	return !math.IsNaN(score) && !math.IsInf(score, 0) && score >= 0 && score <= 10 && math.Abs(score*10-math.Round(score*10)) < 1e-8
}

// NumericTarget extracts and validates a positive integer native ID with an expected prefix.
func NumericTarget(target, prefix string) (int, error) {
	value, ok := strings.CutPrefix(target, prefix+":")
	if !ok {
		return 0, fmt.Errorf("target %q is not a %s ID", target, prefix)
	}
	id, err := strconv.Atoi(value)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid target ID %q", target)
	}
	return id, nil
}

// HistoryIDSet builds a lookup set of Trakt history IDs.
func HistoryIDSet(ids []int64) map[int64]bool {
	set := make(map[int64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// ScoreValue returns 0 when score is nil, otherwise its float64 value.
func ScoreValue(score *float64) float64 {
	if score == nil {
		return 0
	}
	return *score
}

// RemoteStateToTrackerState converts a contracts.RemoteState DTO into database.TrackerState.
func RemoteStateToTrackerState(rs *contracts.RemoteState) database.TrackerState {
	if rs == nil {
		return database.TrackerState{}
	}
	ts := database.TrackerState{
		Exists:             rs.Exists,
		EntryID:            rs.EntryID,
		Status:             rs.Status,
		Progress:           rs.Progress,
		ProgressSeason:     rs.ProgressSeason,
		Score:              rs.Score,
		Volumes:            rs.Volumes,
		EpisodeWatched:     rs.EpisodeWatched,
		HistoryIDs:         append([]int64(nil), rs.HistoryIDs...),
		WatchStateComplete: rs.WatchStateComplete,
		StartedAt:          rs.StartedAt,
		FinishedAt:         rs.FinishedAt,
		Repeats:            rs.Repeats,
		Rewatching:         rs.Rewatching,
		PlaybackFields:     append([]string(nil), rs.PlaybackFields...),
	}
	if ts.Repeats == 0 && rs.RewatchCount != 0 {
		ts.Repeats = rs.RewatchCount
	}
	for _, ep := range rs.Episodes {
		ts.Episodes = append(ts.Episodes, database.TrackerEpisode{
			Season: ep.Season,
			Number: ep.Number,
		})
	}
	return ts
}

// TrackerStateToRemoteState converts a database.TrackerState into contracts.RemoteState.
func TrackerStateToRemoteState(ts database.TrackerState) *contracts.RemoteState {
	var rating float64
	if ts.Score != nil {
		rating = *ts.Score
	}
	var raw map[string]any
	if b, err := json.Marshal(ts); err == nil {
		_ = json.Unmarshal(b, &raw)
	}
	rs := &contracts.RemoteState{
		Exists:             ts.Exists,
		EntryID:            ts.EntryID,
		Status:             ts.Status,
		Progress:           ts.Progress,
		ProgressSeason:     ts.ProgressSeason,
		Rating:             rating,
		Score:              ts.Score,
		Volumes:            ts.Volumes,
		EpisodeWatched:     ts.EpisodeWatched,
		HistoryIDs:         append([]int64(nil), ts.HistoryIDs...),
		WatchStateComplete: ts.WatchStateComplete,
		StartedAt:          ts.StartedAt,
		FinishedAt:         ts.FinishedAt,
		RewatchCount:       ts.Repeats,
		Repeats:            ts.Repeats,
		Rewatching:         ts.Rewatching,
		PlaybackFields:     append([]string(nil), ts.PlaybackFields...),
		RawState:           raw,
	}
	for _, ep := range ts.Episodes {
		rs.Episodes = append(rs.Episodes, model.HistoryEpisode{
			Season: ep.Season,
			Number: ep.Number,
		})
	}
	return rs
}

// BuildUndoSnapshot reconstructs a database.UndoSnapshot from a contracts.RestoreRequest.
func BuildUndoSnapshot(req contracts.RestoreRequest) *database.UndoSnapshot {
	return &database.UndoSnapshot{
		EventID:       req.EventID,
		TargetMediaID: req.TargetMediaID,
		Before:        RemoteStateToTrackerState(req.BeforeState),
		After:         RemoteStateToTrackerState(req.AfterState),
	}
}
