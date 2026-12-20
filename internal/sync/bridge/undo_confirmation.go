package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/providers/contracts"
)

type UndoConflict struct {
	Confirmation string
	Current      database.TrackerState
	Before       database.TrackerState
}

func (e *UndoConflict) Error() string {
	return "The tracker changed after this synchronization. Confirm restoration of the saved previous state."
}

func UndoConfirmation(req contracts.RestoreRequest, current database.TrackerState) *UndoConflict {
	raw, _ := json.Marshal(struct {
		Event   string
		Target  string
		Current database.TrackerState
	}{req.EventID, req.TargetMediaID, current})
	sum := sha256.Sum256(raw)
	return &UndoConflict{Confirmation: hex.EncodeToString(sum[:]), Current: current, Before: RemoteStateToTrackerState(req.BeforeState)}
}

// Confirmation is bound to the latest authenticated tracker read. A second
// change requires a new confirmation before any mutation.
func ApplyUndoConfirmation(req contracts.RestoreRequest, snapshot *database.UndoSnapshot, current database.TrackerState) error {
	if req.Confirmation == "" {
		return nil
	}
	conflict := UndoConfirmation(req, current)
	if req.Confirmation != conflict.Confirmation {
		return conflict
	}
	if !current.Exists {
		return errors.New("The tracker entry no longer exists")
	}
	current.PlaybackFields = append([]string(nil), snapshot.After.PlaybackFields...)
	snapshot.After = current
	return nil
}
