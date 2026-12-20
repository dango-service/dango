package bridge

import (
	"errors"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

// BindingSecret returns explicit if non-empty after trimming, or falls back to creds[key].
func BindingSecret(explicit string, creds map[string]string, key string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if creds != nil {
		return strings.TrimSpace(creds[key])
	}
	return ""
}

// OutboxItemFromSyncRequest reconstructs an OutboxItem from a canonical SyncRequest DTO.
func OutboxItemFromSyncRequest(tracker, bindingUserID string, req contracts.SyncRequest) *model.OutboxItem {
	userID := req.UserID
	if userID == "" {
		userID = bindingUserID
	}
	episode := req.EpisodeNumber
	if episode == 0 && req.Progress > 0 {
		episode = req.Progress
	}
	return &model.OutboxItem{
		ID:                      req.EventID,
		IdempotencyKey:          req.IdempotencyKey,
		UserID:                  userID,
		Tracker:                 tracker,
		MediaType:               req.MediaType,
		VideoFormat:             req.VideoFormat,
		MediaItemID:             req.MediaItemID,
		TargetMediaID:           req.TargetMediaID,
		SeriesTitle:             req.SeriesTitle,
		Year:                    req.Year,
		SeasonNumber:            req.SeasonNumber,
		EpisodeNumber:           episode,
		CompletionCheckRequired: req.CompletionCheckRequired,
		SeasonFullyWatched:      req.SeasonFullyWatched,
		VolumeNumber:            req.VolumeNumber,
		Status:                  req.Status,
		CreatedAt:               req.ReceivedAt,
	}
}

// SyncResultFromError converts a tracker dispatch outcome and resolved remote target
// ID into a standardized SyncResult DTO while preserving domain sentinel errors.
func SyncResultFromError(remoteID string, err error) (contracts.SyncResult, error) {
	if err == nil {
		return contracts.SyncResult{
			Status:   contracts.SyncApplied,
			RemoteID: remoteID,
		}, nil
	}
	if errors.Is(err, contracts.ErrNeedsReview) {
		return contracts.SyncResult{
			Status:                contracts.SyncNeedsReview,
			RemoteID:              remoteID,
			NeedsReview:           true,
			ReviewAlreadyRecorded: true,
			ReviewReason:          err.Error(),
		}, err
	}
	if errors.Is(err, contracts.ErrSuperseded) {
		return contracts.SyncResult{
			Status:   contracts.SyncAlreadySatis,
			RemoteID: remoteID,
			Message:  err.Error(),
		}, err
	}
	if errors.Is(err, contracts.ErrNotSupported) {
		return contracts.SyncResult{
			Status:   contracts.SyncNotSupported,
			RemoteID: remoteID,
			Message:  err.Error(),
		}, err
	}
	var retryAfter interface{ RetryAfter() time.Duration }
	if errors.As(err, &retryAfter) {
		return contracts.SyncResult{
			Status:     contracts.SyncDeferred,
			RemoteID:   remoteID,
			RetryAfter: retryAfter.RetryAfter(),
			Message:    err.Error(),
		}, err
	}
	return contracts.SyncResult{
		Status:   contracts.SyncFailed,
		RemoteID: remoteID,
		Message:  err.Error(),
	}, err
}
