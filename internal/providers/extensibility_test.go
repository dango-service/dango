package providers_test

import (
	"context"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	trackersync "github.com/dango-service/dango/internal/sync"
)

// --- Custom Tracker Implementation: FakeKitsu ---

type FakeKitsuModule struct {
	dispatchedCount int
	restoredCount   int
	shouldSuspend   bool
}

func (m *FakeKitsuModule) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "kitsu",
		Role:        contracts.RoleTracker,
		DisplayName: "Kitsu",
		Aliases:     []string{"kitsu-io"},
		Description: "Social anime and manga discovery platform",
		WebsiteURL:  "https://kitsu.io",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:       []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeManga},
			AuthFlows:        []contracts.AuthFlow{contracts.AuthFlowOAuthCode},
			SupportsScrobble: true,
			SupportsProgress: true,
			SupportsRatings:  true,
			SupportsUndo:     true,
		},
	}
}

func (m *FakeKitsuModule) OpenAccount(ctx context.Context, binding contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return &FakeKitsuAccount{module: m, binding: binding}, nil
}

type FakeKitsuAccount struct {
	module  *FakeKitsuModule
	binding contracts.AccountBinding
}

func (a *FakeKitsuAccount) Descriptor() contracts.ProviderDescriptor {
	return a.module.Describe()
}

func (a *FakeKitsuAccount) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if a.module.shouldSuspend {
		return contracts.SyncResult{Status: contracts.SyncDeferred}, contracts.ErrProviderSuspended
	}
	a.module.dispatchedCount++
	return contracts.SyncResult{
		Status:   contracts.SyncApplied,
		RemoteID: "kitsu:entry-42",
		RemoteState: &contracts.RemoteState{
			Exists:   true,
			Progress: req.Progress,
			Status:   "current",
		},
	}, nil
}

func (a *FakeKitsuAccount) Restore(ctx context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	a.module.restoredCount++
	return contracts.RestoreResult{
		Success:       true,
		RestoredState: req.BeforeState,
		Message:       "kitsu progress rolled back",
	}, nil
}

// --- Custom Library Implementation: FakeExternalLibrary ---

type FakeExternalLibraryModule struct {
	scanCount int
}

func (m *FakeExternalLibraryModule) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "future-library",
		Role:        contracts.RoleLibrary,
		DisplayName: "Future Library",
		Aliases:     []string{"future-library-alias"},
		Description: "Independent test library",
		WebsiteURL:  "https://github.com/Silo-Server/silo-server",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:       []contracts.MediaType{contracts.MediaTypeShow, contracts.MediaTypeMovie, contracts.MediaTypeAnime},
			AuthFlows:        []contracts.AuthFlow{contracts.AuthFlowOAuthDevice},
			SupportsScrobble: true,
		},
	}
}

func (m *FakeExternalLibraryModule) OpenConnection(ctx context.Context, binding contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return &FakeExternalLibraryConnection{module: m, binding: binding}, nil
}

type FakeExternalLibraryConnection struct {
	module  *FakeExternalLibraryModule
	binding contracts.ConnectionBinding
}

func (c *FakeExternalLibraryConnection) Descriptor() contracts.ProviderDescriptor {
	return c.module.Describe()
}

func (c *FakeExternalLibraryConnection) ReadObservations(ctx context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	c.module.scanCount++
	now := time.Now().UTC()
	return contracts.ObservationPage{
		Observations: []model.PlaybackObservation{
			{
				SourceKey:  "future-library://frieren-ep28",
				WatchedAt:  &now,
				Historical: false,
			},
		},
		HasMore: false,
	}, nil
}

// --- Extensibility Verification Suite ---

