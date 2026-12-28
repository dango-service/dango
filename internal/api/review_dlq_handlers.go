package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/google/uuid"
)

// ============================================================================
// Ambiguous Match Review Queue Handlers
// ============================================================================

func (s *Server) handleReview(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	items, err := s.db.GetReviews(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load review items")
		return
	}
	if items == nil {
		items = []model.ReviewItem{}
	}
	visible := items[:0]
	readingSkipByUser := make(map[string]bool)
	for _, item := range items {
		var scope struct {
			MediaType string `json:"media_type"`
		}
		_ = json.Unmarshal([]byte(item.SourceScope), &scope)
		if model.IsReadingMediaType(scope.MediaType) && item.TargetID == "" && item.CandidateTargetID == "" {
			skip, known := readingSkipByUser[item.UserID]
			if !known {
				if rules, rulesErr := s.db.GetSyncRules(r.Context(), item.UserID); rulesErr == nil {
					skip = rules.NovelSkipMissingReview
				}
				readingSkipByUser[item.UserID] = skip
			}
			if skip && !readingReviewRequiresDecision(item.SourceScope) {
				continue
			}
		}
		visible = append(visible, item)
	}
	items = visible
	for i := range items {
		provider := strings.ToLower(items[i].TargetProvider)
		if provider == "myanimelist" {
			provider = "mal"
		}
		id := items[i].CandidateTargetID
		if id == "" {
			id = items[i].TargetID
		}
		if id == "" || (provider != "mal" && provider != "anilist") {
			continue
		}
		if cached, err := s.db.GetCatalogEpisodeCount(r.Context(), provider, id); err == nil && cached != nil {
			items[i].CatalogEpisodes = &cached.TotalEpisodes
			items[i].CatalogStatus = cached.ReleaseStatus
		}
	}
	items = s.groupTraktEpisodeSuggestions(r.Context(), items)
	writeJSON(w, http.StatusOK, items)
}

func parseEpisodeRange(value string) (int, int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, errors.New("range is empty")
	}
	parts := strings.Split(value, "-")
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	if len(parts) == 1 {
		return start, start, nil
	}
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	endText := strings.TrimSpace(parts[1])
	if endText == "" {
		return start, 2147483647, nil
	}
	end, err := strconv.Atoi(endText)
	if err != nil || end < start {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	return start, end, nil
}

