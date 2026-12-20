package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	traktsync "github.com/dango-service/dango/internal/sync/trakt"
)

func (s *Server) traktEpisodeSuggestionsEnabled(ctx context.Context, userID string) bool {
	settings, err := s.db.GetSyncSettings(ctx, userID)
	return err == nil && settings != nil && settings.TraktEpisodeSuggestions
}

func (s *Server) groupTraktEpisodeSuggestions(ctx context.Context, items []model.ReviewItem) []model.ReviewItem {
	type blockKey struct {
		user, provider, sourceID, title, mediaType, targetID                       string
		sourceSeason, sourceStart, sourceEnd, targetSeason, targetStart, targetEnd int
	}
	enabledByUser := make(map[string]bool)
	groups := make(map[blockKey]int)
	grouped := make([]model.ReviewItem, 0, len(items))
	for _, item := range items {
		enabled, known := enabledByUser[item.UserID]
		if !known {
			enabled = s.traktEpisodeSuggestionsEnabled(ctx, item.UserID)
			enabledByUser[item.UserID] = enabled
		}
		proposal := database.ReviewEpisodeSuggestion(&item)
		item.EpisodeSuggestionsEnabled = enabled && strings.EqualFold(item.TargetProvider, "trakt")
		if !enabled || proposal == nil {
			grouped = append(grouped, item)
			continue
		}
		item.EpisodeSuggestionsEnabled, item.SuggestionReviewCount = true, 1
		var scope struct {
			MediaType string `json:"media_type"`
		}
		_ = json.Unmarshal([]byte(item.SourceScope), &scope)
		target := item.CandidateTargetID
		if target == "" {
			target = item.TargetID
		}
		key := blockKey{item.UserID, item.SourceProvider, item.SourceID, item.SeriesTitle, scope.MediaType, target,
			proposal.SourceSeason, proposal.SourceStart, proposal.SourceEnd, proposal.TargetSeason, proposal.TargetStart, proposal.TargetEnd}
		if index, exists := groups[key]; exists {
			grouped[index].SuggestionReviewCount++
			continue
		}
		groups[key] = len(grouped)
		grouped = append(grouped, item)
	}
	return grouped
}

// Refresh a pending review using catalog reads only. Enabling the preference
// must not require playing another episode or approving a guess first.
func (s *Server) handleReviewSuggestEpisodes(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	review, err := s.db.GetReviewByID(r.Context(), r.PathValue("id"))
	if err != nil || review == nil || review.Status != "pending" {
		writeError(w, http.StatusNotFound, "Pending review not found")
		return
	}
	if user.Role != "admin" && review.UserID != user.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}
	if !strings.EqualFold(review.TargetProvider, "trakt") {
		writeError(w, http.StatusBadRequest, "Episode suggestions are only available for Trakt")
		return
	}
	if !s.traktEpisodeSuggestionsEnabled(r.Context(), review.UserID) {
		writeError(w, http.StatusConflict, "Enable Trakt episode suggestions in Settings first")
		return
	}
	item, err := s.db.ReviewSourceOutboxItem(r.Context(), review)
	if err != nil || item == nil {
		writeError(w, http.StatusConflict, "The original source playback is unavailable; enter this mapping manually")
		return
	}
	release, err := s.catalogMetadataGate.acquire(r.Context(), review.UserID)
	if err != nil {
		writeError(w, http.StatusTooManyRequests, "Catalog queue is full")
		return
	}
	defer release()
	dispatcher := traktsync.NewDispatcher(s.db, s.encKey, s.httpClient)
	suggested, err := dispatcher.SuggestReviewEpisodes(r.Context(), item, review)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not compare source and Trakt episode catalogs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"suggested": suggested})
}

func (s *Server) handleTraktSuggestionApproval(w http.ResponseWriter, r *http.Request, review *model.ReviewItem) {
	if !s.traktEpisodeSuggestionsEnabled(r.Context(), review.UserID) || database.ReviewEpisodeSuggestion(review) == nil {
		writeError(w, http.StatusConflict, "Enable Trakt episode suggestions and select a complete pending proposal")
		return
	}
	approved, err := s.db.ResolveTraktEpisodeSuggestion(r.Context(), review.UserID, review.ID, true)
	if err != nil {
		s.writeTraktSuggestionError(w, err)
		return
	}
	s.finishTraktSuggestionApproval(w, r, approved)
}

