package playback_test

import (
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/playback"
)

func TestSettingsAuditProgressOnlyRestartsAtOne(t *testing.T) {
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, reading := range []bool{false, true} {
		for _, auto := range []bool{false, true} {
			for _, progress := range []int{1, 2, 7, 11} {
				p, err := playback.BuildPlan(playback.Input{Before: database.TrackerState{Exists: true, Progress: 10, Status: "CURRENT"}, Progress: progress, Reading: reading, Settings: model.SyncSettings{AutoRewatch: auto, AllowRollback: true}, Observation: &model.PlaybackObservation{SourceKey: "new-occurrence", WatchedAt: &at}})
				if err != nil {
					t.Fatal(err)
				}
				wantCycle := progress == 1 && auto
				wantSkip := progress < 10 && !wantCycle
				if p.NewCycle != wantCycle || p.Skip != wantSkip {
					t.Fatalf("reading=%t auto=%t progress=%d plan=%+v", reading, auto, progress, p)
				}
			}
		}
	}
}

func TestSettingsAuditResumeAndFieldSwitchesAffectPlan(t *testing.T) {
	off := false
	for _, status := range []string{"PAUSED", "DROPPED"} {
		for _, resume := range []bool{false, true} {
			p, err := playback.BuildPlan(playback.Input{Before: database.TrackerState{Exists: true, Progress: 3, Status: status}, Progress: 4, Settings: model.SyncSettings{AutoResumeAbandoned: resume}})
			want := status
			if resume {
				want = "CURRENT"
			}
			if err != nil || p.Skip || p.Status != want {
				t.Fatalf("resume=%t status=%s: %+v %v", resume, status, p, err)
			}
		}
	}
	p, err := playback.BuildPlan(playback.Input{Before: database.TrackerState{Exists: true, Progress: 3, Status: "PAUSED"}, Progress: 4, Settings: model.SyncSettings{AutoResumeAbandoned: true}, Rules: model.SyncRules{Status: &off}})
	if err != nil || p.Status != "PAUSED" || !p.SkipStatus || p.Progress != 4 {
		t.Fatalf("status off: %+v %v", p, err)
	}
	p, err = playback.BuildPlan(playback.Input{Before: database.TrackerState{Exists: true, Progress: 3, Status: "CURRENT"}, Progress: 12, Total: 12, TargetFinished: true, Settings: model.SyncSettings{AutoComplete: true}, Rules: model.SyncRules{Progress: &off}})
	if err != nil || p.Progress != 3 || p.Status != "CURRENT" || !p.SkipProgress || !p.Skip || p.SkipReason != "Progress synchronization is disabled and no other fields changed" {
		t.Fatalf("progress off: %+v %v", p, err)
	}
	p, err = playback.BuildPlan(playback.Input{Before: database.TrackerState{Exists: true, Progress: 3, Status: "PAUSED"}, Progress: 4, Settings: model.SyncSettings{AutoResumeAbandoned: true}, Rules: model.SyncRules{Progress: &off}})
	if err != nil || p.Skip || p.Status != "CURRENT" || p.Progress != 3 || !p.SkipProgress {
		t.Fatalf("status resume must remain independent of disabled counters: %+v %v", p, err)
	}
}