func (s *Server) requeueApprovedReview(ctx context.Context, review *model.ReviewItem) error {
	if review == nil || review.Status != "approved" || strings.TrimSpace(review.TargetID) == "" {
		return nil
	}
	if strings.TrimSpace(review.TargetProvider) == "" {
		return fmt.Errorf("cannot requeue review %s without a target tracker", review.ID)
	}
	var metadata struct {
		MediaType         string `json:"media_type"`
		VideoFormat       string `json:"video_format"`
		SourceMediaItemID string `json:"source_media_item_id"`
		IdempotencyKey    string `json:"idempotency_key"`
		TargetSeason      *int   `json:"target_season"`
		WatchedAt         string `json:"watched_at"`
		Historical        bool   `json:"historical"`
		Year              int    `json:"source_year"`
		Volume            *int   `json:"volume_number"`
		UntypedScrobble   bool   `json:"untyped_scrobble"`
	}
	if json.Unmarshal([]byte(review.SourceScope), &metadata) != nil || s.outboxRepo == nil {
		return nil
	}
	if metadata.MediaType == "" {
		return nil
	}
	if metadata.IdempotencyKey == "" {
		metadata.IdempotencyKey = "review:" + review.ID
	}
	targetMediaID := trackerIDPrefix(review.TargetProvider) + ":" + review.TargetID
	if model.IsReadingMediaType(metadata.MediaType) && !metadata.UntypedScrobble {
		resumed, err := s.db.ResumeReadingReviews(ctx, review, metadata.SourceMediaItemID, targetMediaID)
		if err != nil || resumed {
			return err
		}
	}
	resumed, err := s.db.ResumeApprovedReview(ctx, review.UserID, review.TargetProvider, metadata.IdempotencyKey, targetMediaID)
	if err != nil {
		return err
	}
	if resumed {
		return nil
	}

	if exists, err := s.db.ReviewTaskExists(ctx, review.UserID, review.TargetProvider,
		metadata.IdempotencyKey, metadata.IdempotencyKey+":review:"+review.ID); err != nil {
		return fmt.Errorf("check resumed review task: %w", err)
	} else if exists {
		return nil
	}

	season := review.Season
	if season < 0 {
		season = 1
	}

	episode := review.Episode
	if strings.TrimSpace(review.ProposedSrcRange) != "" {
		if start, _, err := parseEpisodeRange(review.ProposedSrcRange); err == nil && start > 0 {
			episode = start
		}
	}
	if episode < 1 {
		episode = 1
	}

	mediaItemID := metadata.SourceMediaItemID
	if mediaItemID == "" {
		if review.SourceProvider != "" && review.SourceID != "" && review.SourceProvider != "title" {
			mediaItemID = review.SourceProvider + ":" + review.SourceID
		} else {
			mediaItemID = review.SourceID
		}
	}

	item := &model.OutboxItem{
		ID:             uuid.NewString(),
		IdempotencyKey: metadata.IdempotencyKey + ":review:" + review.ID,
		UserID:         review.UserID,
		Tracker:        review.TargetProvider,
		MediaType:      metadata.MediaType,
		VideoFormat:    metadata.VideoFormat,
		MediaItemID:    mediaItemID,
		TargetMediaID:  targetMediaID,
		SeriesTitle:    review.SeriesTitle,
		Year:           metadata.Year,
		VolumeNumber:   metadata.Volume,
		SeasonNumber:   season,
		EpisodeNumber:  episode,
		Status:         "pending",
		MaxRetries:     5,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}

	origObs, err := s.db.GetPlaybackObservation(ctx, review.ID)
	if err != nil {
		return fmt.Errorf("load review playback observation: %w", err)
	}
	if origObs != nil {
		taskObs := *origObs
		taskObs.MediaType = metadata.MediaType
		taskObs.MediaItemID = mediaItemID
		taskObs.SeriesTitle = review.SeriesTitle
		taskObs.SeasonNumber = season
		taskObs.EpisodeNumber = episode
		if err := s.db.SavePlaybackObservation(ctx, item.ID, &taskObs); err != nil {
			return fmt.Errorf("persist task playback observation: %w", err)
		}
	} else if metadata.WatchedAt != "" || metadata.Historical {
		var watchedAt *time.Time
		if metadata.WatchedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, metadata.WatchedAt); err == nil {
				watchedAt = &t
			}
		}
		fallbackObs := &model.PlaybackObservation{
			SourceKey:     review.SourceID,
			MediaType:     metadata.MediaType,
			MediaItemID:   mediaItemID,
			SeriesTitle:   review.SeriesTitle,
			SeasonNumber:  season,
			EpisodeNumber: episode,
			WatchedAt:     watchedAt,
			Historical:    metadata.Historical,
		}
		if err := s.db.SavePlaybackObservation(ctx, item.ID, fallbackObs); err != nil {
			return fmt.Errorf("persist task fallback observation: %w", err)
		}
	}

	return s.outboxRepo.Enqueue(ctx, item)
}

type reviewApproveReq struct {
	VideoFormat      string `json:"video_format"`
	MediaType        string `json:"media_type"`
	TargetID         string `json:"target_id"`
	SourceRange      string `json:"source_range"`
	TargetRange      string `json:"target_range"`
	TargetSeason     *int   `json:"target_season"`
	ApproveSiblings  bool   `json:"approve_siblings"`
	AcceptSuggestion bool   `json:"accept_suggestion"`
}

func (s *Server) normalizeTrackerID(tracker, raw string) (string, error) {
	canonicalTracker := trackerIDPrefix(tracker)
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && (strings.EqualFold(prefix, canonicalTracker) || strings.EqualFold(prefix, tracker)) {
		raw = strings.TrimSpace(value)
	}
	if raw == "" {
		return "", fmt.Errorf("target ID cannot be empty")
	}

	if reg := s.ProviderRegistry(); reg != nil {
		if mod, ok := reg.GetTracker(tracker); ok {
			if validator, ok := mod.(contracts.TargetIDValidator); ok {
				return validator.ValidateTargetID(context.Background(), raw)
			}
			for _, ch := range raw {
				if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' && ch != '.' {
					return "", fmt.Errorf("invalid identifier for %s: contains unsupported characters", tracker)
				}
			}
			return raw, nil
		}
	}

	return normalizeManualTrackerID(tracker, raw)
}

