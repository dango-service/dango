package api

import (
	"context"
	"strings"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
	"github.com/google/uuid"
)

// ensureSyncRequestContext returns a context carrying a canonical request_id.
// It preserves any ID already attached to ctx, otherwise uses explicitID or a new UUID.
func ensureSyncRequestContext(ctx context.Context, explicitID string) context.Context {
	if existing := model.SyncRequestIDFromContext(ctx); existing != "" {
		return ctx
	}
	if explicitID != "" {
		return model.WithSyncRequestID(ctx, explicitID)
	}
	return model.WithSyncRequestID(ctx, uuid.NewString())
}

// resolveTrackerIntake checks registry capabilities for an intake action
// ("edit", "rating", or "watchlist") and target media type in one place.
func resolveTrackerIntake(reg *registry.ProviderRegistry, tracker string, auth *model.TrackerAuth, action, mediaType string, reading bool) (canonical string, ok bool, reason string) {
	canonical = strings.ToLower(strings.TrimSpace(tracker))
	if reg == nil {
		return canonical, true, ""
	}
	mod, found := reg.GetTracker(canonical)
	if !found {
		return canonical, false, "unknown_tracker"
	}
	desc := mod.Describe()
	canonical = desc.ID
	if auth != nil && desc.Capabilities.RequiresClientID && strings.TrimSpace(auth.ClientID) == "" {
		return canonical, false, "missing_client_id"
	}
	switch action {
	case "edit":
		if !desc.Capabilities.SupportsManualEdits {
			return canonical, false, "unsupported_manual_edits"
		}
	case "rating":
		if !desc.Capabilities.SupportsRatings {
			return canonical, false, "unsupported_ratings"
		}
	case "watchlist":
		if !desc.Capabilities.SupportsWatchlist {
			return canonical, false, "unsupported_watchlist"
		}
	}
	if reading {
		if !desc.Capabilities.SupportsMediaType(contracts.MediaTypeManga) && !desc.Capabilities.SupportsMediaType(contracts.MediaTypeNovel) {
			return canonical, false, "unsupported_media_type"
		}
	} else if mediaType != "" && !desc.Capabilities.SupportsMediaType(contracts.MediaType(mediaType)) {
		return canonical, false, "unsupported_media_type"
	}
	return canonical, true, ""
}

func (s *Server) enqueueIntakeItem(ctx context.Context, item *model.OutboxItem) error {
	return s.outboxRepo.Enqueue(ensureSyncRequestContext(ctx, ""), item)
}

func (s *Server) enqueueIntakeItemDetailed(ctx context.Context, item *model.OutboxItem) (outbox.EnqueueOutcome, error) {
	return s.outboxRepo.EnqueueDetailed(ensureSyncRequestContext(ctx, ""), item)
}
