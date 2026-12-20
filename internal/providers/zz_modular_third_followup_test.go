package providers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
)

type thirdRoundWriter struct{ url string }

func (m *thirdRoundWriter) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "third-writer", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}}}
}
func (m *thirdRoundWriter) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return m, nil
}
func (m *thirdRoundWriter) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *thirdRoundWriter) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url, nil)
	if err != nil {
		return contracts.SyncResult{}, err
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return contracts.SyncResult{}, err
	}
	resp.Body.Close()
	return contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: req.TargetMediaID}, nil
}

func TestAuditModularThirdKnownSnapshotConflictMustStopBeforeWrite(t *testing.T) {
	db := followupDB(t)
	ctx := context.Background()
	var writes atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writes.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer remote.Close()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	if err := d.Registry().RegisterTracker(&thirdRoundWriter{url: remote.URL}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "third-auth", UserID: "followup-user", Tracker: "third-writer", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "third-event", IdempotencyKey: "third-event", UserID: "followup-user", Tracker: "third-writer", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "third-writer:B", SeasonNumber: 1, EpisodeNumber: 1}
	if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: "third-writer:A", Before: database.TrackerState{Exists: true, Progress: 1}, After: database.TrackerState{Exists: true, Progress: 2}}); err != nil {
		t.Fatal(err)
	}
	err := d.Dispatch(ctx, item)
	t.Logf("requested_target=%s snapshot_target=third-writer:A remote_POSTs=%d dispatch_error=%v", item.TargetMediaID, writes.Load(), err)
	if err == nil {
		t.Error("known target mismatch must be rejected")
	}
	if writes.Load() != 0 {
		t.Error("snapshot conflict was checked only after mutating the other remote target")
	}
}
