package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := resolveUserScope(u, r)
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 100 {
		limit = 100
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
			offset = parsed
		}
	}
	if offset > 10000 {
		writeError(w, http.StatusBadRequest, "Timeline offset is too large")
		return
	}

	// Candidate reviews created before an outbox task exists (for example, an
	// episode mapping that must be entered manually) also belong in the timeline.
	// Dispatcher-created reviews already have an outbox row, so deduplicate them.
	var reviewEvents []model.ReviewItem
	if reviews, reviewErr := s.db.GetReviews(r.Context(), scope); reviewErr == nil {
		reviewEvents = reviews
	} else {
		s.Log("WARN", fmt.Sprintf("Could not include candidate reviews in timeline: %v", reviewErr))
	}
	fetchCount := offset + limit + len(reviewEvents) + 1
	items, err := s.db.GetOutboxEvents(r.Context(), scope, fetchCount, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load events")
		return
	}
	seenOutboxReviews := make(map[string]struct{}, len(items))
	outboxReviewCandidates := make(map[string]model.ReviewItem)
	readingReviewCandidates := make(map[string]model.ReviewItem)
	for _, item := range items {
		key := fmt.Sprintf("%s|%s|%s", item.UserID, item.Tracker, item.IdempotencyKey)
		seenOutboxReviews[key] = struct{}{}
	}
	reviewOnlyItems := make(map[string]model.ReviewItem)
	for _, review := range reviewEvents {
		var metadata struct {
			MediaType         string `json:"media_type"`
			SourceMediaItemID string `json:"source_media_item_id"`
			IdempotencyKey    string `json:"idempotency_key"`
			Year              int    `json:"source_year"`
		}
		_ = json.Unmarshal([]byte(review.SourceScope), &metadata)
		if model.IsReadingMediaType(metadata.MediaType) {
			sourceID := metadata.SourceMediaItemID
			if sourceID == "" {
				sourceID = review.SourceID
				if review.SourceProvider != "title" {
					sourceID = review.SourceProvider + ":" + sourceID
				}
			}
			readingReviewCandidates[readingReviewEventKey(review.UserID, review.TargetProvider, metadata.MediaType, sourceID, review.SeriesTitle)] = review
		}
		if metadata.IdempotencyKey != "" {
			trackers := []string{review.TargetProvider}
			if review.TargetProvider == "mal" {
				trackers = append(trackers, "myanimelist")
			} else if review.TargetProvider == "myanimelist" {
				trackers = append(trackers, "mal")
			}
			found := false
			for _, tracker := range trackers {
				key := fmt.Sprintf("%s|%s|%s", review.UserID, tracker, metadata.IdempotencyKey)
				if _, exists := seenOutboxReviews[key]; exists {
					outboxReviewCandidates[key] = review
					found = true
				}
			}
			if found {
				continue
			}
		}
		if metadata.MediaType == "" {
			metadata.MediaType = "anime"
		}
		if metadata.SourceMediaItemID == "" && review.SourceID != "" {
			metadata.SourceMediaItemID = review.SourceProvider + ":" + review.SourceID
		}
		targetID := review.CandidateTargetID
		if targetID == "" {
			targetID = review.TargetID
		}
		if targetID != "" {
			targetID = trackerIDPrefix(review.TargetProvider) + ":" + targetID
		} else {
			targetID = "unmapped"
		}
		eventID := "review:" + review.ID
		item := model.OutboxItem{
			ID: eventID, UserID: review.UserID, Tracker: review.TargetProvider,
			MediaType: metadata.MediaType, MediaItemID: metadata.SourceMediaItemID, Year: metadata.Year,
			TargetMediaID: targetID, SeriesTitle: review.SeriesTitle,
			SeasonNumber: review.Season, EpisodeNumber: review.Episode,
			Status: "review", CreatedAt: review.CreatedAt, UpdatedAt: review.CreatedAt,
		}
		items = append(items, item)
		reviewOnlyItems[eventID] = review
	}
	preferredReadingReview := make(map[string]int)
	for i, item := range items {
		if item.Status != "review" || !model.IsReadingMediaType(item.MediaType) {
			continue
		}
		tracker := strings.ToLower(item.Tracker)
		if tracker == "myanimelist" {
			tracker = "mal"
		}
		key := item.UserID + "|" + tracker + "|" + strings.ToLower(item.MediaItemID) + "|" + strings.ToLower(item.SeriesTitle) + "|" + model.ReadingFormatClass(item.MediaType)
		prior, exists := preferredReadingReview[key]
		if !exists || item.EpisodeNumber > items[prior].EpisodeNumber ||
			(item.EpisodeNumber == items[prior].EpisodeNumber && !strings.HasPrefix(item.ID, "review:")) {
			preferredReadingReview[key] = i
		}
	}
	visibleEvents := items[:0]
	readingSkipByUser := make(map[string]bool)
	for i, item := range items {
		if item.Status == "review" && model.IsReadingMediaType(item.MediaType) {
			tracker := strings.ToLower(item.Tracker)
			if tracker == "myanimelist" {
				tracker = "mal"
			}
			key := item.UserID + "|" + tracker + "|" + strings.ToLower(item.MediaItemID) + "|" + strings.ToLower(item.SeriesTitle) + "|" + model.ReadingFormatClass(item.MediaType)
			if preferredReadingReview[key] != i {
				continue
			}
		}
		if item.Status == "review" && model.IsReadingMediaType(item.MediaType) &&
			(item.TargetMediaID == "" || item.TargetMediaID == "unmapped") {
			key := fmt.Sprintf("%s|%s|%s", item.UserID, item.Tracker, item.IdempotencyKey)
			review := outboxReviewCandidates[key]
			if review.ID == "" {
				review = readingReviewCandidates[readingReviewEventKey(item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.SeriesTitle)]
			}
			if review.TargetID == "" && review.CandidateTargetID == "" {
				skip, known := readingSkipByUser[item.UserID]
				if !known {
					if rules, rulesErr := s.db.GetSyncRules(r.Context(), item.UserID); rulesErr == nil {
						skip = rules.NovelSkipMissingReview
					}
					readingSkipByUser[item.UserID] = skip
				}
				if skip && !readingReviewRequiresDecision(review.SourceScope) && !readingReviewRequiresDecision(reviewOnlyItems[item.ID].SourceScope) {
					continue
				}
			}
		}
		visibleEvents = append(visibleEvents, item)
	}
	items = visibleEvents
	sort.SliceStable(items, func(i, j int) bool {
		left, right := items[i].CreatedAt.Round(time.Millisecond), items[j].CreatedAt.Round(time.Millisecond)
		if left.Equal(right) {
			return items[i].ID > items[j].ID
		}
		return left.After(right)
	})
	hasMore := len(items) > offset+limit
	start := min(offset, len(items))
	end := min(start+limit, len(items))
	items = items[start:end]
	w.Header().Set("X-Timeline-Has-More", strconv.FormatBool(hasMore))
	w.Header().Set("X-Timeline-Next-Offset", strconv.Itoa(offset+len(items)))

	usersMap := make(map[string]string)
	if allUsers, err := s.db.GetAllUsers(r.Context()); err == nil {
		for _, usr := range allUsers {
			usersMap[usr.ID] = usr.Username
			if usr.PlexUser != "" {
				usersMap[usr.PlexUser] = usr.Username
			}
		}
	}

	eventIDs := make([]string, len(items))
	for i, it := range items {
		eventIDs[i] = it.ID
	}
	metaByID, metaErr := s.db.GetEventMetadataBatch(r.Context(), eventIDs)
	if metaErr != nil {
		s.Log("WARN", fmt.Sprintf("Could not batch-load event metadata: %v", metaErr))
	}

	resp := make([]map[string]any, 0, len(items))
	for _, it := range items {
		uName := usersMap[it.UserID]
		if uName == "" {
			uName = it.UserID
		}
		event := formatEventItem(it, uName)
		s.applyEventMetadata(r.Context(), event, metaByID[it.ID])
		if it.Status == "review" {
			key := fmt.Sprintf("%s|%s|%s", it.UserID, it.Tracker, it.IdempotencyKey)
			if review, ok := outboxReviewCandidates[key]; ok {
				candidateID := review.CandidateTargetID
				if candidateID == "" {
					candidateID = review.TargetID
				}
				if candidateID != "" {
					event["target_media_id"] = trackerIDPrefix(review.TargetProvider) + ":" + candidateID
				}
			}
		}
		if review, reviewOnly := reviewOnlyItems[it.ID]; reviewOnly {
			event["review_only"] = true
			event["review_id"] = review.ID
			event["confidence"] = review.Confidence
			reviewReason := "Candidate match requires review"
			var metadata struct {
				ManualEpisodeMap bool `json:"manual_episode_mapping"`
			}
			_ = json.Unmarshal([]byte(review.SourceScope), &metadata)
			if metadata.ManualEpisodeMap {
				reviewReason = "Episode mapping requires review"
			}
			rawPayload, _ := json.Marshal(map[string]any{
				"review_id": review.ID, "reason": reviewReason,
				"candidate_title":     review.CandidateTitle,
				"candidate_target_id": review.CandidateTargetID,
				"confidence":          review.Confidence,
			})
			event["raw_payload"] = string(rawPayload)
		}
		if work := model.ReadingWorkKey(it.IdempotencyKey); work != "" {
			for _, source := range []string{it.MediaItemID, it.TargetMediaID} {
				if entry, err := s.db.GetReadingLibraryEntryByTrackerID(r.Context(), it.UserID, source, it.MediaType); err == nil && entry != nil {
					event["image_url"] = "/api/v1/poster/media/" + url.PathEscape(entry.ID) + "?v=reading-cover-v3"
					break
				}
			}
			resp = append(resp, event)
			continue
		}
		readingType := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(it.MediaType)), "plan_"), "rate_"), "edit_")
		posterType := readingType
		if posterType == "episode" || posterType == "series" {
			posterType = "show"
		}
		posterQuery := url.Values{}
		if posterType != "" {
			posterQuery.Set("type", posterType)
		}
		if it.SeriesTitle != "" {
			posterQuery.Set("title", it.SeriesTitle)
		}
		appendPosterQuery := func(base string) string {
			if len(posterQuery) == 0 {
				return base
			}
			return base + "?" + posterQuery.Encode()
		}
		if model.IsReadingMediaType(readingType) {
			for _, source := range []string{it.MediaItemID, it.TargetMediaID} {
				if entry, err := s.db.GetReadingLibraryEntryByTrackerID(r.Context(), it.UserID, source, readingType); err == nil && entry != nil {
					event["image_url"] = "/api/v1/poster/media/" + url.PathEscape(entry.ID) + "?v=reading-cover-v3"
					break
				}
			}
		} else if mediaID, _, err := s.db.GetLibraryPosterReference(r.Context(), it.UserID, it.SeriesTitle, it.MediaItemID); err == nil && mediaID != "" {
			// Always use the local media proxy so the dashboard and timeline share
			// the same on-disk cache and provider fallback behavior.
			browserPolicy := "poster-policy-v3"
			version := fmt.Sprintf("%s-%s-%s-s%d", browserPolicy, it.MediaItemID, it.TargetMediaID, it.SeasonNumber)
			event["image_url"] = "/api/v1/poster/media/" + url.PathEscape(mediaID) + "?v=" + url.QueryEscape(version)
		}
		if event["image_url"] == nil {
			imageURL := ""
			if prefix, value, ok := strings.Cut(it.MediaItemID, ":"); ok && value != "" {
				switch strings.ToLower(prefix) {
				case "tvdb", "tmdb", "imdb", "anilist":
					imageURL = appendPosterQuery("/api/v1/poster/" + strings.ToLower(prefix) + "/" + url.PathEscape(value))
				case "mal", "myanimelist":
					imageURL = appendPosterQuery("/api/v1/poster/mal/" + url.PathEscape(value))
				}
			}
			if imageURL == "" {
				if prefix, value, ok := strings.Cut(it.TargetMediaID, ":"); ok && value != "" && value != "unmapped" {
					switch strings.ToLower(prefix) {
					case "anilist", "mal":
						imageURL = appendPosterQuery("/api/v1/poster/" + strings.ToLower(prefix) + "/" + url.PathEscape(value))
					case "myanimelist":
						imageURL = appendPosterQuery("/api/v1/poster/mal/" + url.PathEscape(value))
					}
				}
			}
			if imageURL == "" && it.SeriesTitle != "" {
				imageURL = appendPosterQuery("/api/v1/poster/tvdb/0")
			}
			if imageURL != "" {
				event["image_url"] = imageURL
			}
		}
		resp = append(resp, event)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEventDetail(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Event ID required")
		return
	}

	it, err := s.db.GetOutboxItemByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load event")
		return
	}
	if it == nil {
		writeError(w, http.StatusNotFound, "Event not found")
		return
	}

	if u.Role != "admin" && it.UserID != u.ID && it.UserID != u.Username {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	uName := it.UserID
	if userObj, err := s.db.GetUserByID(r.Context(), it.UserID); err == nil && userObj != nil && userObj.Username != "" {
		uName = userObj.Username
	}
	event := formatEventItem(*it, uName)
	s.attachPreviousProgress(r.Context(), it.ID, event)
	writeJSON(w, http.StatusOK, event)
}