func (s *Server) handleReviewApprove(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Review ID required")
		return
	}
	review, err := s.db.GetReviewByID(r.Context(), id)
	if err != nil || review == nil {
		writeError(w, http.StatusNotFound, "Review not found")
		return
	}
	if u.Role != "admin" && review.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	var req reviewApproveReq
	_ = readJSON(r, &req)
	if database.IsWatchlistImportReview(review) {
		s.handleWatchlistImportApproval(w, r, review, req.TargetID)
		return
	}
	if req.AcceptSuggestion && req.VideoFormat == "" {
		s.handleTraktSuggestionApproval(w, r, review)
		return
	}
	if req.VideoFormat == "" && s.traktEpisodeSuggestionsEnabled(r.Context(), review.UserID) && database.ReviewEpisodeSuggestion(review) != nil {
		s.handleTraktSuggestionEditedApproval(w, r, review, req)
		return
	}
	if strings.TrimSpace(review.TargetProvider) == "" {
		writeError(w, http.StatusBadRequest, "Review has no target tracker")
		return
	}
	targetInput := strings.TrimSpace(req.TargetID)
	if targetInput == "" {
		targetInput = review.TargetID
	}
	targetID, err := s.normalizeTrackerID(review.TargetProvider, targetInput)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sourceRange := strings.TrimSpace(req.SourceRange)
	if sourceRange == "" {
		sourceRange = review.ProposedSrcRange
	}
	targetRange := strings.TrimSpace(req.TargetRange)
	if targetRange == "" {
		targetRange = review.ProposedTargetRange
	}
	if req.TargetSeason != nil && *req.TargetSeason < 0 {
		writeError(w, http.StatusBadRequest, "Target season cannot be negative")
		return
	}
	toRequeue := []*model.ReviewItem{review}
	var siblingReviews []model.ReviewItem
	skippedSiblings := 0
	if req.ApproveSiblings {
		reviewOrig := strings.TrimSpace(review.CandidateTargetID)
		if reviewOrig == "" {
			reviewOrig = strings.TrimSpace(review.TargetID)
		}
		reviewOrigNorm, origErr := s.normalizeTrackerID(review.TargetProvider, reviewOrig)
		if siblings, err := s.db.GetReviews(r.Context(), review.UserID); err == nil {
			for i := range siblings {
				sibling := siblings[i]
				if sibling.ID != review.ID && sibling.Status == "pending" && sibling.SeriesTitle == review.SeriesTitle && sibling.SourceProvider == review.SourceProvider && sibling.SourceID == review.SourceID && sibling.Season == review.Season && sibling.Episode == review.Episode && strings.TrimSpace(sibling.CandidateTargetID) != "" {
					if database.ReviewEpisodeSuggestion(&sibling) != nil {
						// Trakt episode proposals require their own visible decision.
						skippedSiblings++
						continue
					}
					if sibling.TargetProvider != review.TargetProvider && (reviewOrig == "" || origErr != nil || reviewOrigNorm != targetID) {
						// Overriding a wrong candidate ID on one tracker must not
						// auto-approve the rejected candidate's counterpart elsewhere.
						skippedSiblings++
						continue
					}
					// A sibling proposed for the same source episode as this review
					// shares the user's (possibly widened) range. Only siblings that
					// were proposed a different range need their own decision.
					if (sibling.ProposedSrcRange != "" && sibling.ProposedSrcRange != review.ProposedSrcRange && sibling.ProposedSrcRange != sourceRange) ||
						(sibling.ProposedTargetRange != "" && sibling.ProposedTargetRange != review.ProposedTargetRange && sibling.ProposedTargetRange != targetRange) {
						skippedSiblings++
						continue
					}
					siblingReviews = append(siblingReviews, sibling)
				}
			}
		}
	}

	if err := s.db.ApproveReviewWithFormat(r.Context(), id, targetID, sourceRange, targetRange, req.TargetSeason, false, req.MediaType, req.VideoFormat); err != nil {
		if errors.Is(err, database.ErrVideoReviewConflict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to approve review: %v", err))
		return
	}
	var approvalErrors []string
	for i := range siblingReviews {
		sibling := &siblingReviews[i]
		siblingID, err := s.normalizeTrackerID(sibling.TargetProvider, sibling.CandidateTargetID)
		if err == nil {
			var siblingSeason *int
			if sibling.TargetProvider == review.TargetProvider {
				siblingSeason = req.TargetSeason
			}
			err = s.db.ApproveReviewWithMapping(r.Context(), sibling.ID, siblingID, sourceRange, targetRange, siblingSeason, false)
		}
		if err != nil {
			approvalErrors = append(approvalErrors, fmt.Sprintf("%s: %v", sibling.TargetProvider, err))
			continue
		}
		toRequeue = append(toRequeue, sibling)
	}
	for _, approved := range toRequeue {
		if refreshed, refreshErr := s.db.GetReviewByID(r.Context(), approved.ID); refreshErr == nil && refreshed != nil {
			approved = refreshed
		}
		if err := s.resumeReviewDecision(r.Context(), approved); err != nil {
			approvalErrors = append(approvalErrors, fmt.Sprintf("%s retry: %v", approved.TargetProvider, err))
		}
	}

	status := "ok"
	if len(approvalErrors) > 0 || skippedSiblings > 0 {
		status = "partial"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           status,
		"approved_count":   len(toRequeue),
		"skipped_siblings": skippedSiblings,
		"errors":           approvalErrors,
		"message":          "Review approved and sync task resumed",
	})
}

