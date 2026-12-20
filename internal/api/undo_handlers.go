package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	"github.com/google/uuid"
)

// Undo restores only the tracker fields Dango wrote. An event without a before
// snapshot is intentionally not reversible: guessing from the local timeline
// could overwrite progress made directly on a tracker.
func (s *Server) handleEventUndo(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	it, err := s.db.GetOutboxItemByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load event")
		return
	}
	if it == nil {
		writeError(w, http.StatusNotFound, "Event not found")
		return
	}
	if u.Role != "admin" && it.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}
	snapshot, err := s.db.GetUndoSnapshot(r.Context(), it.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load undo state")
		return
	}
	if snapshot != nil && snapshot.UndoBlockedBy != "" {
		writeError(w, http.StatusConflict, "This synchronization can no longer be undone because an earlier change for this title and tracker was restored")
		return
	}
	if it.Status != "completed" {
		writeError(w, http.StatusConflict, "Only completed syncs can be undone")
		return
	}
	if snapshot == nil {
		writeError(w, http.StatusConflict, "This older sync has no saved tracker state and cannot be safely undone")
		return
	}
	if snapshot.UndoneAt != nil {
		writeError(w, http.StatusConflict, "This sync was already undone")
		return
	}
	var undoReq struct {
		Confirmation string `json:"confirmation"`
	}
	if r.Body != nil && r.Body != http.NoBody {
		var raw bytes.Buffer
		if _, readErr := io.Copy(&raw, io.LimitReader(r.Body, 4096)); readErr == nil && len(bytes.TrimSpace(raw.Bytes())) > 0 {
			if decErr := json.Unmarshal(raw.Bytes(), &undoReq); decErr != nil {
				writeError(w, http.StatusBadRequest, "Invalid JSON payload")
				return
			}
		}
	}
	if s.outboxEngine != nil && s.outboxEngine.IsDryRun() {
		writeError(w, http.StatusConflict, "Disable dry run before undoing a tracker change")
		return
	}
	ctx := r.Context()
	var restoredFrom []database.TrackerState
	videoFormat, err := s.db.GetVideoFormat(ctx, it.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load original video format")
		return
	}
	rating := strings.HasPrefix(it.MediaType, "rate_")
	if rating {
		s.ratingsMu.Lock()
		defer s.ratingsMu.Unlock()
		if err := s.db.CanRestoreLibraryRating(ctx, it.ID, it.UserID); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
	}
	if strings.HasPrefix(it.MediaType, "edit_") {
		if err := s.db.CanRestoreManualLibraryState(ctx, it.ID, it.UserID, it.EpisodeNumber); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
	}
	if reg := s.ProviderRegistry(); reg == nil {
		writeError(w, http.StatusConflict, "Undo is not available for this tracker")
		return
	} else {
		trackerMod, ok := reg.GetTracker(it.Tracker)
		if !ok {
			writeError(w, http.StatusConflict, "Undo is not available for this tracker")
			return
		}
		desc := trackerMod.Describe()
		binding, bindErr := s.buildTrackerAccountBinding(ctx, desc.ID, it.Tracker, it.UserID)
		if bindErr != nil {
			err = bindErr
		} else {
			var restorer contracts.UndoRestorer
			if r, ok := trackerMod.(contracts.UndoRestorer); ok {
				restorer = r
			} else {
				acc, openErr := trackerMod.OpenAccount(ctx, binding)
				if openErr != nil {
					err = openErr
				} else if r, ok := acc.(contracts.UndoRestorer); ok {
					restorer = r
				}
			}
			if err == nil && restorer == nil {
				writeError(w, http.StatusConflict, "Undo is not available for this tracker")
				return
			}
			if err == nil && restorer != nil {
				req := contracts.RestoreRequest{
					Confirmation:  strings.TrimSpace(undoReq.Confirmation),
					EventID:       it.ID,
					UserID:        it.UserID,
					TargetMediaID: snapshot.TargetMediaID,
					MediaType:     it.MediaType,
					VideoFormat:   videoFormat,
					SeasonNumber:  it.SeasonNumber,
					EpisodeNumber: it.EpisodeNumber,
					BeforeState:   bridge.TrackerStateToRemoteState(snapshot.Before),
					AfterState:    bridge.TrackerStateToRemoteState(snapshot.After),
				}
				res, rErr := restorer.Restore(ctx, req)
				if rErr != nil {
					err = rErr
				} else if res.Success && undoReq.Confirmation != "" && res.PreviousState != nil {
					restoredFrom = []database.TrackerState{bridge.RemoteStateToTrackerState(res.PreviousState)}
				} else if !res.Success {
					msg := res.Message
					if msg == "" {
						msg = "undo restore failed on tracker"
					}
					err = errors.New(msg)
				}
			}
		}
	}
	if err != nil {
		var conflict *bridge.UndoConflict
		if errors.As(err, &conflict) {
			s.Log("INFO", fmt.Sprintf("Undo confirmation required tracker=%s event=%s", it.Tracker, it.ID))
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":                 conflict.Error(),
				"requires_confirmation": true,
				"confirmation":          conflict.Confirmation,
				"current_state":         conflict.Current,
				"before_state":          conflict.Before,
			})
			return
		}
		s.Log("WARN", fmt.Sprintf("Undo refused tracker=%s event=%s: %v", it.Tracker, it.ID, err))
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err := s.db.MarkEventUndone(ctx, it.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "Tracker was restored, but Dango could not record the undo; do not retry until you inspect its state")
		return
	}
	if !rating && !strings.HasPrefix(it.MediaType, "edit_") {
		if err := s.db.RestoreLibraryPlaybackFields(ctx, it.UserID, it.ID, restoredFrom...); err != nil {
			writeError(w, http.StatusInternalServerError, "Tracker was restored, but the local playback state could not be restored")
			return
		}
	}
	if strings.HasPrefix(it.MediaType, "edit_") {
		allUndone, err := s.db.ManualCorrectionGroupUndone(ctx, it.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Tracker was restored, but Dango could not check the local correction group")
			return
		}
		if allUndone {
			if err := s.db.RestoreManualLibraryState(ctx, it.ID, it.UserID, it.EpisodeNumber); err != nil {
				writeError(w, http.StatusInternalServerError, "Tracker was restored, but the local library could not be restored; inspect its state before retrying")
				return
			}
		}
	}
	if rating {
		allUndone, err := s.db.LibraryRatingGroupUndone(ctx, it.ID)
		if err == nil && allUndone {
			err = s.db.RestoreLibraryRating(ctx, it.ID, it.UserID)
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Tracker rating was restored, but the local library rating could not be restored")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "undone", "tracker": it.Tracker, "target_media_id": snapshot.TargetMediaID})
}

func (s *Server) handleEventResync(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	it, err := s.db.GetOutboxItemByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load event")
		return
	}
	if it == nil {
		writeError(w, http.StatusNotFound, "Event not found")
		return
	}
	if u.Role != "admin" && it.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}
	if it.Status != "undone" {
		writeError(w, http.StatusConflict, "Only undone events can be synchronized again")
		return
	}
	if strings.HasPrefix(it.MediaType, "edit_") || strings.HasPrefix(it.MediaType, "rate_") {
		writeError(w, http.StatusConflict, "Edit this item in Library again to apply a new correction")
		return
	}
	observation, err := s.db.GetPlaybackObservation(r.Context(), it.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load original playback")
		return
	}
	originalBatch, err := s.db.GetHistoryBatch(r.Context(), it.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load original history batch")
		return
	}
	originalID := it.ID
	it.VideoFormat, err = s.db.GetVideoFormat(r.Context(), originalID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load original video format")
		return
	}
	if err := s.db.ClearUndoSuppression(r.Context(), it.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to clear undo suppression")
		return
	}
	it.ID, it.Status, it.RetryCount, it.LastError, it.NextRetryAt = uuid.NewString(), "pending", 0, nil, nil
	cleanupPlan := func() {
		if err := s.db.DiscardPlaybackPlan(r.Context(), it.ID); err != nil {
			s.Log("WARN", fmt.Sprintf("Could not discard unqueued playback plan %s: %v", it.ID, err))
		}
		if len(originalBatch) > 0 {
			if err := s.db.DiscardHistoryBatch(r.Context(), it.ID); err != nil {
				s.Log("WARN", fmt.Sprintf("Could not discard unqueued history batch %s: %v", it.ID, err))
			}
		}
		if err := s.db.RestoreUndoSuppression(r.Context(), originalID); err != nil {
			s.Log("WARN", fmt.Sprintf("Could not restore undo suppression for %s: %v", originalID, err))
		}
	}
	if err := s.db.CopyPlaybackPlanForResync(r.Context(), originalID, it.ID); err != nil {
		cleanupPlan()
		if errors.Is(err, database.ErrPlaybackPlanConflict) {
			writeError(w, http.StatusConflict, err.Error())
		} else {
			writeError(w, http.StatusInternalServerError, "Could not preserve the original playback plan")
		}
		return
	}
	if len(originalBatch) > 0 {
		if err := s.db.SaveHistoryBatch(r.Context(), it.ID, originalBatch); err != nil {
			cleanupPlan()
			writeError(w, http.StatusInternalServerError, "Could not preserve original history batch")
			return
		}
	}
	if observation != nil {
		if err := s.db.SavePlaybackObservation(r.Context(), it.ID, observation); err != nil {
			cleanupPlan()
			writeError(w, http.StatusInternalServerError, "Could not preserve original playback")
			return
		}
	}
	queued, err := s.outboxRepo.EnqueueWithResult(r.Context(), it)
	if err != nil {
		cleanupPlan()
		writeError(w, http.StatusInternalServerError, "Could not queue synchronization")
		return
	}
	if !queued {
		cleanupPlan()
		writeError(w, http.StatusConflict, "This playback is already queued or superseded by another synchronization")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "queued", "event_id": it.ID})
}

