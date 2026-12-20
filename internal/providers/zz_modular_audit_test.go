package providers_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	jf "github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	plex "github.com/dango-service/dango/internal/providers/libraries/plex"
	trackersync "github.com/dango-service/dango/internal/sync"
)

type auditTracker struct {
	result contracts.SyncResult
	seen   contracts.SyncRequest
}

func (m *auditTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "audit-provider", Role: contracts.RoleTracker, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime}, SupportsProgress: true, SupportsRatings: true}}
}
func (m *auditTracker) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return m, nil
}
func (m *auditTracker) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *auditTracker) Execute(_ context.Context, r contracts.SyncRequest) (contracts.SyncResult, error) {
	m.seen = r
	return m.result, nil
}

func TestAuditModularDispatcherMustHonorNonSuccessResults(t *testing.T) {
	for _, status := range []contracts.SyncResultStatus{contracts.SyncNeedsReview, contracts.SyncDeferred, contracts.SyncNotSupported, contracts.SyncFailed, ""} {
		t.Run(string(status), func(t *testing.T) {
			d := trackersync.NewMultiDispatcher(nil, nil, nil, nil, nil, nil, nil)
			mod := &auditTracker{result: contracts.SyncResult{Status: status, NeedsReview: status == contracts.SyncNeedsReview, Message: "not applied"}}
			if err := d.Registry().RegisterTracker(mod); err != nil {
				t.Fatal(err)
			}
			err := d.Dispatch(context.Background(), &model.OutboxItem{ID: "event", UserID: "user", Tracker: "audit-provider", MediaType: "anime", EpisodeNumber: 8})
			t.Logf("provider_result=%q dispatch_error=%v", status, err)
			if err == nil {
				t.Error("the outbox interprets nil as completed; a non-success provider result must not be discarded")
			}
		})
	}
}

func TestAuditModularDispatcherMustPreserveRequestAndResolvedTarget(t *testing.T) {
	d := trackersync.NewMultiDispatcher(nil, nil, nil, nil, nil, nil, nil)
	mod := &auditTracker{result: contracts.SyncResult{Status: contracts.SyncApplied, RemoteID: "audit-provider:resolved-42"}}
	if err := d.Registry().RegisterTracker(mod); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "event", UserID: "user", Tracker: "audit-provider", MediaType: "anime", MediaItemID: "tvdb:475306", SeasonNumber: 1, EpisodeNumber: 8, TargetMediaID: "unmapped"}
	if err := d.Dispatch(context.Background(), item); err != nil {
		t.Fatal(err)
	}
	t.Logf("request_progress=%d episode=%d returned_target=%q retained_target=%q", mod.seen.Progress, mod.seen.EpisodeNumber, mod.result.RemoteID, item.TargetMediaID)
	if mod.seen.Progress != 8 {
		t.Error("the existing fake provider reads SyncRequest.Progress, but the adapter leaves it zero")
	}
	if item.TargetMediaID != mod.result.RemoteID {
		t.Error("the resolved native target is lost when SyncResult is discarded")
	}
}

func TestAuditModularDisabledBuiltinMustSuspendWithoutRetry(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, tracker := range []string{"anilist", "myanimelist", "trakt", "simkl"} {
		t.Run(tracker, func(t *testing.T) {
			if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker, UserID: "user", Tracker: tracker, ClientID: "fixture", IsEnabled: false, SyncAnime: true}); err != nil {
				t.Fatal(err)
			}
			d := trackersync.NewMultiDispatcher(db, nil, nil, nil, nil, nil, nil)
			err := d.Dispatch(ctx, &model.OutboxItem{ID: "event", UserID: "user", Tracker: tracker, MediaType: "anime", MediaItemID: "tvdb:100", SeasonNumber: 1, EpisodeNumber: 1})
			t.Logf("disabled=%s err=%v is_suspended=%t", tracker, err, errors.Is(err, contracts.ErrProviderSuspended))
			if !errors.Is(err, contracts.ErrProviderSuspended) {
				t.Error("a real disabled builtin must return the neutral suspension result, not an ordinary error that consumes retries")
			}
		})
	}
}

func TestAuditModularBuiltinLibrariesMustNotFabricateEmptySuccess(t *testing.T) {
	for _, module := range []contracts.LibraryModule{plex.NewModule(), jf.NewModule()} {
		t.Run(module.Describe().ID, func(t *testing.T) {
			var hits atomic.Int32
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if module.Describe().ID == "plex" {
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie","type":"movie","title":"Fixture","viewCount":1,"lastViewedAt":1760000000,"User":{"title":"profile","id":"1"}}]}}`)
				} else {
					fmt.Fprint(w, `{"Items":[{"Id":"movie","Type":"Movie","Name":"Fixture","UserData":{"Played":true,"LastPlayedDate":"2026-01-01T00:00:00Z"}}],"TotalRecordCount":1}`)
				}
			}))
			defer remote.Close()
			c, err := module.OpenConnection(context.Background(), contracts.ConnectionBinding{ServerURL: remote.URL, UserID: "user", ProfileID: "profile", Token: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			page, err := c.ReadObservations(context.Background(), contracts.ScanRequest{Trigger: "manual", Limit: 10})
			t.Logf("requests=%d observations=%d err=%v", hits.Load(), len(page.Observations), err)
			if err == nil && (hits.Load() == 0 || len(page.Observations) == 0) {
				t.Error("an available library module cannot claim successful empty data without reading the nonempty source; implement it or return explicit unsupported")
			}
		})
	}
}
