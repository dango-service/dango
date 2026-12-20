package api

import (
	"sync"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/providers/builtin"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
	"github.com/dango-service/dango/internal/sync/bridge"
)

var (
	defaultUndoRegistryOnce sync.Once
	defaultUndoRegistry     *registry.ProviderRegistry
)

func (s *Server) isUndoSupported(tracker, mediaType string, snapshot *database.UndoSnapshot) bool {
	return undoSupportedWithRegistry(s.ProviderRegistry(), tracker, mediaType, snapshot)
}

// Only advertise actions for which the saved data describes a reversible write.
// A guessed count in an old history snapshot is not an episode/history identity.
func undoSnapshotSupported(tracker, mediaType string, snapshot *database.UndoSnapshot) bool {
	defaultUndoRegistryOnce.Do(func() {
		reg := registry.New()
		_, _ = builtin.RegisterBuiltinTrackers(reg, nil, nil, nil, nil, nil, nil, nil, nil)
		defaultUndoRegistry = reg
	})
	return undoSupportedWithRegistry(defaultUndoRegistry, tracker, mediaType, snapshot)
}

func undoSupportedWithRegistry(reg *registry.ProviderRegistry, tracker, mediaType string, snapshot *database.UndoSnapshot) bool {
	if snapshot == nil || snapshot.UndoneAt != nil || reg == nil {
		return false
	}
	mod, ok := reg.GetTracker(tracker)
	if !ok {
		return false
	}
	req := contracts.RestoreRequest{
		TargetMediaID: snapshot.TargetMediaID,
		MediaType:     mediaType,
		BeforeState:   bridge.TrackerStateToRemoteState(snapshot.Before),
		AfterState:    bridge.TrackerStateToRemoteState(snapshot.After),
	}
	if checker, ok := mod.(contracts.UndoSupportChecker); ok {
		return checker.IsUndoSupported(req)
	}
	return mod.Describe().Capabilities.SupportsUndo
}