func (s *Server) handleEventRetry(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Event ID required")
		return
	}

	it, err := s.db.GetOutboxItemByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to find event")
		return
	}
	if it == nil {
		writeError(w, http.StatusNotFound, "Event not found")
		return
	}
	if u.Role != "admin" && it.UserID != u.ID && it.UserID != u.Username {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	if err := s.db.RetryOutboxItem(r.Context(), id); err != nil {
		if errors.Is(err, database.ErrEventNotRetryable) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to retry event")
		return
	}
	if retried, err := s.db.GetOutboxItemByID(r.Context(), id); err == nil && retried != nil &&
		(retried.MediaItemID != it.MediaItemID || retried.TargetMediaID != it.TargetMediaID) {
		s.Log("INFO", fmt.Sprintf("Retry corrected anime IDs for %q: source %s -> %s; target %s -> %s", it.SeriesTitle, it.MediaItemID, retried.MediaItemID, it.TargetMediaID, retried.TargetMediaID))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Event re-queued for sync",
	})
}

func (s *Server) handleEventDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Event ID required")
		return
	}

	it, err := s.db.GetOutboxItemByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to find event")
		return
	}
	if it != nil && u.Role != "admin" && it.UserID != u.ID && it.UserID != u.Username {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	if err := s.db.DeleteOutboxItem(r.Context(), id); err != nil {
		if errors.Is(err, database.ErrEventProcessing) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to delete event")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Event retained as Deleted in timeline history; tracker progress was not changed",
	})
}


