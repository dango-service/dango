package playback_test

import (
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/playback"
)

func TestPlaybackPlanner_FirstViewingRules(t *testing.T) {
	watchDate := time.Date(2026, 1, 10, 20, 0, 0, 0, time.UTC)
	obs := &model.PlaybackObservation{
		SourceKey: "plex:ep1:1",
		WatchedAt: &watchDate,
	}

	settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
	rules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}

	// 1. Episode 1 of a new anime
	before := database.TrackerState{Exists: false}
	plan, err := playback.BuildPlan(playback.Input{
		Before:         before,
		Progress:       1,
		Total:          12,
		TargetFinished: true,
		Settings:       settings,
		Rules:          rules,
		Observation:    obs,
	})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}
	if plan.Status != "CURRENT" {
		t.Fatalf("expected Status CURRENT, got %q", plan.Status)
	}
	if plan.StartedAt == nil || *plan.StartedAt != "2026-01-10" {
		t.Fatalf("expected StartedAt 2026-01-10, got %v", plan.StartedAt)
	}
	if plan.FinishedAt != nil {
		t.Fatalf("expected FinishedAt nil, got %v", plan.FinishedAt)
	}
	if plan.Repeats != nil {
		t.Fatalf("expected Repeats nil on ep 1, got %v", plan.Repeats)
	}
	if plan.Rewatching != nil && *plan.Rewatching {
		t.Fatalf("expected Rewatching false on first viewing, got true")
	}

	// 2. Episode 12 completes first viewing
	finishDate := time.Date(2026, 1, 15, 20, 0, 0, 0, time.UTC)
	obs12 := &model.PlaybackObservation{
		SourceKey: "plex:ep12:1",
		WatchedAt: &finishDate,
	}
	before12 := database.TrackerState{
		Exists:     true,
		Status:     "CURRENT",
		Progress:   11,
		Repeats:    0,
		Rewatching: false,
		StartedAt:  plan.StartedAt,
	}
	plan12, err := playback.BuildPlan(playback.Input{
		Before:         before12,
		Progress:       12,
		Total:          12,
		TargetFinished: true,
		Settings:       settings,
		Rules:          rules,
		Observation:    obs12,
	})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}
	if plan12.Status != "COMPLETED" {
		t.Fatalf("expected Status COMPLETED, got %q", plan12.Status)
	}
	if plan12.FinishedAt == nil || *plan12.FinishedAt != "2026-01-15" {
		t.Fatalf("expected FinishedAt 2026-01-15, got %v", plan12.FinishedAt)
	}
	// First viewing completion MUST NOT add a repeat count
	if plan12.Repeats != nil {
		t.Fatalf("expected Repeats nil on first viewing completion, got %v", *plan12.Repeats)
	}
}

func TestDirectVideoReceiptDatesDoNotInventHistoricalOrRewatchDates(t *testing.T) {
	when := time.Date(2026, 12, 6, 18, 30, 0, 0, time.UTC)
	input := playback.Input{DirectLive: true, ReceivedAt: when, Progress: 1, Total: 1, TargetFinished: true, Settings: model.SyncSettings{AutoComplete: true, AutoRewatch: true}, Rules: model.SyncRules{StartedAt: true, FinishedAt: true}}
	plan, err := playback.BuildPlan(input)
	if err != nil || plan.StartedAt == nil || *plan.StartedAt != "2026-12-06" || plan.FinishedAt == nil || *plan.FinishedAt != "2026-12-06" {
		t.Fatalf("direct first movie: %+v %v", plan, err)
	}
	input.Observation = &model.PlaybackObservation{SourceKey: "history", Historical: true}
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.StartedAt != nil || plan.FinishedAt != nil {
		t.Fatalf("undated historical event invented dates: %+v %v", plan, err)
	}
	input.Observation = nil
	input.Before = database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 1}
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.StartedAt != nil || plan.FinishedAt != nil || plan.NewCycle {
		t.Fatalf("undated repeated request changed dates or started a cycle: %+v %v", plan, err)
	}
}

