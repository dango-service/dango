package database_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/playback"
)

func reservePlayback(t *testing.T, db *database.DB, tracker, eventID string, progress int, at time.Time, before database.TrackerState, settings model.SyncSettings, reading ...bool) *model.PlaybackPlan {
	t.Helper()
	target := "anilist:10"
	if tracker != "anilist" {
		target = "mal:10"
	}
	isReading := len(reading) > 0 && reading[0]
	mediaType := "anime"
	if isReading {
		mediaType = "manga"
	}
	item := &model.OutboxItem{ID: eventID, UserID: "viewer", Tracker: tracker, MediaType: mediaType, TargetMediaID: target, EpisodeNumber: progress}
	if err := db.SavePlaybackObservation(context.Background(), eventID, &model.PlaybackObservation{SourceKey: eventID, WatchedAt: &at}); err != nil {
		t.Fatal(err)
	}
	plan, err := db.PreparePlaybackPlan(context.Background(), item, before, func(observation *model.PlaybackObservation, cursor *model.PlaybackCursor, effectiveBefore database.TrackerState) (model.PlaybackPlan, error) {
		return playback.BuildPlan(playback.Input{Before: effectiveBefore, Progress: progress, Total: 12,
			TargetFinished: true, Reading: isReading, Settings: settings, Rules: model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true, UpdateDatesOnRewatch: true},
			Observation: observation, Cursor: cursor})
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestPlaybackRetryPreservesLaterRemoteEditsAndSurvivesRestart(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist"} {
		t.Run(tracker, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "playback.db")
			db, err := database.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
			settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
			before := database.TrackerState{Exists: true, Status: "CURRENT", Progress: 4}
			if plan := reservePlayback(t, db, tracker, "ep5", 5, at, before, settings); plan.Skip {
				t.Fatal("initial episode must be writable")
			}
			// Simulate a failed request followed by a process restart and a
			// later manual edit outside the playback queue.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = database.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			before.Progress = 6
			if plan := reservePlayback(t, db, tracker, "ep5", 5, at, before, settings); !plan.Skip {
				t.Fatal("retry would overwrite the later episode 6 edit")
			}
			current, err := db.IsPlaybackPlanCurrent(context.Background(), "ep5")
			if err != nil || current {
				t.Fatalf("obsolete retry remains current: %t %v", current, err)
			}
		})
	}
}

func TestPlaybackFailedRewatchStartIsAbsorbedByFollowingEpisodes(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist"} {
		for _, rollback := range []bool{false, true} {
			name := tracker + "/rollback_off"
			if rollback {
				name = tracker + "/rollback_on"
			}
			t.Run(name, func(t *testing.T) {
				db, err := database.Open(filepath.Join(t.TempDir(), "playback.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true, AllowRollback: rollback}
				start, finish := "2026-01-01", "2026-01-12"
				remote := database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, Repeats: 2, StartedAt: &start, FinishedAt: &finish}
				at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
				first := reservePlayback(t, db, tracker, "rewatch-ep1", 1, at, remote, settings)
				if first.Skip || !first.NewCycle || first.Repeats != nil {
					t.Fatalf("invalid rewatch start: %+v", first)
				}
				// Its tracker request fails. The next request still reads the
				// old COMPLETED 12 remotely, but must preserve the new cycle.
				second := reservePlayback(t, db, tracker, "rewatch-ep2", 2, at.Add(25*time.Minute), remote, settings)
				if second.Skip || second.Status != "REPEATING" || second.Progress != 2 || second.Rewatching == nil || !*second.Rewatching {
					t.Fatalf("following episode lost the pending rewatch: %+v", second)
				}
				if second.StartedAt == nil || *second.StartedAt != "2026-11-19" || second.FinishedAt == nil || *second.FinishedAt != "" || second.Repeats != nil {
					t.Fatalf("following episode lost dates or counted an unfinished repeat: %+v", second)
				}
				current, err := db.IsPlaybackPlanCurrent(context.Background(), "rewatch-ep1")
				if err != nil || current {
					t.Fatalf("absorbed episode 1 can still replace episode 2: %t %v", current, err)
				}
				// Episode 2 also fails; completing the cycle must carry the
				// original start date and count that cycle exactly once.
				last := reservePlayback(t, db, tracker, "rewatch-ep12", 12, at.Add(48*time.Hour), remote, settings)
				if last.Skip || last.Status != "COMPLETED" || last.StartedAt == nil || *last.StartedAt != "2026-11-19" || last.FinishedAt == nil || *last.FinishedAt != "2026-11-21" || last.Repeats == nil || *last.Repeats != 3 || last.Rewatching == nil || *last.Rewatching {
					t.Fatalf("completion lost pending cycle state: %+v", last)
				}
				// An uncertain response may already have applied remotely.
				remote.StartedAt, remote.FinishedAt, remote.Repeats = last.StartedAt, last.FinishedAt, *last.Repeats
				retry := reservePlayback(t, db, tracker, "rewatch-ep12", 12, at.Add(48*time.Hour), remote, settings)
				if retry.Skip || retry.Repeats == nil || *retry.Repeats != 3 {
					t.Fatalf("uncertain completion retry recounted the repeat: %+v", retry)
				}
			})
		}
	}
}

func TestPlaybackManualIntentSupersedesFailedWriteAtItsBaseline(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "playback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	before := database.TrackerState{Exists: true, Status: "CURRENT", Progress: 4}
	settings := model.SyncSettings{AutoRewatch: true}
	reservePlayback(t, db, "myanimelist", "failed-ep5", 5, at, before, settings)
	// Keeping episode 4 explicitly is also a newer intent, although its
	// remote representation still happens to match the old plan's baseline.
	if err := db.SupersedePlaybackPlans(context.Background(), "viewer", "mal", "mal:10"); err != nil {
		t.Fatal(err)
	}
	if retry := reservePlayback(t, db, "myanimelist", "failed-ep5", 5, at, before, settings); !retry.Skip {
		t.Fatal("failed playback overwrote a newer explicit decision to keep episode 4")
	}
}