func formatEventItem(it model.OutboxItem, username ...string) map[string]any {
	outcome := "PENDING"
	if it.Status == "completed" {
		outcome = "SYNCED"
	} else if it.Status == "dead" {
		outcome = "FAILED"
	} else if it.Status == "review" {
		outcome = "REVIEW"
	} else if it.Status == "review_rejected" {
		outcome = "REJECTED"
	} else if it.Status == "simulated" {
		outcome = "SIMULATED"
	} else if it.Status == "deleted" {
		outcome = "DELETED"
	} else if it.Status == "undone" {
		outcome = "UNDONE"
	} else if it.Status == "superseded" {
		outcome = "SUPERSEDED"
	}

	var lastErrStr string
	if it.LastError != nil {
		lastErrStr = *it.LastError
	}

	isReading := it.MediaType == "manga" || it.MediaType == "manhwa" || it.MediaType == "manhua" || it.MediaType == "novel" || it.MediaType == "oneshot" || it.MediaType == "chapter" || it.MediaType == "reading" || it.MediaType == "plan_manga" || it.MediaType == "edit_manga" || it.MediaType == "rate_manga"
	serverName := "Unknown"
	libraryName := "Anime"
	progressDiff := fmt.Sprintf("E%d", it.EpisodeNumber)
	if isReading {
		serverName = "Reading Webhook"
		libraryName = "Manga"
		if it.VolumeNumber != nil && *it.VolumeNumber > 0 {
			progressDiff = fmt.Sprintf("Ch.%d (Vol.%d)", it.EpisodeNumber, *it.VolumeNumber)
		} else {
			progressDiff = fmt.Sprintf("Ch.%d", it.EpisodeNumber)
		}
	} else if it.MediaType == "show" || it.MediaType == "series" {
		libraryName = "Series"
		season := it.SeasonNumber
		if season < 0 {
			season = 1
		}
		progressDiff = fmt.Sprintf("S%dE%d", season, it.EpisodeNumber)
	} else if it.MediaType == "movie" {
		libraryName = "Movies"
	}
	if !isReading && strings.HasPrefix(it.IdempotencyKey, model.DirectVideoKeyPrefix) {
		serverName = "Scrobble API"
	}
	if strings.HasPrefix(it.MediaType, "plan_") {
		serverName = watchlistSourceLabel(it.IdempotencyKey)
		progressDiff = "Planning"
		if it.MediaType == "plan_show" {
			libraryName = "Series"
		} else if it.MediaType == "plan_movie" {
			libraryName = "Movies"
		}
	}
	if strings.HasPrefix(it.MediaType, "edit_") {
		serverName = "Dango Library"
	}
	if strings.HasPrefix(it.MediaType, "rate_") {
		serverName = "Dango Library"
		if strings.HasPrefix(it.IdempotencyKey, "plex-rating:") {
			serverName = "Plex"
		} else if strings.HasPrefix(it.IdempotencyKey, "jellyfin-rating:") {
			serverName = "Jellyfin"
		}
		progressDiff = "Rating"
		if it.MediaType == "rate_show" {
			libraryName = "Series"
		} else if it.MediaType == "rate_movie" {
			libraryName = "Movies"
		}
	}

	displayName := it.UserID
	if len(username) > 0 && username[0] != "" {
		displayName = username[0]
	}

	event := map[string]any{
		"id":                        it.ID,
		"user_id":                   it.UserID,
		"user":                      displayName,
		"username":                  displayName,
		"series_title":              it.SeriesTitle,
		"year":                      it.Year,
		"episode":                   it.EpisodeNumber,
		"episode_number":            it.EpisodeNumber,
		"season":                    it.SeasonNumber,
		"season_number":             it.SeasonNumber,
		"completion_check_required": it.CompletionCheckRequired,
		"season_fully_watched":      it.SeasonFullyWatched,
		"total_episodes":            0,
		"volume_number":             it.VolumeNumber,
		"status":                    it.Status,
		"tracker":                   it.Tracker,
		"target_media_id":           resolvedTrackerID(it.Tracker, it.TargetMediaID),
		"source_media_id":           it.MediaItemID,
		"media_item_id":             it.MediaItemID,
		"media_type":                it.MediaType,
		"rating_group":              it.IdempotencyKey,
		"outcome":                   outcome,
		"server":                    serverName,
		"source_type":               eventSourceType(serverName),
		"library":                   libraryName,
		"latency_ms":                42,
		"retry_count":               it.RetryCount,
		"attempts":                  it.RetryCount,
		"max_retries":               it.MaxRetries,
		"max_attempts":              it.MaxRetries,
		"last_error":                lastErrStr,
		"next_retry_at":             it.NextRetryAt,
		"created_at":                it.CreatedAt.Format(time.RFC3339),
		"updated_at":                it.UpdatedAt.Format(time.RFC3339),
		"progress_diff":             progressDiff,
		"raw_payload":               fmt.Sprintf(`{"series_title":%q,"year":%d,"episode":%d,"season":%d,"tracker":%q,"completion_check_required":%t,"season_fully_watched":%t}`, it.SeriesTitle, it.Year, it.EpisodeNumber, it.SeasonNumber, it.Tracker, it.CompletionCheckRequired, it.SeasonFullyWatched),
		"payload_kind":              "event_summary",
	}
	if key := model.ReadingWorkKey(it.IdempotencyKey); key != "" {
		event["reading_work_key"] = key
		event["reading_epoch"] = strings.SplitN(it.IdempotencyKey, ":", 3)[1]
	}
	return event
}

