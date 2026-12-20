package providers_test

import (
	"context"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
)

func TestAuditModularSecondResolvedTargetMustBeDurableAndMatchSnapshot(t *testing.T) {
	for _, scenario := range []string{"write_failure", "different_snapshot_target"} {
		t.Run(scenario, func(t *testing.T) {
			db := followupDB(t)
			ctx := context.Background()
			d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
			mod := &auditTracker{result: contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: "audit-provider:new"}}
			if err := d.Registry().RegisterTracker(mod); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "second-auth", UserID: "followup-user", Tracker: "audit-provider", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
				t.Fatal(err)
			}
			item := &model.OutboxItem{ID: "second-target", IdempotencyKey: "second-target", UserID: "followup-user", Tracker: "audit-provider", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "audit-provider:old", SeasonNumber: 1, EpisodeNumber: 1}
			repo := outbox.NewRepository(db.SQLDB())
			if err := repo.Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			if scenario == "write_failure" {
				if _, err := db.SQLDB().Exec(`CREATE TRIGGER reject_target BEFORE UPDATE OF target_media_id ON sync_outbox BEGIN SELECT RAISE(ABORT, 'audit target write denied'); END`); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: database.TrackerState{Exists: true, Progress: 1}, After: database.TrackerState{Exists: true, Progress: 2}}); err != nil {
					t.Fatal(err)
				}
			}
			err := d.Dispatch(ctx, item)
			stored, readErr := db.GetOutboxItemByID(ctx, item.ID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			snapshot, snapshotErr := db.GetUndoSnapshot(ctx, item.ID)
			if snapshotErr != nil {
				t.Fatal(snapshotErr)
			}
			t.Logf("scenario=%s dispatch_error=%v persisted_target=%s snapshot=%+v provider_execute_called=%t", scenario, err, stored.TargetMediaID, snapshot, mod.seen.EventID != "")
			if err == nil {
				t.Error("target persistence failure or frozen snapshot mismatch must stop success confirmation")
			}
			if scenario == "different_snapshot_target" && stored.TargetMediaID != snapshot.TargetMediaID {
				t.Error("durable target was changed while an immutable Undo snapshot still identifies another target")
			}
		})
	}
}