func TestReadingFirstChapterUsesReceiptDateOnlyWhenReadingDateMissing(t *testing.T) {
	when := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	input := playback.Input{Reading: true, Progress: 1, ReceivedAt: when, Rules: model.SyncRules{StartedAt: true}}
	plan, err := playback.BuildPlan(input)
	if err != nil || plan.StartedAt == nil || *plan.StartedAt != "2026-12-06" {
		t.Fatalf("start date: %+v %v", plan, err)
	}
	old := "2025-01-02"
	input.Before = database.TrackerState{Exists: true, Progress: 0, StartedAt: &old}
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.StartedAt != nil {
		t.Fatalf("existing start overwritten: %+v %v", plan, err)
	}
	input.Before = database.TrackerState{}
	input.Observation = &model.PlaybackObservation{Historical: true}
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.StartedAt != nil {
		t.Fatalf("historical date invented: %+v %v", plan, err)
	}
}

func TestAnimeKnownCatalogTotalGuardsAndCompletes(t *testing.T) {
	input := playback.Input{Progress: 500, Total: 12, ValidateTotal: true, Settings: model.SyncSettings{AutoComplete: true}}
	plan, err := playback.BuildPlan(input)
	if err != nil || !plan.Skip || plan.SkipReason == "" {
		t.Fatalf("out of bounds progress accepted: %+v %v", plan, err)
	}
	input.Progress = 12
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.Status == "COMPLETED" {
		t.Fatalf("airing series should not complete: %+v %v", plan, err)
	}
	input.TargetFinished = true
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.Status != "COMPLETED" {
		t.Fatalf("finished 12/12 did not complete: %+v %v", plan, err)
	}
	input.ValidateTotal = false
	input.Progress = 500
	plan, err = playback.BuildPlan(input)
	if err != nil || plan.Skip {
		t.Fatalf("unverified total must not suppress: %+v %v", plan, err)
	}
	readingOver := playback.Input{Reading: true, Progress: 367, Total: 366, ValidateTotal: true, TargetFinished: true, Settings: model.SyncSettings{AutoComplete: true}}
	plan, err = playback.BuildPlan(readingOver)
	if err != nil || !plan.Skip || plan.SkipReason == "" {
		t.Fatalf("finished reading progress above catalog total must suppress: %+v %v", plan, err)
	}
}