func (s *Server) handleReviewApproveAll(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	count, err := s.db.ApproveAllReviews(r.Context(), scope)
	resumed, requeueErrors := s.resumePendingReviewDecisions(r.Context(), scope, true)
	if err != nil {
		requeueErrors = append(requeueErrors, err.Error())
	}
	status := "ok"
	if len(requeueErrors) > 0 {
		status = "partial"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         status,
		"count":          count,
		"resumed_count":  resumed,
		"requeue_errors": requeueErrors,
	})
}

func (s *Server) handleReviewReject(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Review ID required")
		return
	}
	review, err := s.db.GetReviewByID(r.Context(), id)
	if err != nil || review == nil {
		writeError(w, http.StatusNotFound, "Review not found")
		return
	}
	if u.Role != "admin" && review.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}
	if database.IsWatchlistImportReview(review) {
		if err := s.db.RejectWatchlistImport(r.Context(), review.UserID, review.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if s.traktEpisodeSuggestionsEnabled(r.Context(), review.UserID) && database.ReviewEpisodeSuggestion(review) != nil {
		s.handleTraktSuggestionRejection(w, r, review)
		return
	}

	if err := s.db.RejectReview(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to reject review")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Review rejected",
	})
}

// ============================================================================
// Dead-Letter Queue (DLQ) Handlers
// ============================================================================

func (s *Server) handleDLQ(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	items, err := s.db.GetDLQItems(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load DLQ")
		return
	}

	usersMap := make(map[string]string)
	if allUsers, err := s.db.GetAllUsers(r.Context()); err == nil {
		for _, usr := range allUsers {
			usersMap[usr.ID] = usr.Username
		}
	}

	resp := make([]map[string]any, 0, len(items))
	for _, it := range items {
		uName := usersMap[it.UserID]
		if uName == "" {
			uName = it.UserID
		}
		resp = append(resp, formatEventItem(it, uName))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDLQRetry(w http.ResponseWriter, r *http.Request) {
	if !s.ownsDLQEvent(w, r) {
		return
	}
	s.handleEventRetry(w, r)
}

func (s *Server) handleDLQRetryAll(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	count, err := s.db.RetryAllDLQItems(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to retry all DLQ items")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"retried_count": count,
		"message":       fmt.Sprintf("Re-queued %d failed events", count),
	})
}

func (s *Server) handleDLQDelete(w http.ResponseWriter, r *http.Request) {
	if !s.ownsDLQEvent(w, r) {
		return
	}
	s.handleEventDelete(w, r)
}

func (s *Server) ownsDLQEvent(w http.ResponseWriter, r *http.Request) bool {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return false
	}
	item, err := s.db.GetOutboxItemByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to find event")
		return false
	}
	if item == nil || (item.UserID != u.ID && item.UserID != u.Username) {
		writeError(w, http.StatusNotFound, "Event not found")
		return false
	}
	return true
}

func (s *Server) handleDLQDismissAll(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	count, err := s.db.DismissDLQ(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to dismiss DLQ items")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "dismissed_count": count})
}
