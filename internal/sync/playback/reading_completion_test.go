package playback_test

import (
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/playback"
)

func TestReadingCompletion_MangaAndNovelChaptersAndVolumes(t *testing.T) {
	when := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
	rules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}

	t.Run("finished manga completes only at final chapter with finish date", func(t *testing.T) {
		mid, err := playback.BuildPlan(playback.Input{
			Reading: true, Progress: 270, Total: 271, TargetFinished: true,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || mid.Status != "CURRENT" || mid.FinishedAt != nil {
			t.Fatalf("chapter 270/271 should remain CURRENT without finish date: %+v err=%v", mid, err)
		}

		done, err := playback.BuildPlan(playback.Input{
			Before:  database.TrackerState{Exists: true, Status: "CURRENT", Progress: 270},
			Reading: true, Progress: 271, Total: 271, TargetFinished: true,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || done.Status != "COMPLETED" || done.FinishedAt == nil || *done.FinishedAt != "2026-12-08" {
			t.Fatalf("chapter 271/271 must complete with finish date 2026-12-08: %+v err=%v", done, err)
		}
	})

	t.Run("releasing manga or novel does not complete at current total", func(t *testing.T) {
		releasing, err := playback.BuildPlan(playback.Input{
			Reading: true, Progress: 100, Total: 100, TargetFinished: false,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || releasing.Status != "CURRENT" || releasing.FinishedAt != nil {
			t.Fatalf("releasing work must not complete: %+v err=%v", releasing, err)
		}
	})

	t.Run("finished novel with known chapters ignores premature last volume", func(t *testing.T) {
		vol8 := 8
		partial, err := playback.BuildPlan(playback.Input{
			Reading: true, Progress: 350, Total: 366, TotalVolumes: 8, Volume: &vol8, TargetFinished: true,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || partial.Status != "CURRENT" || partial.FinishedAt != nil {
			t.Fatalf("novel at ch 350/366 vol 8/8 must not complete prematurely: %+v err=%v", partial, err)
		}

		done, err := playback.BuildPlan(playback.Input{
			Reading: true, Progress: 366, Total: 366, TotalVolumes: 8, Volume: &vol8, TargetFinished: true,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || done.Status != "COMPLETED" || done.FinishedAt == nil || *done.FinishedAt != "2026-12-08" {
			t.Fatalf("novel at ch 366/366 must complete with finish date: %+v err=%v", done, err)
		}
	})

	t.Run("finished novel tracked by volumes completes on final volume with finish date", func(t *testing.T) {
		vol7, vol8 := 7, 8
		notDone, err := playback.BuildPlan(playback.Input{
			Reading: true, Progress: 0, Total: 0, TotalVolumes: 8, Volume: &vol7, TargetFinished: true,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || notDone.Status != "CURRENT" || notDone.FinishedAt != nil {
			t.Fatalf("novel at vol 7/8 must remain CURRENT: %+v err=%v", notDone, err)
		}

		done, err := playback.BuildPlan(playback.Input{
			Before:  database.TrackerState{Exists: true, Status: "CURRENT", Progress: 0, Volumes: 7},
			Reading: true, Progress: 0, Total: 0, TotalVolumes: 8, Volume: &vol8, TargetFinished: true,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || done.Status != "COMPLETED" || done.FinishedAt == nil || *done.FinishedAt != "2026-12-08" || done.Volume == nil || *done.Volume != 8 {
			t.Fatalf("novel at vol 8/8 must complete with finish date: %+v err=%v", done, err)
		}

		releasingVol, err := playback.BuildPlan(playback.Input{
			Reading: true, Progress: 0, Total: 0, TotalVolumes: 8, Volume: &vol8, TargetFinished: false,
			ReceivedAt: when, Settings: settings, Rules: rules,
		})
		if err != nil || releasingVol.Status != "CURRENT" || releasingVol.FinishedAt != nil {
			t.Fatalf("releasing novel at vol 8/8 must not complete: %+v err=%v", releasingVol, err)
		}
	})
}

func TestRewatchAndRereadDateRules_DefaultOffAndOptIn(t *testing.T) {
	settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
	prevStart, prevFinish := "2025-01-01", "2025-01-12"
	ep1Time := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	ep12Time := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)

	t.Run("series rewatch default preserves dates while incrementing repeats", func(t *testing.T) {
		defaultRules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}
		ep1, err := playback.BuildPlan(playback.Input{
			Before:         database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, Repeats: 1, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Progress:       1, Total: 12, TargetFinished: true, Settings: settings, Rules: defaultRules,
			Observation: &model.PlaybackObservation{SourceKey: "ep1-rw", WatchedAt: &ep1Time},
		})
		if err != nil || ep1.Status != "REPEATING" || ep1.StartedAt != nil || ep1.FinishedAt != nil || ep1.Repeats != nil {
			t.Fatalf("default rewatch ep1 must keep dates untouched: %+v err=%v", ep1, err)
		}

		ep12, err := playback.BuildPlan(playback.Input{
			Before:         database.TrackerState{Exists: true, Status: "REPEATING", Progress: 11, Repeats: 1, Rewatching: true, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Progress:       12, Total: 12, TargetFinished: true, Settings: settings, Rules: defaultRules,
			Observation: &model.PlaybackObservation{SourceKey: "ep12-rw", WatchedAt: &ep12Time},
		})
		if err != nil || ep12.Status != "COMPLETED" || ep12.FinishedAt != nil || ep12.Repeats == nil || *ep12.Repeats != 2 {
			t.Fatalf("default rewatch completion must keep finish date and increment repeats to 2: %+v err=%v", ep12, err)
		}
	})

	t.Run("reading reread default preserves dates and opt-in updates them", func(t *testing.T) {
		defaultRules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}
		ch1Default, err := playback.BuildPlan(playback.Input{
			Before:     database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 10, Repeats: 0, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Reading:    true, Progress: 1, Total: 10, TargetFinished: true, Settings: settings, Rules: defaultRules,
			ReceivedAt: ep1Time,
			Observation: &model.PlaybackObservation{SourceKey: "ch1-default", WatchedAt: &ep1Time},
		})
		if err != nil || ch1Default.Status != "REPEATING" || ch1Default.StartedAt != nil || ch1Default.FinishedAt != nil {
			t.Fatalf("default reread ch1 must preserve dates: %+v err=%v", ch1Default, err)
		}

		optInRules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true, UpdateDatesOnReread: true}
		ch1OptIn, err := playback.BuildPlan(playback.Input{
			Before:     database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 10, Repeats: 0, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Reading:    true, Progress: 1, Total: 10, TargetFinished: true, Settings: settings, Rules: optInRules,
			ReceivedAt: ep1Time,
			Observation: &model.PlaybackObservation{SourceKey: "ch1-optin", WatchedAt: &ep1Time},
		})
		if err != nil || ch1OptIn.Status != "REPEATING" || ch1OptIn.StartedAt == nil || *ch1OptIn.StartedAt != "2026-12-01" || ch1OptIn.FinishedAt == nil || *ch1OptIn.FinishedAt != "" {
			t.Fatalf("opt-in reread ch1 must update started_at and clear finished_at: %+v err=%v", ch1OptIn, err)
		}

		ch10OptIn, err := playback.BuildPlan(playback.Input{
			Before:     database.TrackerState{Exists: true, Status: "REPEATING", Progress: 9, Repeats: 0, Rewatching: true, StartedAt: ch1OptIn.StartedAt},
			Reading:    true, Progress: 10, Total: 10, TargetFinished: true, Settings: settings, Rules: optInRules,
			ReceivedAt: ep12Time,
		})
		if err != nil || ch10OptIn.Status != "COMPLETED" || ch10OptIn.FinishedAt == nil || *ch10OptIn.FinishedAt != "2026-12-08" || ch10OptIn.Repeats == nil || *ch10OptIn.Repeats != 1 {
			t.Fatalf("opt-in reread completion must update finish date and increment repeats: %+v err=%v", ch10OptIn, err)
		}
	})

	t.Run("completed final replay preserves old finish date when update dates on reread is false", func(t *testing.T) {
		defaultRules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}
		replayed, err := playback.BuildPlan(playback.Input{
			Before:      database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 116, Repeats: 2, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Reading:     true, Progress: 116, Total: 116, TargetFinished: true, Settings: settings, Rules: defaultRules,
			ReceivedAt:  ep12Time,
			Observation: &model.PlaybackObservation{SourceKey: "ch116-replay", WatchedAt: &ep12Time},
		})
		if err != nil || replayed.FinishedAt != nil {
			t.Fatalf("replayed final chapter on already-COMPLETED work must not overwrite finish date when UpdateDatesOnReread=false: %+v err=%v", replayed, err)
		}
	})

	t.Run("volume-only novel volume 1 triggers reread cycle", func(t *testing.T) {
		defaultRules := model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}
		v1 := 1
		vol1, err := playback.BuildPlan(playback.Input{
			Before:      database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 0, Volumes: 9, Repeats: 0, StartedAt: &prevStart, FinishedAt: &prevFinish},
			Reading:     true, Progress: 0, Total: 0, Volume: &v1, TotalVolumes: 9, TargetFinished: true, Settings: settings, Rules: defaultRules,
			ReceivedAt:  ep1Time,
			Observation: &model.PlaybackObservation{SourceKey: "novel-v1", WatchedAt: &ep1Time},
		})
		if err != nil || vol1.Skip || vol1.Status != "REPEATING" || vol1.Volume == nil || *vol1.Volume != 1 {
			t.Fatalf("volume-only volume 1 must start REPEATING reread: %+v err=%v", vol1, err)
		}
	})
}
