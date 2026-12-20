package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/go-jellyfin"
)

// runJellyfinScan reconciles the selected Jellyfin profile. Poll uses a durable
// playback checkpoint; full scans walk all played episodes and movies.
func (s *Server) runJellyfinScan(w http.ResponseWriter, r *http.Request, conn *model.MediaConnection, recent bool) {
	if conn.RemoteUserID == "" || conn.RemoteUsername == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Select a Jellyfin profile in Connections first"})
		return
	}
	apiKey, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil || apiKey == "" {
		writeError(w, http.StatusBadGateway, "Unable to decrypt Jellyfin credentials")
		return
	}
	if !recent {
		if removed, err := s.outboxRepo.RemoveExactPendingDuplicates(r.Context(), conn.UserID); err != nil {
			s.Log("WARN", fmt.Sprintf("Jellyfin full scan could not remove exact pending duplicates: %v", err))
		} else if removed > 0 {
			s.Log("INFO", fmt.Sprintf("Jellyfin full scan removed %d exact pending playback duplicates", removed))
		}
	}
	r = s.refreshScanWatchlist(r, "jellyfin")
	r = s.refreshScanServerRatings(r, "jellyfin")
	started := time.Now().UTC()
	rules, err := s.db.GetSyncRules(r.Context(), conn.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read Jellyfin playback rules")
		return
	}
	checkpointKey := fmt.Sprintf("jellyfin_playback_checkpoint_%s_%s", conn.UserID, conn.ID)
	var watermarks playbackCheckpoints
	var genericTrackers []model.TrackerAuth
	baseCheckpointUnix := int64(0)
	cutoff := time.Time{}
	if recent {
		genericTrackers, err = s.db.GetTrackersByUserID(r.Context(), conn.UserID)
		if err != nil {
			writeError(w, 500, "Could not read Jellyfin destinations")
			return
		}
		watermarks, err = s.playbackCheckpoints(r.Context(), checkpointKey, conn, genericTrackers)
		if err != nil {
			writeError(w, 500, "Could not load Jellyfin playback routes")
			return
		}
		stored, err := watermarks.load(r.Context(), s.db)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not read Jellyfin poll checkpoint")
			return
		}
		cutoff = started.Add(-5 * time.Minute)
		if unix, parseErr := strconv.ParseInt(stored, 10, 64); parseErr == nil && unix > 0 {
			baseCheckpointUnix = unix
			cutoff = time.Unix(unix, 0).UTC().Add(-10 * time.Minute)
		}
	}
	scanMode := "full"
	if recent {
		scanMode = "recent_history"
	}
	contScope := scanContinuationScope{
		DestinationScope:   watermarks.signature,
		Provider:           "jellyfin",
		UserID:             conn.UserID,
		ConnectionID:       conn.ID,
		ServerURL:          conn.ServerURL,
		ProfileID:          conn.RemoteUserID,
		ProfileUser:        conn.RemoteUsername,
		Mode:               scanMode,
		AllowedLibs:        conn.AllowedLibs,
		BaseCheckpointUnix: baseCheckpointUnix,
	}
	contKey := scanContinuationKey("jellyfin", scanMode, conn.UserID, conn.ID)
	contState, resumeCursor, contSince, contUntil, resumed, contStatus, contErrMsg := s.loadScanContinuation(r.Context(), contKey, contScope, r.URL.Query().Get("cursor"))
	if contErrMsg != "" {
		writeError(w, contStatus, contErrMsg)
		return
	}
	sinceTime := cutoff
	untilTime := started
	originUnix := started.Unix()
	initialCursor := ""
	if resumed {
		initialCursor = resumeCursor
		if contSince > 0 {
			sinceTime = time.Unix(contSince, 0).UTC()
		} else {
			sinceTime = time.Time{}
		}
		if contUntil > 0 {
			originUnix = contUntil
			untilTime = time.Unix(contUntil, 0).UTC()
		}
	}
	sinceUnix := int64(0)
	if !sinceTime.IsZero() {
		sinceUnix = sinceTime.Unix()
	}
	mode := "full"
	if recent {
		mode = "poll"
	}
	module := "SCAN"
	if recent {
		module = "POLL"
	}
	trigger := ScanTriggerFromContext(r.Context())
	if trigger == TriggerManual {
		if r.URL.Query().Get("scheduled") == "true" || r.URL.Path == "/scheduled-scan" {
			trigger = TriggerScheduled
		}
	}
	scheduled := (trigger == TriggerScheduled)

	reg := s.ProviderRegistry()
	if reg == nil {
		writeError(w, http.StatusInternalServerError, "Provider registry not initialized")
		return
	}
	libMod, ok := reg.GetLibrary("jellyfin")
	if !ok {
		writeError(w, http.StatusInternalServerError, "Jellyfin library provider is not registered")
		return
	}
	var scopes []string
	if strings.TrimSpace(conn.AllowedLibs) != "" {
		_ = json.Unmarshal([]byte(conn.AllowedLibs), &scopes)
	}
	libConn, openErr := libMod.OpenConnection(r.Context(), contracts.ConnectionBinding{
		ConnectionID: conn.ID,
		ServerURL:    conn.ServerURL,
		UserID:       conn.UserID,
		ProfileID:    conn.RemoteUserID,
		Token:        apiKey,
		Scopes:       scopes,
	})
	if openErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Jellyfin connection failed: %v", openErr))
		return
	}

	scanPageBudget := s.scanPageLimit()
	checked, queued, reviews := 0, 0, 0
	scanContext, historyCollector := withScanHistoryBatches(r.Context(), "jellyfin", conn.ID)
	r = r.WithContext(scanContext)
	skippedReasons := make(map[string]int)
	retryMetadataLookup := false
	metaIncompleteCoverage := false
	sourceExhausted := false
	var coverageWarnings []string
	var verifiedAnchors []scanAnchor
	var attemptAnchors []scanAnchor
	if resumed {
		baseReq := contracts.ScanRequest{
			Trigger:           string(trigger),
			Limit:             100,
			Since:             sinceTime,
			Until:             untilTime,
			RecentHistoryOnly: recent,
			PlaybackThreshold: playbackThreshold(rules),
			VerifyExclusions:  syncRulesHaveExclusions(rules),
		}
		var realignWarns []string
		var realignCode int
		var realignErr string
		var anchorIncomplete bool
		initialCursor, verifiedAnchors, anchorIncomplete, realignWarns, realignCode, realignErr = s.realignScanContinuation(r.Context(), libConn, baseReq, contState, initialCursor)
		if realignErr != "" {
			writeError(w, realignCode, realignErr)
			return
		}
		if anchorIncomplete {
			metaIncompleteCoverage = true
			retryMetadataLookup = true
		}
		if len(realignWarns) > 0 {
			metaIncompleteCoverage = true
			retryMetadataLookup = true
			coverageWarnings = append(coverageWarnings, realignWarns...)
		}
	}
	observations := make(map[string]model.PlaybackObservation)
	cursor := initialCursor
	nextCursor := ""
	overlapCursor := ""
	seenCursors := make(map[string]struct{})
	if cursor != "" {
		seenCursors[cursor] = struct{}{}
	}
	for pageIdx := 0; pageIdx < scanPageBudget; pageIdx++ {
		if err := r.Context().Err(); err != nil {
			writeError(w, http.StatusRequestTimeout, "Jellyfin scan cancelled")
			return
		}
		page, readErr := libConn.ReadObservations(r.Context(), contracts.ScanRequest{
			Trigger:           string(trigger),
			Cursor:            cursor,
			Limit:             100,
			Since:             sinceTime,
			Until:             untilTime,
			RecentHistoryOnly: recent,
			PlaybackThreshold: playbackThreshold(rules),
			VerifyExclusions:  syncRulesHaveExclusions(rules),
		})
		if readErr != nil {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Jellyfin scan failed: %v", readErr))
			return
		}
		if anc, ok := makeScanAnchor(cursor, page); ok {
			attemptAnchors = append(attemptAnchors, anc)
		}
		if page.IncompleteCoverage {
			metaIncompleteCoverage = true
			retryMetadataLookup = true
		}
		if len(page.CoverageWarnings) > 0 {
			metaIncompleteCoverage = true
			retryMetadataLookup = true
			coverageWarnings = append(coverageWarnings, page.CoverageWarnings...)
		}
		for i := range page.Observations {
			obs := page.Observations[i]
			itemID := obs.SourceKey
			if obs.ScanMeta != nil && obs.ScanMeta.ExternalItemID != "" {
				itemID = obs.ScanMeta.ExternalItemID
			}
			watchedKey := ""
			if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
				watchedKey = obs.WatchedAt.UTC().Format(time.RFC3339Nano)
			}
			playCount := 0
			if obs.ScanMeta != nil {
				playCount = obs.ScanMeta.PlayCount
			}
			key := fmt.Sprintf("%s|%s|%d|%d|%d", itemID, watchedKey, playCount, obs.SeasonNumber, obs.EpisodeNumber)
			observations[key] = obs
		}
		if !page.HasMore {
			sourceExhausted = true
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Jellyfin scan failed: stalled pagination cursor %q", page.NextCursor))
			return
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Jellyfin scan failed: repeated pagination cursor %q", page.NextCursor))
			return
		}
		seenCursors[page.NextCursor] = struct{}{}
		if pageIdx == scanPageBudget-1 {
			nextCursor = page.NextCursor
			if cursor != "" && cursor != initialCursor {
				overlapCursor = cursor
			}
			break
		}
		cursor = page.NextCursor
	}
	truncatedByPageBudget := !sourceExhausted
	incompleteCoverage := metaIncompleteCoverage || truncatedByPageBudget
	if truncatedByPageBudget {
		retryMetadataLookup = true
		coverageWarnings = append(coverageWarnings, fmt.Sprintf("Jellyfin scan reached %d-page limit with unread items remaining", scanPageBudget))
	}
	keys := make([]string, 0, len(observations))
	for key := range observations {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, right := observations[keys[i]], observations[keys[j]]
		if left.WatchedAt != nil && right.WatchedAt != nil && !left.WatchedAt.Equal(*right.WatchedAt) {
			return left.WatchedAt.Before(*right.WatchedAt)
		}
		if (left.WatchedAt == nil) != (right.WatchedAt == nil) {
			return left.WatchedAt == nil
		}
		if left.SeasonNumber != right.SeasonNumber {
			return left.SeasonNumber < right.SeasonNumber
		}
		if left.EpisodeNumber != right.EpisodeNumber {
			return left.EpisodeNumber < right.EpisodeNumber
		}
		return keys[i] < keys[j]
	})

	for _, key := range keys {
		obs := observations[key]
		checked++
		if obs.ScanMeta == nil {
			if genericTrackers == nil {
				var trkErr error
				genericTrackers, trkErr = s.db.GetTrackersByUserID(r.Context(), conn.UserID)
				if trkErr != nil {
					writeError(w, http.StatusInternalServerError, fmt.Sprintf("load trackers for user %s: %v", conn.UserID, trkErr))
					return
				}
			}
			q, rev, code, errMsg := s.processGenericLibraryObservation(r.Context(), conn, "jellyfin", genericTrackers, obs)
			if errMsg != "" {
				writeError(w, code, errMsg)
				return
			}
			queued += q
			reviews += rev
			continue
		}
		if obs.ScanMeta.MetadataError != "" {
			retryMetadataLookup = true
			skippedReasons[obs.ScanMeta.MetadataError]++
			continue
		}
		itemID := obs.ScanMeta.ExternalItemID
		if itemID == "" {
			itemID = obs.SourceKey
		}
		itemType := "Episode"
		if strings.EqualFold(obs.MediaType, "movie") {
			itemType = "Movie"
		}
		lastPlayed := ""
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
			lastPlayed = obs.WatchedAt.UTC().Format(time.RFC3339Nano)
		}
		payload := jellyfin.WebhookPayload{
			NotificationType:   jellyfin.NotificationPlaybackStop,
			UserID:             conn.RemoteUserID,
			Username:           conn.RemoteUsername,
			ItemID:             itemID,
			ItemType:           itemType,
			Name:               obs.ScanMeta.EpisodeTitle,
			SeriesName:         obs.SeriesTitle,
			SeasonNumber:       obs.SeasonNumber,
			EpisodeNumber:      obs.EpisodeNumber,
			ProviderIds:        jellyfinProviderIDsFromMap(obs.ScanMeta.SeriesProviderIDs),
			PlayedToCompletion: true,
			UtcTimestamp:       lastPlayed,
			LastPlayedDate:     lastPlayed,
			PlayCount:          obs.ScanMeta.PlayCount,
		}
		body, _ := json.Marshal(payload)
		obsCopy := obs
		ctx := withScanObservation(scanBatchSourceContext(r.Context(), itemID), &obsCopy)
		request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jellyfin/"+conn.WebhookSecret, bytes.NewReader(body)).WithContext(ctx)
		request = withScanPlayback(request, true)
		request.SetPathValue("secret", conn.WebhookSecret)
		response := httptest.NewRecorder()
		s.handleJellyfinWebhook(response, request)
		if response.Code >= http.StatusBadRequest {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Jellyfin item %s could not be synchronized: %s", itemID, strings.TrimSpace(response.Body.String())))
			return
		}
		var result struct {
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Retry   bool   `json:"retry"`
			Queued  int    `json:"queued_tasks"`
			Reviews int    `json:"reviews_created"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &result)
		queued += result.Queued
		reviews += result.Reviews
		if result.Status == "ignored" {
			reason := strings.TrimSpace(result.Reason)
			if reason == "" {
				reason = "Jellyfin event was ignored"
			}
			skippedReasons[reason]++
			if result.Retry || reason == "Could not determine the Jellyfin library for this item" || strings.HasPrefix(reason, "Could not verify") {
				metaIncompleteCoverage = true
				retryMetadataLookup = true
			}
		}
	}
	batchQueued, batchErr := historyCollector.flush(r.Context(), s)
	queued += batchQueued - len(historyCollector.entries)
	if batchErr != nil {
		writeError(w, http.StatusInternalServerError, "Could not queue Jellyfin saved episode batches: "+batchErr.Error())
		return
	}
	coverageComplete := sourceExhausted && !metaIncompleteCoverage && !retryMetadataLookup
	checkpointAdvanced := false
	continuationSaved := false
	if coverageComplete {
		if recent {
			if err := watermarks.save(r.Context(), s.db, originUnix); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not save Jellyfin poll checkpoint")
				return
			}
			checkpointAdvanced = true
		}
		if err := s.clearScanContinuation(r.Context(), contKey); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not clear Jellyfin scan continuation state")
			return
		}
	} else if truncatedByPageBudget && !metaIncompleteCoverage && nextCursor != "" {
		if err := s.saveScanContinuation(r.Context(), contKey, contScope, sinceUnix, originUnix, nextCursor, overlapCursor, mergeScanAnchors(verifiedAnchors, attemptAnchors)); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not save Jellyfin scan continuation state")
			return
		}
		continuationSaved = true
	}
	message := fmt.Sprintf("Jellyfin %s scan checked %d played items and queued %d tracker updates", mode, checked, queued)
	if len(skippedReasons) > 0 {
		reasons := make([]string, 0, len(skippedReasons))
		for reason, count := range skippedReasons {
			reasons = append(reasons, fmt.Sprintf("%s (%d)", reason, count))
		}
		sort.Strings(reasons)
		message += "; skipped: " + strings.Join(reasons, ", ")
	}
	if truncatedByPageBudget {
		message += "; page limit reached with unread items remaining"
	} else if !coverageComplete && len(coverageWarnings) > 0 {
		message += "; coverage incomplete"
	}
	if scheduled {
		if queued > 0 || reviews > 0 {
			s.Log("DEBUG", module, fmt.Sprintf("Scheduled Jellyfin %s scan completed for %q: %d queued, %d reviews", mode, conn.RemoteUsername, queued, reviews))
		} else {
			s.Log("DEBUG", module, fmt.Sprintf("Scheduled Jellyfin %s scan idle for %q: 0 queued (checked: %d)", mode, conn.RemoteUsername, checked))
		}
	} else {
		s.Log("INFO", module, fmt.Sprintf("Manual Jellyfin %s scan completed for %q: %d checked, %d queued, %d reviews", mode, conn.RemoteUsername, checked, queued, reviews))
		s.Log("DEBUG", module, fmt.Sprintf("Manual Jellyfin %s diagnostics for %q: %s", mode, conn.RemoteUsername, message))
	}
	if !recent && coverageComplete {
		if err := s.pushDangoRatingsToTrackers(r.Context(), conn.UserID); err != nil {
			s.Log("WARN", fmt.Sprintf("full scan: push dango ratings: %v", err))
		}
	}
	status := "ok"
	if !coverageComplete {
		status = "partial"
	}
	resp := map[string]any{
		"status":                    status,
		"server":                    "jellyfin",
		"mode":                      mode,
		"items_checked":             checked,
		"tasks_queued":              queued,
		"queued_tasks":              queued,
		"reviews_created":           reviews,
		"poll_checkpoint_advanced":  checkpointAdvanced,
		"has_more":                  truncatedByPageBudget,
		"incomplete_coverage":       !coverageComplete || incompleteCoverage,
		"resumed_from_continuation": resumed,
		"coverage_warnings":         coverageWarnings,
		"skipped_reasons":           skippedReasons,
		"message":                   message,
	}
	if continuationSaved && nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, resp)
}