func TestPlaybackPlanner_RewatchCycleAndCounter(t *testing.T) {
	settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
	rules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true, UpdateDatesOnRewatch: true}

	prevStart := "2026-01-10"
	prevFinish := "2026-01-15"
	completedState := database.TrackerState{
		Exists:     true,
		Status:     "COMPLETED",
		Progress:   12,
		Repeats:    0,
		Rewatching: false,
		StartedAt:  &prevStart,
		FinishedAt: &prevFinish,
	}

	// 1. Rewatch Episode 1: activates repeating, updates StartedAt, clears FinishedAt, does NOT increment repeats
	rewatchDate1 := time.Date(2026, 5, 1, 18, 0, 0, 0, time.UTC)
	obs1 := &model.PlaybackObservation{
		SourceKey: "plex:ep1:rewatch1",
		WatchedAt: &rewatchDate1,
	}
	plan1, err := playback.BuildPlan(playback.Input{
		Before:         completedState,
		Progress:       1,
		Total:          12,
		TargetFinished: true,
		Settings:       settings,
		Rules:          rules,
		Observation:    obs1,
	})
	if err != nil {
		t.Fatalf("BuildPlan ep 1 rewatch failed: %v", err)
	}
	if !plan1.NewCycle {
		t.Fatalf("expected NewCycle true")
	}
	if plan1.Status != "REPEATING" {
		t.Fatalf("expected Status REPEATING, got %q", plan1.Status)
	}
	if plan1.Rewatching == nil || !*plan1.Rewatching {
		t.Fatalf("expected Rewatching true")
	}
	if plan1.StartedAt == nil || *plan1.StartedAt != "2026-05-01" {
		t.Fatalf("expected StartedAt 2026-05-01, got %v", plan1.StartedAt)
	}
	if plan1.FinishedAt == nil || *plan1.FinishedAt != "" {
		t.Fatalf("expected FinishedAt cleared (empty string), got %v", plan1.FinishedAt)
	}
	if plan1.Repeats != nil {
		t.Fatalf("counter must NOT increment when restarting ep 1, got %v", *plan1.Repeats)
	}

	// 2. Middle episode progress during rewatch retains REPEATING status
	rewatchStateMid := database.TrackerState{
		Exists:     true,
		Status:     "REPEATING",
		Progress:   5,
		Repeats:    0,
		Rewatching: true,
		StartedAt:  plan1.StartedAt,
		FinishedAt: nil,
	}
	obs6 := &model.PlaybackObservation{
		SourceKey: "plex:ep6:rewatch1",
		WatchedAt: &rewatchDate1,
	}
	plan6, err := playback.BuildPlan(playback.Input{
		Before:         rewatchStateMid,
		Progress:       6,
		Total:          12,
		TargetFinished: true,
		Settings:       settings,
		Rules:          rules,
		Observation:    obs6,
	})
	if err != nil {
		t.Fatalf("BuildPlan ep 6 failed: %v", err)
	}
	if plan6.Status != "REPEATING" {
		t.Fatalf("expected Status REPEATING during rewatch, got %q", plan6.Status)
	}
	if plan6.Repeats != nil {
		t.Fatalf("expected Repeats nil mid-series, got %v", *plan6.Repeats)
	}

	// 3. Completing the final episode finishes the rewatch: sets COMPLETED, sets FinishedAt, sets Repeats = 1
	rewatchDate12 := time.Date(2026, 5, 10, 21, 0, 0, 0, time.UTC)
	obs12 := &model.PlaybackObservation{
		SourceKey: "plex:ep12:rewatch1",
		WatchedAt: &rewatchDate12,
	}
	rewatchState11 := database.TrackerState{
		Exists:     true,
		Status:     "REPEATING",
		Progress:   11,
		Repeats:    0,
		Rewatching: true,
		StartedAt:  plan1.StartedAt,
	}
	plan12, err := playback.BuildPlan(playback.Input{
		Before:         rewatchState11,
		Progress:       12,
		Total:          12,
		TargetFinished: true,
		Settings:       settings,
		Rules:          rules,
		Observation:    obs12,
	})
	if err != nil {
		t.Fatalf("BuildPlan ep 12 failed: %v", err)
	}
	if plan12.Status != "COMPLETED" {
		t.Fatalf("expected Status COMPLETED, got %q", plan12.Status)
	}
	if plan12.Rewatching == nil || *plan12.Rewatching != false {
		t.Fatalf("expected Rewatching false on completion")
	}
	if plan12.FinishedAt == nil || *plan12.FinishedAt != "2026-05-10" {
		t.Fatalf("expected FinishedAt 2026-05-10, got %v", plan12.FinishedAt)
	}
	if plan12.Repeats == nil || *plan12.Repeats != 1 {
		t.Fatalf("expected Repeats = 1 on finishing rewatch cycle, got %v", plan12.Repeats)
	}

	// 4. A subsequent second rewatch increments from 1 to 2 upon completion
	rewatch2Finish := time.Date(2026, 9, 1, 20, 0, 0, 0, time.UTC)
	obs2Finish := &model.PlaybackObservation{
		SourceKey: "plex:ep12:rewatch2",
		WatchedAt: &rewatch2Finish,
	}
	rewatchState2_11 := database.TrackerState{
		Exists:     true,
		Status:     "REPEATING",
		Progress:   11,
		Repeats:    1,
		Rewatching: true,
	}
	plan2Finish, err := playback.BuildPlan(playback.Input{
		Before:         rewatchState2_11,
		Progress:       12,
		Total:          12,
		TargetFinished: true,
		Settings:       settings,
		Rules:          rules,
		Observation:    obs2Finish,
	})
	if err != nil {
		t.Fatalf("BuildPlan 2nd rewatch ep 12 failed: %v", err)
	}
	if plan2Finish.Repeats == nil || *plan2Finish.Repeats != 2 {
		t.Fatalf("expected Repeats = 2 on finishing 2nd rewatch, got %v", plan2Finish.Repeats)
	}
}

