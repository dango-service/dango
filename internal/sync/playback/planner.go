package playback

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

type Input struct {
	Before         database.TrackerState
	Progress       int
	Total          int
	TotalVolumes   int
	TargetFinished bool
	ValidateTotal  bool
	ReceivedAt     time.Time
	DirectLive     bool
	Reading        bool
	Volume         *int
	Settings       model.SyncSettings
	Rules          model.SyncRules
	Observation    *model.PlaybackObservation
	Cursor         *model.PlaybackCursor
}

// BuildPlan computes a native catalog entry's next state, never a TV season's
// state. It must be called through PreparePlaybackPlan to reserve its occurrence.
func BuildPlan(input Input) (model.PlaybackPlan, error) {
	if input.Progress < 0 || input.Before.Repeats < 0 {
		return model.PlaybackPlan{}, errors.New("playback progress and repeat counts cannot be negative")
	}
	before := input.Before
	previousStatus := canonicalStatus(before.Status)
	// MAL may retain Completed while its separate rereading flag is active.
	completedReadingCycle := input.Reading && before.Rewatching && previousStatus == "COMPLETED"
	if completedReadingCycle {
		previousStatus = "REPEATING"
	}
	plan := model.PlaybackPlan{Status: "CURRENT", Progress: input.Progress}
	if input.ValidateTotal && input.Total > 0 && input.Progress > input.Total {
		noun := "Episode"
		if input.Reading {
			noun = "Chapter"
		}
		plan.Skip = true
		plan.SkipReason = fmt.Sprintf("%s %d exceeds the catalog total of %d", noun, input.Progress, input.Total)
		return plan, nil
	}
	observed := input.Observation
	freshOccurrence := observed != nil && observed.SourceKey != "" && observed.WatchedAt != nil && !observed.WatchedAt.IsZero()
	if input.Cursor != nil && observed != nil {
		if observed.SourceKey != "" && observed.SourceKey == input.Cursor.SourceKey {
			plan.Skip = true
			return plan, nil
		}
		if observed.WatchedAt != nil && input.Cursor.WatchedAt != nil {
			older := observed.WatchedAt.Before(*input.Cursor.WatchedAt)
			// Bulk marks can give consecutive episodes the same timestamp.
			// Their distinct occurrence keys may advance progress, but cannot
			// restart a cycle or replace the same episode at that instant.
			sameWithoutAdvance := observed.WatchedAt.Equal(*input.Cursor.WatchedAt) && input.Progress <= before.Progress
			if older || sameWithoutAdvance {
				plan.Skip = true
				return plan, nil
			}
		}
	}
	canBlockStart := observed != nil && (observed.Historical || previousStatus == "COMPLETED" || input.Progress <= before.Progress)
	if input.Reading && freshOccurrence && before.Exists &&
		((canBlockStart && beforeKnownDate(*observed.WatchedAt, before.StartedAt)) || beforeKnownDate(*observed.WatchedAt, before.FinishedAt)) {
		plan.Skip = true
		plan.SkipReason = "Reading occurrence predates the tracker's recorded reading dates"
		return plan, nil
	}
	rewatchEvidence := freshOccurrence
	if rewatchEvidence && observed.Historical && input.Cursor == nil {
		// The first full scan can discover an old episode 1 on a completed
		// title. Only a source date after its previous finish establishes a
		// new cycle in that case; processing a snapshot is not a new viewing.
		rewatchEvidence = afterKnownFinish(*observed.WatchedAt, before.FinishedAt)
	}
	progressEnabled := input.Rules.Progress == nil || *input.Rules.Progress
	statusEnabled := input.Rules.Status == nil || *input.Rules.Status
	// A live reading snapshot can resume an explicitly active reread mid-book.
	// Historical occurrences still obey their ordering and rollback guards.
	resumeReadingCycle := completedReadingCycle && (observed == nil || (!observed.Historical && (!freshOccurrence || !beforeKnownDate(*observed.WatchedAt, before.FinishedAt)))) && progressEnabled && statusEnabled
	volumeCycleStart := input.Reading && input.Progress == 0 && input.Total == 0 && input.Volume != nil && *input.Volume == 1 && before.Volumes > 0
	newCycle := progressEnabled && statusEnabled && input.Settings.AutoRewatch && rewatchEvidence && before.Exists && ((input.Progress == 1 && (before.Progress > 1 || previousStatus == "COMPLETED")) || (volumeCycleStart && (before.Volumes > 1 || previousStatus == "COMPLETED")))
	if observed != nil && observed.Historical && before.Exists {
		// A first scan has no occurrence cursor. A remote date or higher
		// progress is evidence that its snapshot predates the remote state;
		// Replaying an old backlog must not start a new cycle.
		if freshOccurrence && (beforeKnownDate(*observed.WatchedAt, before.StartedAt) || beforeKnownDate(*observed.WatchedAt, before.FinishedAt)) || input.Cursor == nil && input.Progress < before.Progress && !newCycle {
			plan.Skip = true
			return plan, nil
		}
		if input.Progress == before.Progress && previousStatus == "COMPLETED" && !newCycle {
			plan.Skip = true
			return plan, nil
		}
	}
	volumeOnlyAdvance := input.Reading && input.Progress == 0 && input.Volume != nil && *input.Volume > 0 && *input.Volume >= before.Volumes
	if input.Progress < before.Progress && !newCycle && !resumeReadingCycle && !volumeOnlyAdvance {
		plan.Skip = true
		return plan, nil
	}
	if volumeOnlyAdvance && before.Progress > 0 && !newCycle && !resumeReadingCycle {
		plan.Progress = before.Progress
	}
	isRepeatCycle := newCycle || before.Rewatching || previousStatus == "REPEATING"
	updateRepeatDates := (input.Reading && input.Rules.UpdateDatesOnReread) || (!input.Reading && input.Rules.UpdateDatesOnRewatch)
	if newCycle {
		plan.NewCycle = true
		plan.Status = "REPEATING"
		value := true
		plan.Rewatching = &value
		if input.Rules.FinishedAt && updateRepeatDates {
			empty := ""
			plan.FinishedAt = &empty
		}
	} else if before.Rewatching || previousStatus == "REPEATING" {
		plan.Status = "REPEATING"
		if resumeReadingCycle {
			value := true
			plan.Rewatching = &value
		}
	}
	if !newCycle && previousStatus == "COMPLETED" && (input.Progress == before.Progress || (volumeOnlyAdvance && !isRepeatCycle)) {
		plan.Status = "COMPLETED"
	}
	missingStart := before.StartedAt == nil || *before.StartedAt == ""
	missingFinish := before.FinishedAt == nil || *before.FinishedAt == ""
	// Live first-time starts (including when chapter/episode 1 was superseded by 2+)
	// must still populate StartedAt when the entry has no prior progress or start date.
	liveFirstStart := (observed == nil || !observed.Historical) && (input.Progress >= 1 || volumeCycleStart) &&
		(!before.Exists || (before.Progress == 0 && before.Volumes == 0)) && missingStart && !isRepeatCycle && previousStatus != "COMPLETED"
	if input.Rules.StartedAt && freshOccurrence &&
		(((input.Progress == 1 || volumeCycleStart) && ((!isRepeatCycle && (previousStatus != "COMPLETED" || updateRepeatDates || missingStart)) || (isRepeatCycle && (updateRepeatDates || missingStart)))) ||
			liveFirstStart) {
		date := observed.WatchedAt.Format(time.DateOnly)
		plan.StartedAt = &date
	}
	if (input.Reading || input.DirectLive) && input.Rules.StartedAt && !freshOccurrence && !input.ReceivedAt.IsZero() && (observed == nil || !observed.Historical) &&
		(liveFirstStart || ((input.Progress == 1 || volumeCycleStart) && isRepeatCycle && (updateRepeatDates || missingStart))) {
		date := input.ReceivedAt.UTC().Format(time.DateOnly)
		plan.StartedAt = &date
	}
	chaptersComplete := input.Total > 0 && input.Progress == input.Total
	volumesComplete := input.Reading && input.TotalVolumes > 0 && input.Volume != nil && *input.Volume >= input.TotalVolumes && (input.Total == 0 || input.Progress == 0)
	complete := input.Settings.AutoComplete && input.TargetFinished && (chaptersComplete || volumesComplete)
	if complete {
		plan.Status = "COMPLETED"
		if input.Rules.FinishedAt && freshOccurrence && ((!isRepeatCycle && (previousStatus != "COMPLETED" || updateRepeatDates || missingFinish)) || (isRepeatCycle && (updateRepeatDates || missingFinish))) {
			date := observed.WatchedAt.Format(time.DateOnly)
			plan.FinishedAt = &date
		}
		if (input.Reading || input.DirectLive) && input.Rules.FinishedAt && !freshOccurrence && !input.ReceivedAt.IsZero() && (observed == nil || !observed.Historical) && ((missingFinish && !isRepeatCycle && previousStatus != "COMPLETED") || (isRepeatCycle && (updateRepeatDates || missingFinish))) {
			date := input.ReceivedAt.UTC().Format(time.DateOnly)
			plan.FinishedAt = &date
		}
		// The counter counts completed repeat cycles, never an episode 1 or
		// the first viewing. One-episode works can finish a new cycle at once.
		if isRepeatCycle {
			value := false
			plan.Rewatching = &value
			if input.Rules.Repeats {
				repeats := before.Repeats + 1
				plan.Repeats = &repeats
			}
		}
	}
	if !input.Settings.AutoResumeAbandoned && (previousStatus == "PAUSED" || previousStatus == "DROPPED") && !newCycle {
		plan.Status = previousStatus
		plan.FinishedAt = nil
		plan.Repeats = nil
		plan.Rewatching = nil
	}
	if !progressEnabled {
		plan.Progress, plan.SkipProgress = before.Progress, true
		// Completion and repeat cycles cannot be inferred from an episode count
		// the user has explicitly disabled sending.
		if plan.Status == "COMPLETED" && previousStatus != "COMPLETED" {
			plan.Status = "CURRENT"
			if !input.Settings.AutoResumeAbandoned && (previousStatus == "PAUSED" || previousStatus == "DROPPED") {
				plan.Status = previousStatus
			}
		}
		plan.FinishedAt, plan.Repeats, plan.Rewatching = nil, nil, nil
		if plan.Status == "" {
			plan.Status = "PLANNING"
		}
	}
	if !statusEnabled {
		plan.Status, plan.SkipStatus = previousStatus, before.Exists
		plan.FinishedAt, plan.Repeats, plan.Rewatching = nil, nil, nil
		if plan.Status == "" {
			plan.Status = "PLANNING"
		}
	}
	if input.Reading && progressEnabled && input.Volume != nil && *input.Volume > 0 &&
		(*input.Volume >= before.Volumes || newCycle || resumeReadingCycle) {
		plan.Volume = input.Volume
	}
	volumeAdvances := plan.Volume != nil && *plan.Volume != before.Volumes
	if !volumeAdvances && plan.Progress == before.Progress && plan.Status == previousStatus && plan.StartedAt == nil && plan.FinishedAt == nil && plan.Repeats == nil && plan.Rewatching == nil {
		plan.Skip = true
		if !progressEnabled && input.Progress != before.Progress {
			plan.SkipReason = "Progress synchronization is disabled and no other fields changed"
		}
	}
	return plan, nil
}

