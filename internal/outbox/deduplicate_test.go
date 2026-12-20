package outbox_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

type duplicateFixture struct {
	db       *database.DB
	raw      *sql.DB
	repo     *outbox.Repository
	userID   string
	at       time.Time
	sequence int
}

func TestExactDuplicateCleanupPreservesDistinctHistoricalBatches(t *testing.T) {
	f := newDuplicateFixture(t)
	ctx := context.Background()
	observation := f.occurrence(t, f.userID, "source", "e6", "season-marker", f.at)
	observation.Historical = true
	for index, first := range []int{1, 2} {
		id := []string{"batch-one-six", "batch-two-six"}[index]
		f.insert(t, id, observation, func(item *model.OutboxItem) {
			item.Tracker = "trakt"
			item.MediaType = "show"
			item.TargetMediaID = "trakt:100"
		})
		if err := f.db.SaveHistoryBatch(ctx, id, []model.HistoryEpisode{{Season: 1, Number: first, WatchedAt: &f.at}, {Season: 1, Number: 6, WatchedAt: &f.at}}); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := f.repo.RemoveExactPendingDuplicates(ctx, f.userID)
	if err != nil || removed != 0 || !f.exists(t, "sync_outbox", "batch-one-six") || !f.exists(t, "sync_outbox", "batch-two-six") {
		t.Fatalf("cleanup lost different played sets sharing the same parent episode: removed=%d err=%v", removed, err)
	}
}

func newDuplicateFixture(t *testing.T) *duplicateFixture {
	t.Helper()
	db, raw, userID := setupTestDB(t)
	return &duplicateFixture{db: db, raw: raw, repo: outbox.NewRepository(raw), userID: userID,
		at: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
}

func (f *duplicateFixture) occurrence(t *testing.T, userID, connection, item, session string, at time.Time) *model.PlaybackObservation {
	t.Helper()
	observation, err := f.db.ObserveSourcePlayback(context.Background(), "plex", userID, connection, item, session, at, 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return observation
}

// These rows represent copies already stored by an older producer whose
// idempotency keys contained a new UUID on every scan. Bypass Enqueue so its
// current coalescing rules cannot conceal the cleanup's behavior.
func (f *duplicateFixture) insert(t *testing.T, id string, observation *model.PlaybackObservation, mutate func(*model.OutboxItem)) *model.OutboxItem {
	t.Helper()
	item := &model.OutboxItem{ID: id, IdempotencyKey: "legacy-random-uuid:" + id, UserID: f.userID,
		Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "anilist:10",
		SeriesTitle: "Same source play", SeasonNumber: 1, EpisodeNumber: 6, Status: "pending", MaxRetries: 5,
		CreatedAt: f.at.Add(time.Duration(f.sequence) * time.Second), UpdatedAt: f.at}
	f.sequence++
	if mutate != nil {
		mutate(item)
	}
	if err := f.db.SavePlaybackObservation(context.Background(), item.ID, observation); err != nil {
		t.Fatal(err)
	}
	boolInt := func(value bool) int {
		if value {
			return 1
		}
		return 0
	}
	_, err := f.raw.ExecContext(context.Background(), `INSERT INTO sync_outbox
		(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,
		 season_number,episode_number,volume_number,completion_check_required,season_fully_watched,
		 status,retry_count,max_retries,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		item.ID, item.IdempotencyKey, item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.TargetMediaID, item.SeriesTitle,
		item.SeasonNumber, item.EpisodeNumber, item.VolumeNumber, boolInt(item.CompletionCheckRequired), boolInt(item.SeasonFullyWatched),
		item.Status, item.RetryCount, item.MaxRetries, item.CreatedAt, item.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func (f *duplicateFixture) exists(t *testing.T, table, id string) bool {
	t.Helper()
	if table != "sync_outbox" && table != "sync_timeline" {
		t.Fatalf("unexpected table %q", table)
	}
	var exists bool
	if err := f.raw.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id = ?)`, id).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestRemoveExactPendingDuplicatesUsesDurableSourceOccurrence(t *testing.T) {
	f := newDuplicateFixture(t)
	first := f.occurrence(t, f.userID, "plex-connection", "episode-6", "session-a", f.at)
	replayed := f.occurrence(t, f.userID, "plex-connection", "episode-6", "session-a", f.at.Add(time.Minute))
	if replayed.SourceKey != first.SourceKey || !replayed.WatchedAt.Equal(*first.WatchedAt) {
		t.Fatal("fixture did not resolve the same durable playback occurrence")
	}
	original := f.insert(t, "original", first, nil)
	copyA := f.insert(t, "copy-a", replayed, nil)
	copyB := f.insert(t, "copy-b", first, nil)
	if original.IdempotencyKey == copyA.IdempotencyKey || copyA.IdempotencyKey == copyB.IdempotencyKey {
		t.Fatal("fixture must reproduce distinct legacy UUID idempotency keys")
	}
	removed, err := f.repo.RemoveExactPendingDuplicates(context.Background(), f.userID)
	if err != nil || removed != 2 {
		t.Fatalf("removed=%d want=2 err=%v", removed, err)
	}
	if !f.exists(t, "sync_outbox", original.ID) || f.exists(t, "sync_outbox", copyA.ID) || f.exists(t, "sync_outbox", copyB.ID) {
		t.Fatal("cleanup did not retain exactly one canonical pending request")
	}
	removed, err = f.repo.RemoveExactPendingDuplicates(context.Background(), f.userID)
	if err != nil || removed != 0 {
		t.Fatalf("a second cleanup changed the surviving request: removed=%d err=%v", removed, err)
	}
}

func TestRemoveExactPendingDuplicatesPreservesDistinctRequests(t *testing.T) {
	for _, dimension := range []string{"tracker", "user", "destination", "season", "episode", "media item", "source connection", "source item", "source session", "source date", "observation date", "historical evidence", "volume", "completion check", "season completion", "manual edit", "missing date"} {
		t.Run(dimension, func(t *testing.T) {
			f := newDuplicateFixture(t)
			observation := f.occurrence(t, f.userID, "connection-a", "episode-6", "session-a", f.at)
			original := f.insert(t, "original", observation, nil)
			otherObservation := observation
			otherUser := f.userID
			if dimension == "user" {
				otherUser = "different-viewer"
				if err := f.db.CreateUser(context.Background(), &model.User{ID: otherUser, Username: otherUser, Role: "member", Enabled: true}); err != nil {
					t.Fatal(err)
				}
				otherObservation = f.occurrence(t, otherUser, "connection-a", "episode-6", "session-a", f.at)
			}
			switch dimension {
			case "source connection":
				otherObservation = f.occurrence(t, f.userID, "connection-b", "episode-6", "session-a", f.at)
			case "source item":
				otherObservation = f.occurrence(t, f.userID, "connection-a", "different-source-item", "session-a", f.at)
			case "source session":
				otherObservation = f.occurrence(t, f.userID, "connection-a", "episode-6", "session-b", f.at)
			case "source date":
				// A server can recycle a session ID on a later day.
				otherObservation = f.occurrence(t, f.userID, "connection-a", "episode-6", "session-a", f.at.Add(24*time.Hour))
			case "observation date":
				at := f.at.Add(time.Minute)
				otherObservation = &model.PlaybackObservation{SourceKey: observation.SourceKey, WatchedAt: &at}
			case "historical evidence":
				otherObservation = &model.PlaybackObservation{SourceKey: observation.SourceKey, WatchedAt: observation.WatchedAt, Historical: true}
			case "missing date":
				otherObservation = &model.PlaybackObservation{SourceKey: observation.SourceKey}
			}
			other := f.insert(t, "independent", otherObservation, func(item *model.OutboxItem) {
				switch dimension {
				case "tracker":
					item.Tracker = "myanimelist"
				case "user":
					item.UserID = otherUser
				case "destination":
					item.TargetMediaID = "anilist:11"
				case "season":
					item.SeasonNumber = 2
				case "episode":
					item.EpisodeNumber = 7
				case "media item":
					item.MediaItemID = "tvdb:101"
				case "volume":
					volume := 2
					item.VolumeNumber = &volume
				case "completion check":
					item.CompletionCheckRequired = true
				case "season completion":
					item.SeasonFullyWatched = true
				case "manual edit":
					item.MediaType = "edit_anime"
				}
			})
			removed, err := f.repo.RemoveExactPendingDuplicates(context.Background(), f.userID)
			if err != nil || removed != 0 || !f.exists(t, "sync_outbox", original.ID) || !f.exists(t, "sync_outbox", other.ID) {
				t.Fatalf("independent %s was collapsed: removed=%d err=%v", dimension, removed, err)
			}
		})
	}
}

func TestRemoveExactPendingDuplicatesKeepsAttemptedOrSnapshottedRequest(t *testing.T) {
	for _, protected := range []string{"retry", "snapshot", "processing", "completed"} {
		t.Run(protected, func(t *testing.T) {
			f := newDuplicateFixture(t)
			observation := f.occurrence(t, f.userID, "connection", "episode", "session", f.at)
			unattempted := f.insert(t, "older-unattempted-copy", observation, nil)
			canonical := f.insert(t, "newer-protected-request", observation, func(item *model.OutboxItem) {
				if protected == "retry" {
					item.RetryCount = 1
				}
				if protected == "processing" {
					item.Status = "processing"
				}
				if protected == "completed" {
					item.Status = "completed"
				}
			})
			if protected == "snapshot" {
				if err := f.db.SaveUndoSnapshot(context.Background(), database.UndoSnapshot{EventID: canonical.ID, TargetMediaID: canonical.TargetMediaID,
					Before: database.TrackerState{Exists: true, Progress: 5}, After: database.TrackerState{Exists: true, Progress: 6}}); err != nil {
					t.Fatal(err)
				}
			}
			removed, err := f.repo.RemoveExactPendingDuplicates(context.Background(), f.userID)
			if err != nil || removed != 1 {
				t.Fatalf("the protected %s request should be canonical: removed=%d err=%v", protected, removed, err)
			}
			if !f.exists(t, "sync_outbox", canonical.ID) || f.exists(t, "sync_outbox", unattempted.ID) {
				t.Fatalf("cleanup removed the %s request or kept its safe duplicate", protected)
			}
			if protected == "snapshot" {
				snapshot, err := f.db.GetUndoSnapshot(context.Background(), canonical.ID)
				if err != nil || snapshot == nil {
					t.Fatalf("cleanup lost Undo history: %+v %v", snapshot, err)
				}
			}
		})
	}
}

func TestRemoveExactPendingDuplicatesNeverDeletesTwoProtectedRequests(t *testing.T) {
	f := newDuplicateFixture(t)
	observation := f.occurrence(t, f.userID, "connection", "episode", "session", f.at)
	retry := f.insert(t, "retry", observation, func(item *model.OutboxItem) { item.RetryCount = 1 })
	snapshotted := f.insert(t, "snapshotted", observation, nil)
	if err := f.db.SaveUndoSnapshot(context.Background(), database.UndoSnapshot{EventID: snapshotted.ID, TargetMediaID: snapshotted.TargetMediaID}); err != nil {
		t.Fatal(err)
	}
	removed, err := f.repo.RemoveExactPendingDuplicates(context.Background(), f.userID)
	if err != nil || removed != 0 || !f.exists(t, "sync_outbox", retry.ID) || !f.exists(t, "sync_outbox", snapshotted.ID) {
		t.Fatalf("cleanup removed a possibly applied request: removed=%d err=%v", removed, err)
	}
}

func TestRemoveExactPendingDuplicatesKeepsCompletedTimelineAfterPruning(t *testing.T) {
	for _, prune := range []bool{false, true} {
		name := "completed queue and timeline"
		if prune {
			name = "pruned queue with durable timeline"
		}
		t.Run(name, func(t *testing.T) {
			f := newDuplicateFixture(t)
			ctx := context.Background()
			observation := f.occurrence(t, f.userID, "connection", "episode", "session", f.at)
			canonical := f.insert(t, "completed", observation, nil)
			if err := f.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: canonical.ID, TargetMediaID: canonical.TargetMediaID,
				Before: database.TrackerState{Exists: true, Progress: 5}, After: database.TrackerState{Exists: true, Progress: 6}}); err != nil {
				t.Fatal(err)
			}
			if err := f.repo.MarkCompleted(ctx, canonical.ID); err != nil {
				t.Fatal(err)
			}
			if prune {
				if count, err := f.repo.PruneByStatus(ctx, f.userID, "completed", time.Now().Add(time.Hour)); err != nil || count != 1 {
					t.Fatalf("prune count=%d err=%v", count, err)
				}
			}
			pending := f.insert(t, "newly-queued-pending-copy", observation, nil)
			removed, err := f.repo.RemoveExactPendingDuplicates(ctx, f.userID)
			if err != nil || removed != 1 || f.exists(t, "sync_outbox", pending.ID) || !f.exists(t, "sync_timeline", canonical.ID) {
				t.Fatalf("completed history did not consume its pending copy: removed=%d err=%v", removed, err)
			}
			if got := f.exists(t, "sync_outbox", canonical.ID); got == prune {
				t.Fatalf("cleanup changed the canonical queue row after prune=%v", prune)
			}
			snapshot, err := f.db.GetUndoSnapshot(ctx, canonical.ID)
			if err != nil || snapshot == nil || snapshot.After.Progress != 6 {
				t.Fatalf("completed Undo state was not preserved: %+v %v", snapshot, err)
			}
		})
	}
}