func TestPlaybackPlanner_DeduplicationViaCursor(t *testing.T) {
	watchDate := time.Date(2026, 1, 10, 20, 0, 0, 0, time.UTC)
	obs := &model.PlaybackObservation{
		SourceKey: "plex:ep5:play1",
		WatchedAt: &watchDate,
	}
	cursor := &model.PlaybackCursor{
		SourceKey: "plex:ep5:play1",
		WatchedAt: &watchDate,
	}
	plan, err := playback.BuildPlan(playback.Input{
		Before:      database.TrackerState{Exists: true, Progress: 5, Status: "CURRENT"},
		Progress:    5,
		Total:       12,
		Observation: obs,
		Cursor:      cursor,
	})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}
	if !plan.Skip {
		t.Fatalf("expected plan.Skip true for identical cursor occurrence")
	}
}

func TestHistoricalPlaybackCannotReplaceNewerRemoteState(t *testing.T) {
	start, finish := "2026-11-10", "2026-11-18"
	old := time.Date(2026, 1, 10, 20, 0, 0, 0, time.UTC)
	cursorDate := old.Add(-time.Hour)
	for _, cursor := range []*model.PlaybackCursor{nil, {SourceKey: "earlier-scan-entry", WatchedAt: &cursorDate}} {
		for _, progress := range []int{1, 6, 12} {
			plan, err := playback.BuildPlan(playback.Input{
				Before:   database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, StartedAt: &start, FinishedAt: &finish},
				Progress: progress, Total: 12, TargetFinished: true,
				Settings:    model.SyncSettings{AutoComplete: true, AutoRewatch: true, AllowRollback: true},
				Rules:       model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true},
				Observation: &model.PlaybackObservation{SourceKey: "old-full-scan", WatchedAt: &old, Historical: true}, Cursor: cursor,
			})
			if err != nil || !plan.Skip {
				t.Fatalf("historical episode %d replaced newer remote dates (cursor=%v): %+v %v", progress, cursor, plan, err)
			}
		}
	}
}

func TestHistoricalPlaybackWithoutCursorDoesNotRegressUndatedRemoteEntry(t *testing.T) {
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	plan, err := playback.BuildPlan(playback.Input{
		Before: database.TrackerState{Exists: true, Status: "CURRENT", Progress: 8}, Progress: 6,
		Settings:    model.SyncSettings{AutoRewatch: true, AllowRollback: true},
		Observation: &model.PlaybackObservation{SourceKey: "old-scan-ep6", WatchedAt: &at, Historical: true},
	})
	if err != nil || !plan.Skip {
		t.Fatalf("initial full scan regressed existing remote progress: %+v %v", plan, err)
	}
}

func TestDistinctBulkEpisodesAtSameTimestampCanAdvance(t *testing.T) {
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	cursor := &model.PlaybackCursor{SourceKey: "bulk-ep1", WatchedAt: &at}
	for _, progress := range []int{1, 2} {
		plan, err := playback.BuildPlan(playback.Input{
			Before: database.TrackerState{Exists: true, Status: "CURRENT", Progress: 1}, Progress: progress,
			Observation: &model.PlaybackObservation{SourceKey: "bulk-next", WatchedAt: &at, Historical: true}, Cursor: cursor,
		})
		if err != nil || plan.Skip != (progress == 1) {
			t.Fatalf("same-time episode %d: %+v %v", progress, plan, err)
		}
	}
}

