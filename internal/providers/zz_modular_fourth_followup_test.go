package providers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
)

type fourthResolvingWriter struct{ url string }

func (m *fourthResolvingWriter) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "fourth-writer", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}}}
}
func (m *fourthResolvingWriter) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return m, nil
}
func (m *fourthResolvingWriter) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *fourthResolvingWriter) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	target := req.TargetMediaID
	if target == "" {
		target = "fourth-writer:B"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url+"?target="+url.QueryEscape(target), nil)
	if err != nil {
		return contracts.SyncResult{}, err
	}
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		return contracts.SyncResult{}, err
	}
	resp.Body.Close()
	return contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: target}, nil
}

func TestAuditModularFourthSnapshotMustConstrainUnresolvedRetryBeforeWrite(t *testing.T) {
	db := followupDB(t)
	ctx := context.Background()
	var wrongWrites atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Get("target") == "fourth-writer:B" {
			wrongWrites.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer remote.Close()
	d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
	if err := d.Registry().RegisterTracker(&fourthResolvingWriter{url: remote.URL}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "fourth-auth", UserID: "followup-user", Tracker: "fourth-writer", ClientID: "fixture", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "fourth-event", IdempotencyKey: "fourth-event", UserID: "followup-user", Tracker: "fourth-writer", MediaType: "anime", MediaItemID: "tvdb:100", SeasonNumber: 1, EpisodeNumber: 1}
	if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: "fourth-writer:A", Before: database.TrackerState{Exists: true, Progress: 1}, After: database.TrackerState{Exists: true, Progress: 2}}); err != nil {
		t.Fatal(err)
	}
	err := d.Dispatch(ctx, item)
	t.Logf("initial_target=empty snapshot_target=fourth-writer:A POSTs_to_B=%d dispatch_error=%v", wrongWrites.Load(), err)
	if wrongWrites.Load() != 0 {
		t.Error("snapshot target must be pinned or unresolved retry refused before module resolves and writes another target")
	}
}
