package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/resolution"
)

func (s *Server) handleReviewCheckEpisodes(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	review, err := s.db.GetReviewByID(r.Context(), r.PathValue("id"))
	if err != nil || review == nil || review.Status != "pending" {
		writeError(w, http.StatusNotFound, "Review not found")
		return
	}
	if u.Role != "admin" && review.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Review belongs to another user")
		return
	}
	provider := strings.ToLower(strings.TrimSpace(review.TargetProvider))
	if provider == "myanimelist" {
		provider = "mal"
	}
	reg := s.ProviderRegistry()
	if reg == nil {
		writeError(w, http.StatusConflict, "Provider registry unavailable")
		return
	}
	mod, ok := reg.GetTracker(review.TargetProvider)
	if !ok || !mod.Describe().Capabilities.SupportsMetadataLookup {
		writeError(w, http.StatusBadRequest, "Tracker does not support catalog episode lookups")
		return
	}
	desc := mod.Describe()
	var request struct {
		TargetID string `json:"target_id"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&request)
	mediaID := strings.TrimSpace(request.TargetID)
	if mediaID == "" {
		mediaID = strings.TrimSpace(review.CandidateTargetID)
	}
	if mediaID == "" {
		mediaID = strings.TrimSpace(review.TargetID)
	}
	if mediaID == "" && s.mappingsSvc != nil && review.SourceProvider == "tvdb" {
		if entry := s.mappingsSvc.FindByTVDB(review.SourceID, review.Season); entry != nil {
			if provider == "mal" && entry.MALID > 0 {
				mediaID = strconv.Itoa(entry.MALID)
			}
			if provider == "anilist" && entry.AniListID > 0 {
				mediaID = strconv.Itoa(entry.AniListID)
			}
		}
	}
	if provider == "mal" || provider == "anilist" {
		id, convErr := strconv.Atoi(mediaID)
		if convErr != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "A valid MAL or AniList ID is needed")
			return
		}
		mediaID = strconv.Itoa(id)
	} else {
		normalizedID, normErr := s.normalizeTrackerID(review.TargetProvider, mediaID)
		if normErr != nil || normalizedID == "" {
			writeError(w, http.StatusBadRequest, "A valid target ID is needed")
			return
		}
		mediaID = normalizedID
	}
	release, err := s.catalogMetadataGate.acquire(r.Context(), review.UserID)
	if err != nil {
		writeError(w, http.StatusTooManyRequests, "Catalog queue is full")
		return
	}
	defer release()
	binding, bindErr := s.buildTrackerAccountBinding(r.Context(), desc.ID, review.TargetProvider, review.UserID)
	if bindErr != nil {
		writeError(w, http.StatusInternalServerError, "Cannot read tracker credentials")
		return
	}
	if !binding.Enabled {
		writeError(w, http.StatusConflict, fmt.Sprintf("Connect %s first", desc.DisplayName))
		return
	}
	acc, err := mod.OpenAccount(r.Context(), binding)
	if err != nil {
		writeError(w, http.StatusConflict, fmt.Sprintf("Connect %s first", desc.DisplayName))
		return
	}
	lookup, ok := acc.(contracts.MediaMetadataLookup)
	if !ok {
		writeError(w, http.StatusBadRequest, "Tracker does not support catalog episode lookups")
		return
	}
	total, status, lookupErr := lookup.LookupMediaMetadata(r.Context(), mediaID, "anime")
	if lookupErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("%s episode lookup failed", desc.DisplayName))
		return
	}
	if err := s.db.UpsertCatalogEpisodeCount(r.Context(), provider, mediaID, total, status); err != nil {
		writeError(w, http.StatusInternalServerError, "Cannot save catalog count")
		return
	}
	if err := s.db.SetReviewCandidateID(r.Context(), review.ID, review.UserID, mediaID); err != nil {
		writeError(w, http.StatusInternalServerError, "Cannot save catalog candidate")
		return
	}
	var scope struct {
		MediaType         string `json:"media_type"`
		SourceMediaItemID string `json:"source_media_item_id"`
		IdempotencyKey    string `json:"idempotency_key"`
	}
	_ = json.Unmarshal([]byte(review.SourceScope), &scope)
	item := &model.OutboxItem{MediaType: scope.MediaType, MediaItemID: scope.SourceMediaItemID, SeasonNumber: review.Season, EpisodeNumber: review.Episode}
	continued := resolution.CanContinueAnimeMapping(s.mappingsSvc, item, provider, mediaID, total, status)
	if continued && scope.IdempotencyKey != "" {
		if err := s.db.RetryEpisodeReview(r.Context(), review.ID, review.UserID, provider, scope.IdempotencyKey); err != nil {
			writeError(w, http.StatusInternalServerError, "Cannot retry reviewed episode")
			return
		}
	} else {
		continued = false
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": provider, "media_id": mediaID, "total_episodes": total, "release_status": status, "retried": continued})
}