func TestPlaybackUndoReplayKeepsInheritedDatesAndCannotReplaceLaterOccurrence(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "playback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	start, finish := "2026-01-01", "2026-01-12"
	before := database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, Repeats: 2, StartedAt: &start, FinishedAt: &finish}
	settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
	reservePlayback(t, db, "anilist", "failed-first", 1, at, before, settings)
	second := reservePlayback(t, db, "anilist", "absorbed-second", 2, at.Add(time.Hour), before, settings)
	if err := db.ConfirmPlaybackPlan(ctx, "absorbed-second"); err != nil {
		t.Fatal(err)
	}
	remote := before
	remote.Status, remote.Progress, remote.Rewatching = "REPEATING", 2, true
	remote.StartedAt, remote.FinishedAt = second.StartedAt, second.FinishedAt
	// The old episode 1 retry has already been invalidated; replay therefore
	// cannot rely on rebuilding its inherited fields from that predecessor.
	reservePlayback(t, db, "anilist", "failed-first", 1, at, remote, settings)
	if err := db.MarkEventUndone(ctx, "absorbed-second"); err != nil {
		t.Fatal(err)
	}
	if err := db.CopyPlaybackPlanForResync(ctx, "absorbed-second", "replay-second"); err != nil {
		t.Fatal(err)
	}
	observation, err := db.GetPlaybackObservation(ctx, "absorbed-second")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SavePlaybackObservation(ctx, "replay-second", observation); err != nil {
		t.Fatal(err)
	}
	replay := reservePlayback(t, db, "anilist", "replay-second", 2, at.Add(time.Hour), before, settings)
	if replay.Skip || replay.Status != "REPEATING" || replay.Rewatching == nil || !*replay.Rewatching || replay.StartedAt == nil || *replay.StartedAt != "2026-11-19" || replay.FinishedAt == nil || *replay.FinishedAt != "" || replay.Repeats != nil {
		t.Fatalf("explicit replay lost the absorbed episode 1 state: %+v", replay)
	}
	if err := db.ConfirmPlaybackPlan(ctx, "replay-second"); err != nil {
		t.Fatal(err)
	}
	reservePlayback(t, db, "anilist", "newer-third", 3, at.Add(2*time.Hour), remote, settings)
	if err := db.CopyPlaybackPlanForResync(ctx, "absorbed-second", "obsolete-replay"); !errors.Is(err, database.ErrPlaybackPlanConflict) {
		t.Fatalf("old explicit replay can overwrite a later occurrence: %v", err)
	}
}

func TestPlaybackReplayEnqueueFailureDoesNotLeaveAPlanOrCursor(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "playback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	before := database.TrackerState{Exists: true, Status: "CURRENT", Progress: 4}
	settings := model.SyncSettings{AutoRewatch: true}
	reservePlayback(t, db, "anilist", "ep5", 5, at, before, settings)
	if err := db.ConfirmPlaybackPlan(ctx, "ep5"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventUndone(ctx, "ep5"); err != nil {
		t.Fatal(err)
	}
	if err := db.CopyPlaybackPlanForResync(ctx, "ep5", "unqueued-replay"); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardPlaybackPlan(ctx, "unqueued-replay"); err != nil {
		t.Fatal(err)
	}
	if err := db.CopyPlaybackPlanForResync(ctx, "ep5", "successful-replay"); err != nil {
		t.Fatalf("failed enqueue blocked the next explicit retry: %v", err)
	}
	var cursors int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_playback_cursors`).Scan(&cursors); err != nil || cursors != 0 {
		t.Fatalf("unqueued replay reserved a cursor: %d %v", cursors, err)
	}
}

func TestPlaybackAnimeAndReadingWithSameCatalogIDRemainIndependent(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist"} {
		t.Run(tracker, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "playback.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
			settings := model.SyncSettings{AutoComplete: true, AutoRewatch: true}
			animeBefore := database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, Repeats: 2}
			reservePlayback(t, db, tracker, "anime-ep1", 1, at, animeBefore, settings)
			readingBefore := database.TrackerState{Exists: true, Status: "CURRENT", Progress: 4}
			reading := reservePlayback(t, db, tracker, "manga-chapter5", 5, at.Add(time.Hour), readingBefore, settings, true)
			if reading.Skip || reading.Status != "CURRENT" || reading.StartedAt != nil || reading.FinishedAt != nil || reading.Rewatching != nil || reading.Repeats != nil {
				t.Fatalf("manga inherited the unrelated anime rewatch: %+v", reading)
			}
			current, err := db.IsPlaybackPlanCurrent(ctx, "anime-ep1")
			if err != nil || !current {
				t.Fatalf("manga superseded the unrelated anime: %t %v", current, err)
			}
			target := "anilist:10"
			if tracker != "anilist" {
				target = "mal:10"
			}
			if err := db.SupersedePlaybackPlans(ctx, "viewer", tracker, target, true); err != nil {
				t.Fatal(err)
			}
			current, err = db.IsPlaybackPlanCurrent(ctx, "anime-ep1")
			if err != nil || !current {
				t.Fatalf("manual manga edit superseded the unrelated anime: %t %v", current, err)
			}
			current, err = db.IsPlaybackPlanCurrent(ctx, "manga-chapter5")
			if err != nil || current {
				t.Fatalf("manual manga edit did not supersede its own playback: %t %v", current, err)
			}
		})
	}
}