func TestLiveFirstStartAtChapterOrEpisode2PlusPopulatesStartedAt(t *testing.T) {
	when := time.Date(2026, 12, 24, 23, 50, 0, 0, time.UTC)
	rules := model.SyncRules{StartedAt: true}

	// 1. Live reading starting at chapter 2 (e.g. chapter 1 superseded) with fresh observation.
	plan1, err := playback.BuildPlan(playback.Input{
		Reading:     true,
		Progress:    2,
		Rules:       rules,
		Observation: &model.PlaybackObservation{SourceKey: "read-ch2", WatchedAt: &when},
	})
	if err != nil || plan1.Skip || plan1.StartedAt == nil || *plan1.StartedAt != "2026-12-24" {
		t.Fatalf("expected live reading start at ch2 to set StartedAt=2026-12-24, got %+v err=%v", plan1, err)
	}

	// 2. Live reading starting at chapter 2 from PLANNING (progress=0, no start date) using receipt timestamp.
	plan2, err := playback.BuildPlan(playback.Input{
		Reading:    true,
		Progress:   2,
		ReceivedAt: when,
		Rules:      rules,
		Before:     database.TrackerState{Exists: true, Status: "PLANNING", Progress: 0},
	})
	if err != nil || plan2.Skip || plan2.StartedAt == nil || *plan2.StartedAt != "2026-12-24" {
		t.Fatalf("expected PLANNING->CURRENT at ch2 to set StartedAt=2026-12-24, got %+v err=%v", plan2, err)
	}

	// 3. DirectLive video starting at episode 2 populates StartedAt.
	plan3, err := playback.BuildPlan(playback.Input{
		DirectLive: true,
		Progress:   2,
		ReceivedAt: when,
		Rules:      rules,
	})
	if err != nil || plan3.Skip || plan3.StartedAt == nil || *plan3.StartedAt != "2026-12-24" {
		t.Fatalf("expected DirectLive ep2 to set StartedAt=2026-12-24, got %+v err=%v", plan3, err)
	}

	// 4. Historical mid-series discovery must NOT fabricate StartedAt for episode 5.
	plan4, err := playback.BuildPlan(playback.Input{
		Progress:    5,
		Rules:       rules,
		Observation: &model.PlaybackObservation{SourceKey: "hist-ep5", WatchedAt: &when, Historical: true},
	})
	if err != nil || plan4.Skip || plan4.StartedAt != nil {
		t.Fatalf("expected historical ep5 NOT to fabricate StartedAt, got %+v err=%v", plan4, err)
	}
}

func TestReadingUTCMidnightBoundaryDoesNotBlockLocalStartDate(t *testing.T) {
	// 00:55 in UTC+1 (2026-12-25) arrives as 2026-12-24T23:55:00Z in UTC,
	// while MAL has StartDate="2026-12-25". Advancing ch 4 -> 5 must NOT be blocked.
	utcLateNight := time.Date(2026, 12, 24, 23, 55, 0, 0, time.UTC)
	malStart := "2026-12-25"
	plan, err := playback.BuildPlan(playback.Input{
		Reading:     true,
		Progress:    5,
		Before:      database.TrackerState{Exists: true, Status: "reading", Progress: 4, StartedAt: &malStart},
		Rules:       model.SyncRules{StartedAt: true},
		Observation: &model.PlaybackObservation{SourceKey: "read-ch5", WatchedAt: &utcLateNight},
	})
	if err != nil || plan.Skip || plan.Progress != 5 {
		t.Fatalf("expected UTC midnight boundary reading ch5 to apply cleanly, got %+v err=%v", plan, err)
	}

	// Genuine old reading event predating FinishedAt must still be skipped.
	oldRead := time.Date(2026, 10, 3, 10, 0, 0, 0, time.UTC)
	finish := "2026-10-25"
	oldPlan, err := playback.BuildPlan(playback.Input{
		Reading:     true,
		Progress:    5,
		Before:      database.TrackerState{Exists: true, Status: "reading", Progress: 4, FinishedAt: &finish},
		Observation: &model.PlaybackObservation{SourceKey: "old-ch5", WatchedAt: &oldRead},
	})
	if err != nil || !oldPlan.Skip {
		t.Fatalf("expected reading event weeks before FinishedAt to still skip, got %+v err=%v", oldPlan, err)
	}
}
