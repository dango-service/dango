package playback_test

import (
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/playback"
)

func TestCompletedReadingWithActiveRereadAcceptsOnlyLiveCycleProgress(t *testing.T) {
	for _, tc := range []struct {
		name, status                                   string
		reading, rereading, historical, disabled, skip bool
	}{
		{"active_MAL_reread", "completed", true, true, false, false, false},
		{"ordinary_completed_book", "completed", true, false, false, false, true},
		{"older_progress_within_current_reread", "reading", true, true, false, false, true},
		{"historical_reading_snapshot", "completed", true, true, true, false, true},
		{"disabled_progress", "completed", true, true, false, true, true},
		{"video_guard_unchanged", "completed", false, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := playback.Input{Before: database.TrackerState{Exists: true, Status: tc.status, Progress: 366, Rewatching: tc.rereading}, Reading: tc.reading, Progress: 170, Total: 366, Settings: model.SyncSettings{AutoComplete: true, AutoRewatch: true}, Rules: model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}}
			if tc.historical {
				input.Observation = &model.PlaybackObservation{Historical: true}
			}
			if tc.disabled {
				enabled := false
				input.Rules.Progress = &enabled
			}
			plan, err := playback.BuildPlan(input)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Skip != tc.skip {
				t.Fatalf("unexpected skip: %+v", plan)
			}
			if !tc.skip && (plan.Status != "REPEATING" || plan.Progress != 170 || plan.Repeats != nil || plan.StartedAt != nil || plan.FinishedAt != nil) {
				t.Fatalf("resuming reread changed completed history: %+v", plan)
			}
		})
	}
}

func TestOngoingNovelAtCurrentTotalPreservesReread(t *testing.T) {
	for _, finished := range []bool{false, true} {
		input := playback.Input{Before: database.TrackerState{Exists: true, Progress: 199, Status: "REPEATING", Rewatching: true, Repeats: 2}, Progress: 200, Total: 200, Reading: true, TargetFinished: finished, Settings: model.SyncSettings{AutoComplete: true}, Rules: model.SyncRules{Repeats: true}}
		plan, err := playback.BuildPlan(input)
		if err != nil {
			t.Fatal(err)
		}
		if finished && (plan.Status != "COMPLETED" || plan.Repeats == nil || *plan.Repeats != 3) {
			t.Fatalf("finished edition: %+v", plan)
		}
		if !finished && (plan.Status != "REPEATING" || plan.Repeats != nil || plan.Rewatching != nil) {
			t.Fatalf("ongoing edition: %+v", plan)
		}
	}
}

func TestDelayedFirstChapterCannotStartNewReadingCycle(t *testing.T) {
	finish := "2026-10-25"
	observed := time.Date(2026, 10, 3, 10, 0, 0, 0, time.UTC)
	input := playback.Input{
		Reading: true, Progress: 1, Total: 366,
		Before:      database.TrackerState{Exists: true, Status: "completed", Progress: 366, FinishedAt: &finish},
		Settings:    model.SyncSettings{AutoRewatch: true},
		Observation: &model.PlaybackObservation{SourceKey: "dated-reading", WatchedAt: &observed},
	}
	plan, err := playback.BuildPlan(input)
	if err != nil || !plan.Skip || plan.NewCycle {
		t.Fatalf("delayed reading started a new cycle: %+v, %v", plan, err)
	}
}