func matchesReadingRemoteState(event map[string]any, state database.TrackerState) bool {
	ep, ok := event["episode"].(int)
	if !ok || ep != state.Progress {
		return false
	}
	if vol, ok := event["volume_number"].(*int); ok && vol != nil && *vol != state.Volumes {
		return false
	}
	return true
}

func (s *Server) attachPreviousProgress(ctx context.Context, eventID string, event map[string]any) {
	if event == nil || s.db == nil {
		return
	}
	meta, _ := s.db.GetEventMetadata(ctx, eventID)
	s.applyEventMetadata(ctx, event, meta)
}

func (s *Server) applyEventMetadata(ctx context.Context, event map[string]any, meta *database.EventMetadata) {
	if event == nil || s.db == nil {
		return
	}
	if meta != nil {
		if meta.VideoFormat != "" {
			event["video_format"] = meta.VideoFormat
		}
		if meta.RequestID != "" {
			event["request_id"] = meta.RequestID
		}
		if meta.Observation != nil {
			if strings.HasPrefix(meta.Observation.SourceKey, "silo:") {
				event["server"] = "Silo"
			} else if strings.HasPrefix(meta.Observation.SourceKey, "jellyfin:") {
				event["server"] = "Jellyfin"
			} else if strings.HasPrefix(meta.Observation.SourceKey, "plex:") {
				event["server"] = "Plex"
			} else if strings.HasPrefix(meta.Observation.SourceKey, model.DirectVideoKeyPrefix) {
				event["server"] = "Scrobble API"
			}
		}
		if fmt.Sprint(event["server"]) == "Unknown" && !model.IsReadingMediaType(fmt.Sprint(event["media_type"])) && meta.TokenHash != "" {
			event["server"] = "Scrobble API"
		}
	}
	event["source_type"] = eventSourceType(fmt.Sprint(event["server"]))
	mediaType := fmt.Sprint(event["media_type"])
	if model.IsReadingMediaType(mediaType) {
		if meta != nil && meta.ReadingInputJSON != "" {
			event["reading_input"] = json.RawMessage(meta.ReadingInputJSON)
		}
		if prefix := trackerIDPrefix(fmt.Sprint(event["tracker"])); prefix == "mal" {
			event["unsupported_fields"] = []string{"num_times_reread"}
		}
		if title := s.readingCatalogTitle(ctx, fmt.Sprint(event["user_id"]), fmt.Sprint(event["media_item_id"]), mediaType); title != "" {
			event["media_title"] = title
		}
	}
	if meta != nil && meta.PreviousProgress != nil {
		event["previous_progress"] = *meta.PreviousProgress
	}
	if strings.HasPrefix(fmt.Sprint(event["media_type"]), "rate_") && meta != nil && meta.RatingChange != nil {
		event["score"] = meta.RatingChange.Score
		event["progress_diff"] = fmt.Sprintf("Rating %.1f/10", meta.RatingChange.Score)
		if meta.RatingChange.Score == 0 {
			event["progress_diff"] = "Rating removed"
		}
	}
	if meta != nil && meta.UndoSnapshot != nil {
		snapshot := meta.UndoSnapshot
		undoBlocked := snapshot.UndoBlockedBy != ""
		event["undo_blocked"] = undoBlocked
		if undoBlocked {
			event["undo_blocked_by"] = snapshot.UndoBlockedBy
		}
		event["can_undo"] = event["status"] == "completed" && snapshot.UndoneAt == nil && !undoBlocked && s.isUndoSupported(fmt.Sprint(event["tracker"]), fmt.Sprint(event["media_type"]), snapshot)
		event["undo_before"] = snapshot.Before
		// History writes save an empty After until the tracker confirms the
		// result. That placeholder is unknown, rather than progress reset to 0.
		// An observed absence and a removed rating still have explicit markers.
		if (event["status"] == "completed" || event["status"] == "undone" || event["status"] == "deleted" || event["status"] == "superseded") && (snapshot.After.Exists || snapshot.After.WatchStateComplete || snapshot.After.Score != nil) {
			event["sync_after"] = snapshot.After
		}
	}
	if meta != nil && meta.EventStates != nil {
		state := meta.EventStates
		event["sync_before"] = state.Before
		event["sync_after"] = state.After
		if model.IsReadingMediaType(mediaType) && event["undo_before"] == nil && state.Before.Exists && reflect.DeepEqual(state.Before, state.After) {
			if event["status"] == "completed" || (event["status"] == "superseded" && matchesReadingRemoteState(event, state.Before)) {
				event["sync_result"] = "already_current"
			}
		}
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType != "show" && mediaType != "series" && mediaType != "edit_show" {
		return
	}
	// Timeline states describe one native season. The persisted snapshots stay
	// complete for Undo; SIMKL's series-wide counter has its own explicit name.
	type seasonState struct {
		database.TrackerState
		Progress           *int                      `json:"progress"`
		ProgressSeason     *int                      `json:"progress_season,omitempty"`
		ProgressScope      string                    `json:"progress_scope"`
		SeriesWatchedCount *int                      `json:"series_watched_count,omitempty"`
		Episodes           []database.TrackerEpisode `json:"episodes"`
	}
	keys := []string{"sync_after", "sync_before", "undo_before"}
	states := make(map[string]database.TrackerState)
	for _, key := range keys {
		if state, ok := event[key].(database.TrackerState); ok {
			states[key] = state
		}
	}
	var fallbackSeason *int
	seasons := make(map[int]bool)
	for _, key := range keys {
		state, exists := states[key]
		if !exists {
			continue
		}
		if fallbackSeason == nil && state.ProgressSeason != nil && *state.ProgressSeason >= 0 {
			fallbackSeason = state.ProgressSeason
		}
		for _, episode := range state.Episodes {
			if episode.Season >= 0 && episode.Number > 0 {
				seasons[episode.Season] = true
			}
		}
	}
	if fallbackSeason == nil {
		sourceSeason, ok := event["season_number"].(int)
		if !ok {
			sourceSeason, _ = event["season"].(int)
		}
		if sourceSeason < 0 {
			sourceSeason = 1
		}
		var deltaSeason *int
		beforeState, hasBefore := states["sync_before"]
		if !hasBefore {
			beforeState, hasBefore = states["undo_before"]
		}
		afterState, hasAfter := states["sync_after"]
		if hasBefore && hasAfter {
			deltaSeasons := make(map[int]bool)
			beforeMap := make(map[database.TrackerEpisode]bool, len(beforeState.Episodes))
			for _, ep := range beforeState.Episodes {
				beforeMap[ep] = true
			}
			for _, ep := range afterState.Episodes {
				if !beforeMap[ep] {
					deltaSeasons[ep.Season] = true
				}
			}
			afterMap := make(map[database.TrackerEpisode]bool, len(afterState.Episodes))
			for _, ep := range afterState.Episodes {
				afterMap[ep] = true
			}
			for _, ep := range beforeState.Episodes {
				if !afterMap[ep] {
					deltaSeasons[ep.Season] = true
				}
			}
			if len(deltaSeasons) == 1 {
				for s := range deltaSeasons {
					sCopy := s
					deltaSeason = &sCopy
				}
			}
		}
		if deltaSeason != nil {
			if seasons[sourceSeason] || len(seasons) == 1 {
				fallbackSeason = deltaSeason
			}
		} else if len(seasons) == 1 {
			// Older mapped events can name source S2 while their native
			// snapshot contains only destination S1 episodes.
			for season := range seasons {
				sCopy := season
				fallbackSeason = &sCopy
			}
		} else if !hasAfter && seasons[sourceSeason] {
			fallbackSeason = &sourceSeason
		} else if len(seasons) == 0 {
			// An observed empty list still has zero progress in any season.
			empty := len(states) > 0
			for _, state := range states {
				empty = empty && state.Progress == 0
			}
			if empty {
				fallbackSeason = &sourceSeason
			}
		}
	}
	for _, key := range keys {
		state, exists := states[key]
		if !exists {
			continue
		}
		season := fallbackSeason
		if state.ProgressSeason != nil && *state.ProgressSeason >= 0 {
			season = state.ProgressSeason
		}
		projected := seasonState{TrackerState: state, ProgressSeason: season, ProgressScope: "season"}
		if strings.EqualFold(fmt.Sprint(event["tracker"]), "simkl") {
			count := state.Progress
			projected.SeriesWatchedCount = &count
		}
		if season != nil {
			progress := 0
			episodes := make([]database.TrackerEpisode, 0)
			seen := make(map[int]bool)
			for _, episode := range state.Episodes {
				if episode.Season == *season && episode.Number > 0 && !seen[episode.Number] {
					seen[episode.Number] = true
					episodes = append(episodes, episode)
					progress = max(progress, episode.Number)
				}
			}
			known := !state.Exists || len(episodes) > 0 || state.WatchStateComplete && (len(state.Episodes) > 0 || state.Progress == 0)
			if known {
				projected.Progress, projected.Episodes = &progress, episodes
			}
		}
		event[key] = projected
	}
	// Never leave an unscoped legacy count as a competing episode value.
	delete(event, "previous_progress")
	for _, key := range []string{"sync_before", "undo_before"} {
		if state, ok := event[key].(seasonState); ok {
			if state.Progress != nil {
				event["previous_progress"] = *state.Progress
			}
			break
		}
	}
}

