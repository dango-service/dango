package playback

import (
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestRepeatCycleFillsMissingDatesAndPreservesExistingWhenUpdateDisabled(t *testing.T) {
	watchedStart := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	watchedEnd := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	oldStart := "2024-01-01"
	oldEnd := "2024-01-12"

	rules := model.SyncRules{
		StartedAt:            true,
		FinishedAt:           true,
		Repeats:              true,
		UpdateDatesOnRewatch: false,
		UpdateDatesOnReread:  false,
	}
	settings := model.SyncSettings{
		AutoComplete: true,
		AutoRewatch:  true,
	}

	// 1. Missing dates on rewatch cycle MUST be filled even when UpdateDatesOnRewatch is false.
	startPlan, err := BuildPlan(Input{
		Progress:       1,
		Total:          12,
		TargetFinished: true,
		Rules:          rules,
		Settings:       settings,
		Observation:    &model.PlaybackObservation{SourceKey: "k1", WatchedAt: &watchedStart},
		Before:         database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12},
	})
	if err != nil {
		t.Fatalf("plan start: %v", err)
	}
	if startPlan.StartedAt == nil || *startPlan.StartedAt != "2026-12-10" {
		t.Fatalf("expected missing StartedAt to be filled with 2026-12-10, got %+v", startPlan.StartedAt)
	}

	finishPlan, err := BuildPlan(Input{
		Progress:       12,
		Total:          12,
		TargetFinished: true,
		Rules:          rules,
		Settings:       settings,
		Observation:    &model.PlaybackObservation{SourceKey: "k2", WatchedAt: &watchedEnd},
		Before:         database.TrackerState{Exists: true, Status: "REPEATING", Rewatching: true, Progress: 11},
	})
	if err != nil {
		t.Fatalf("plan finish: %v", err)
	}
	if finishPlan.FinishedAt == nil || *finishPlan.FinishedAt != "2026-12-15" {
		t.Fatalf("expected missing FinishedAt to be filled with 2026-12-15, got %+v", finishPlan.FinishedAt)
	}

	// 2. Existing dates on rewatch cycle MUST be preserved when UpdateDatesOnRewatch is false.
	preserveStart, err := BuildPlan(Input{
		Progress:       1,
		Total:          12,
		TargetFinished: true,
		Rules:          rules,
		Settings:       settings,
		Observation:    &model.PlaybackObservation{SourceKey: "k3", WatchedAt: &watchedStart},
		Before:         database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, StartedAt: &oldStart, FinishedAt: &oldEnd},
	})
	if err != nil {
		t.Fatalf("plan preserve start: %v", err)
	}
	if preserveStart.StartedAt != nil {
		t.Fatalf("expected existing StartedAt to be preserved, got %q", *preserveStart.StartedAt)
	}

	preserveFinish, err := BuildPlan(Input{
		Progress:       12,
		Total:          12,
		TargetFinished: true,
		Rules:          rules,
		Settings:       settings,
		Observation:    &model.PlaybackObservation{SourceKey: "k4", WatchedAt: &watchedEnd},
		Before:         database.TrackerState{Exists: true, Status: "REPEATING", Rewatching: true, Progress: 11, StartedAt: &oldStart, FinishedAt: &oldEnd},
	})
	if err != nil {
		t.Fatalf("plan preserve finish: %v", err)
	}
	if preserveFinish.FinishedAt != nil {
		t.Fatalf("expected existing FinishedAt to be preserved, got %q", *preserveFinish.FinishedAt)
	}
}