func (s *Server) handleTraktSuggestionEditedApproval(w http.ResponseWriter, r *http.Request, review *model.ReviewItem, request reviewApproveReq) {
	proposal := database.ReviewEpisodeSuggestion(review)
	if proposal == nil {
		writeError(w, http.StatusConflict, "Episode suggestion is incomplete")
		return
	}
	target := strings.TrimSpace(request.TargetID)
	if target == "" {
		target = review.CandidateTargetID
	}
	if target == "" {
		target = review.TargetID
	}
	target, err := normalizeManualTrackerID("trakt", target)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sourceRange, targetRange := strings.TrimSpace(request.SourceRange), strings.TrimSpace(request.TargetRange)
	if sourceRange == "" {
		sourceRange = review.ProposedSrcRange
	}
	if targetRange == "" {
		targetRange = review.ProposedTargetRange
	}
	sourceStart, sourceEnd, err := finiteSuggestionRange(sourceRange)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	targetStart, targetEnd, err := finiteSuggestionRange(targetRange)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	season := proposal.TargetSeason
	if request.TargetSeason != nil {
		season = *request.TargetSeason
	}
	if season < 0 || sourceEnd-sourceStart != targetEnd-targetStart || review.Episode < sourceStart || review.Episode > sourceEnd {
		writeError(w, http.StatusBadRequest, "Episode ranges must have equal lengths and include this source episode; target season cannot be negative")
		return
	}
	mapping := model.EpisodeSuggestion{SourceSeason: review.Season, SourceStart: sourceStart, SourceEnd: sourceEnd,
		TargetSeason: season, TargetStart: targetStart, TargetEnd: targetEnd}
	approved, err := s.db.ApproveEditedTraktEpisodeSuggestion(r.Context(), review.UserID, review.ID, target, mapping)
	if err != nil {
		s.writeTraktSuggestionError(w, err)
		return
	}
	s.finishTraktSuggestionApproval(w, r, approved)
}

func (s *Server) finishTraktSuggestionApproval(w http.ResponseWriter, r *http.Request, approved []model.ReviewItem) {
	var failures []string
	for i := range approved {
		if err := s.resumeReviewDecision(r.Context(), &approved[i]); err != nil {
			failures = append(failures, fmt.Sprintf("%s retry: %v", approved[i].ID, err))
		}
	}
	status := "ok"
	if len(failures) > 0 {
		status = "partial"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": status, "approved_count": len(approved), "skipped_siblings": 0, "errors": failures,
		"message": "Trakt episode correspondence accepted; matching tasks resumed",
	})
}

func (s *Server) handleTraktSuggestionRejection(w http.ResponseWriter, r *http.Request, review *model.ReviewItem) {
	rejected, err := s.db.ResolveTraktEpisodeSuggestion(r.Context(), review.UserID, review.ID, false)
	if err != nil {
		s.writeTraktSuggestionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "rejected_count": len(rejected), "message": "Trakt episode correspondence rejected"})
}

func (s *Server) writeTraktSuggestionError(w http.ResponseWriter, err error) {
	if errors.Is(err, database.ErrEpisodeSuggestionUnavailable) {
		writeError(w, http.StatusConflict, "Episode suggestion is no longer pending or is incomplete")
		return
	}
	writeError(w, http.StatusInternalServerError, "Could not save the episode correspondence decision")
}

func finiteSuggestionRange(value string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(value), "-")
	if len(parts) < 1 || len(parts) > 2 {
		return 0, 0, errors.New("use a finite episode range, such as 1-12")
	}
	first, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || first < 1 || first > 1000000 {
		return 0, 0, errors.New("episode ranges must start with a positive episode number")
	}
	last := first
	if len(parts) == 2 {
		last, err = strconv.Atoi(strings.TrimSpace(parts[1]))
	}
	if err != nil || last < first || last > 1000000 {
		return 0, 0, errors.New("use a finite episode range, such as 1-12")
	}
	return first, last, nil
}