func canonicalStatus(status string) string {
	switch strings.ToUpper(status) {
	case "COMPLETED":
		return "COMPLETED"
	case "REPEATING", "REWATCHING", "REREADING":
		return "REPEATING"
	case "PLANNING", "PLAN_TO_WATCH", "PLAN_TO_READ", "PLANTOWATCH":
		return "PLANNING"
	case "PAUSED", "ON_HOLD", "HOLD":
		return "PAUSED"
	case "DROPPED":
		return "DROPPED"
	case "CURRENT", "WATCHING", "READING":
		return "CURRENT"
	default:
		return status
	}
}

func afterKnownFinish(observed time.Time, finish *string) bool {
	if finish == nil || len(*finish) != len("2006-01-02") {
		return false
	}
	date, err := time.Parse(time.DateOnly, *finish)
	return err == nil && observed.Format(time.DateOnly) > date.Format(time.DateOnly)
}

func beforeKnownDate(observed time.Time, known *string) bool {
	if known == nil || len(*known) != len("2006-01-02") {
		return false
	}
	date, err := time.Parse(time.DateOnly, *known)
	if err != nil {
		return false
	}
	// Tracker dates have no timezone (calendar date up to UTC+14); avoid false
	// rejections when a late-night local read/watch is timestamped in UTC.
	return observed.UTC().Before(date.Add(-14 * time.Hour))
}
