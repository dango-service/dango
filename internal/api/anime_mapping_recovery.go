package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/dango-service/dango/internal/sync/resolution"
)

// recoverCatalogAnimeReviews retries old review tasks only when the loaded
// mapping proves their exact episode and agrees with the catalog candidate.
func (s *Server) recoverCatalogAnimeReviews(ctx context.Context) {
	if s.mappingsSvc == nil || !s.mappingsSvc.IsLoaded() {
		return
	}
	items, err := s.db.ListCatalogAnimeMappingReviews(ctx)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("recover anime mapping reviews: %v", err))
		return
	}
	var recovered int
	for _, item := range items {
		candidate := strings.ToLower(strings.TrimSpace(item.TargetMediaID))
		tracker := strings.ToLower(strings.TrimSpace(item.Tracker))
		prefix := tracker
		if tracker == "myanimelist" {
			prefix = "mal"
		}
		if prefix != "mal" && prefix != "anilist" && prefix != "simkl" {
			continue
		}
		if !strings.HasPrefix(candidate, prefix+":") || strings.TrimPrefix(candidate, prefix+":") == "" {
			continue
		}
		mappedID, applied, err := resolution.TryApplyAnimeEpisodeMapping(s.mappingsSvc, &item, tracker)
		if err != nil || !applied {
			continue
		}
		if prefix == "simkl" {
			if mappedID != "" {
				continue
			}
		} else if candidate != prefix+":"+mappedID {
			continue
		}
		resumed, err := s.db.ResumeApprovedReview(ctx, item.UserID, tracker, item.IdempotencyKey, candidate)
		if err != nil {
			s.Log("ERROR", fmt.Sprintf("retry resolved anime mapping review %s: %v", item.ID, err))
			continue
		}
		if resumed {
			recovered++
		}
	}
	if recovered > 0 {
		s.Log("INFO", fmt.Sprintf("Queued %d anime review task(s) resolved by the current episode mapping index", recovered))
	}
}