func TestExtensibility_AddCustomProvidersWithoutModifyingCore(t *testing.T) {
	ctx := context.Background()

	// 1. Instantiate MultiDispatcher (which hosts an internal ProviderRegistry)
	dispatcher := trackersync.NewMultiDispatcher(nil, []byte("01234567890123456789012345678901"), nil, nil, nil, nil, nil)
	reg := dispatcher.Registry()
	baseDescriptorCount := len(reg.AllDescriptors())

	// 2. Register new Tracker (Kitsu) dynamically
	kitsuMod := &FakeKitsuModule{}
	if err := reg.RegisterTracker(kitsuMod); err != nil {
		t.Fatalf("failed to register FakeKitsu tracker: %v", err)
	}

	// 3. Register a future library dynamically; Silo is now a built-in provider.
	externalMod := &FakeExternalLibraryModule{}
	if err := reg.RegisterLibrary(externalMod); err != nil {
		t.Fatalf("failed to register FakeExternalLibrary library: %v", err)
	}

	// 4. Verify alias resolution works for both new providers
	resolvedTracker, ok := reg.ResolveTrackerID("kitsu-io")
	if !ok || resolvedTracker != "kitsu" {
		t.Errorf("expected kitsu-io alias to resolve to kitsu, got %q (%v)", resolvedTracker, ok)
	}

	resolvedLibrary, ok := reg.ResolveLibraryID("future-library-alias")
	if !ok || resolvedLibrary != "future-library" {
		t.Errorf("expected future-library-alias alias to resolve to silo, got %q (%v)", resolvedLibrary, ok)
	}

	// 5. Verify MultiDispatcher routes outbox items for the new tracker without switch modifications
	item := &model.OutboxItem{
		ID:            "evt-kitsu-1",
		UserID:        "user-1",
		Tracker:       "kitsu-io", // using alias
		MediaType:     "anime",
		SeriesTitle:   "Frieren",
		SeasonNumber:  1,
		EpisodeNumber: 28,
		TargetMediaID: "kitsu:12345",
	}

	if err := dispatcher.Dispatch(ctx, item); err != nil {
		t.Fatalf("MultiDispatcher failed to dispatch item for new tracker: %v", err)
	}
	if kitsuMod.dispatchedCount != 1 {
		t.Errorf("expected FakeKitsu dispatchedCount=1, got %d", kitsuMod.dispatchedCount)
	}

	// 6. Verify UndoRestorer works through the tracker account contract
	account, err := kitsuMod.OpenAccount(ctx, contracts.AccountBinding{UserID: "user-1", Provider: "kitsu"})
	if err != nil {
		t.Fatalf("OpenAccount failed: %v", err)
	}
	restorer, ok := account.(contracts.UndoRestorer)
	if !ok {
		t.Fatalf("expected FakeKitsuAccount to implement contracts.UndoRestorer")
	}

	restoreRes, err := restorer.Restore(ctx, contracts.RestoreRequest{
		EventID:       item.ID,
		UserID:        item.UserID,
		TargetMediaID: item.TargetMediaID,
		BeforeState:   &contracts.RemoteState{Exists: true, Progress: 27},
	})
	if err != nil || !restoreRes.Success {
		t.Fatalf("Restore failed: res=%+v err=%v", restoreRes, err)
	}
	if kitsuMod.restoredCount != 1 {
		t.Errorf("expected restoredCount=1, got %d", kitsuMod.restoredCount)
	}

	// 7. Verify suspension handling (contracts.ErrProviderSuspended)
	kitsuMod.shouldSuspend = true
	suspendErr := dispatcher.Dispatch(ctx, item)
	if suspendErr == nil || suspendErr != contracts.ErrProviderSuspended {
		t.Errorf("expected ErrProviderSuspended, got %v", suspendErr)
	}

	// 8. Verify library scanning through connection contract
	conn, err := externalMod.OpenConnection(ctx, contracts.ConnectionBinding{
		ServerURL: "http://silo.local:8096",
		Token:     "dummy-token",
	})
	if err != nil {
		t.Fatalf("OpenConnection failed: %v", err)
	}

	obsPage, err := conn.ReadObservations(ctx, contracts.ScanRequest{Trigger: "manual", Since: time.Now().Add(-1 * time.Hour)})
	if err != nil {
		t.Fatalf("ReadObservations failed: %v", err)
	}
	if len(obsPage.Observations) != 1 || obsPage.Observations[0].SourceKey != "future-library://frieren-ep28" {
		t.Errorf("unexpected observations from FakeExternalLibrary: %+v", obsPage)
	}
	if externalMod.scanCount != 1 {
		t.Errorf("expected silo scanCount=1, got %d", externalMod.scanCount)
	}

	// 9. Verify AllDescriptors reflects both builtins and dynamic providers
	all := reg.AllDescriptors()
	// Adding two custom providers must preserve every built-in descriptor.
	if len(all) != baseDescriptorCount+2 {
		t.Errorf("got %d total descriptors, want %d after adding two custom providers", len(all), baseDescriptorCount+2)
	}
}
