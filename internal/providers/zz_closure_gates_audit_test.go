package providers_test

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
)

type closureEligibilityModule struct{ opened, executed int }

func (m *closureEligibilityModule) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "closure-tracker", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}, SupportsProgress: true}}
}

type closureCountingTransport struct{ calls atomic.Int32 }

func (tr *closureCountingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	tr.calls.Add(1)
	return nil, errors.New("audit blocked unexpected account HTTP")
}

func TestAuditClosureBuiltinDisabledMediaMustNotUseAccountNetwork(t *testing.T) {
	db := followupDB(t)
	ctx := context.Background()
	key := []byte("01234567890123456789012345678901")
	token, err := crypto.Encrypt("fixture-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "closure-anilist", UserID: "followup-user", Tracker: "anilist", AccessToken: token, IsEnabled: true, SyncAnime: false}); err != nil {
		t.Fatal(err)
	}
	transport := &closureCountingTransport{}
	d := trackersync.NewMultiDispatcher(db, key, &http.Client{Transport: transport}, nil, nil, nil, nil)
	item := &model.OutboxItem{ID: "closure-existing", IdempotencyKey: "closure-existing", UserID: "followup-user", Tracker: "anilist", MediaType: "anime", MediaItemID: "anilist:910001", TargetMediaID: "anilist:910001", SeriesTitle: "Closure route fixture", SeasonNumber: 1, EpisodeNumber: 1}
	if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	err = d.Dispatch(ctx, item)
	t.Logf("builtin=anilist SyncAnime=false HTTP_requests=%d err=%v", transport.calls.Load(), err)
	if transport.calls.Load() != 0 {
		t.Error("already queued work still used a builtin account after its media route was disabled")
	}
	if !errors.Is(err, contracts.ErrProviderSuspended) {
		t.Error("disabled media route did not suspend builtin work")
	}
}
func (m *closureEligibilityModule) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	m.opened++
	return m, nil
}
func (m *closureEligibilityModule) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *closureEligibilityModule) Execute(context.Context, contracts.SyncRequest) (contracts.SyncResult, error) {
	m.executed++
	return contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: "closure-tracker:42"}, nil
}

func TestAuditClosureTrackerEligibilityMustPrecedeAccountOpening(t *testing.T) {
	for _, scenario := range []string{"no_account", "anime_route_disabled"} {
		t.Run(scenario, func(t *testing.T) {
			db := followupDB(t)
			ctx := context.Background()
			module := &closureEligibilityModule{}
			d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
			if err := d.Registry().RegisterTracker(module); err != nil {
				t.Fatal(err)
			}
			if scenario == "anime_route_disabled" {
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "closure-auth", UserID: "followup-user", Tracker: "closure-tracker", ClientID: "fixture", IsEnabled: true, SyncAnime: false}); err != nil {
					t.Fatal(err)
				}
			}
			item := &model.OutboxItem{ID: "closure-event", IdempotencyKey: "closure-event", UserID: "followup-user", Tracker: "closure-tracker", MediaType: "anime", MediaItemID: "tvdb:100", TargetMediaID: "closure-tracker:42", SeasonNumber: 1, EpisodeNumber: 1}
			if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			err := d.Dispatch(ctx, item)
			t.Logf("scenario=%s opened_accounts=%d execute_calls=%d err=%v", scenario, module.opened, module.executed, err)
			if module.opened != 0 || module.executed != 0 {
				t.Error("a registered but unconfigured or operation-disabled tracker received account work")
			}
			if !errors.Is(err, contracts.ErrProviderSuspended) {
				t.Error("noneligible queued work must remain suspended rather than be completed or consume retries")
			}
		})
	}
}