func (s *Server) buildTrackerAccountBinding(ctx context.Context, canonicalID, rawTracker, userID string) (contracts.AccountBinding, error) {
	binding := contracts.AccountBinding{
		UserID:      userID,
		Provider:    canonicalID,
		Enabled:     false,
		Credentials: map[string]string{},
	}
	auth, err := s.db.GetTrackerAuth(ctx, userID, canonicalID)
	if err != nil {
		return binding, err
	}
	if auth == nil && rawTracker != "" && !strings.EqualFold(rawTracker, canonicalID) {
		auth, err = s.db.GetTrackerAuth(ctx, userID, rawTracker)
		if err != nil {
			return binding, err
		}
	}
	if auth == nil {
		return binding, nil
	}
	binding.AccountID = auth.ID
	binding.Enabled = auth.IsEnabled
	binding.ClientID = strings.TrimSpace(auth.ClientID)
	binding.TokenExpiry = auth.ExpiresAt
	if auth.AccessToken != "" {
		token, err := crypto.Decrypt(auth.AccessToken, s.encKey)
		if err != nil {
			return binding, err
		}
		binding.AccessToken = token
		binding.Credentials["access_token"] = token
	}
	if auth.RefreshToken != "" {
		if refresh, err := crypto.Decrypt(auth.RefreshToken, s.encKey); err == nil {
			binding.RefreshToken = refresh
			binding.Credentials["refresh_token"] = refresh
		}
	}
	if auth.ClientSecret != "" {
		if secret, err := crypto.Decrypt(auth.ClientSecret, s.encKey); err == nil {
			binding.ClientSecret = secret
			binding.Credentials["client_secret"] = secret
		}
	}
	binding.Credentials["client_id"] = binding.ClientID
	binding.RedirectURI = strings.TrimSpace(auth.RedirectURI)
	binding.Credentials["redirect_uri"] = binding.RedirectURI
	return binding, nil
}
