package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/google/uuid"
)

// ============================================================================
// Sync Engine Control Handlers
// ============================================================================

func (s *Server) handleSyncPause(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	s.isPaused.Store(true)
	if s.outboxEngine != nil {
		s.outboxEngine.Pause()
	}
	if err := s.db.SetSetting(r.Context(), "sync_paused", "true"); err != nil {
		s.Log("ERROR", fmt.Sprintf("Could not persist sync pause for user %q: %v", u.Username, err))
		writeError(w, http.StatusInternalServerError, "Sync is paused for this process but its pause state could not be persisted")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"message":     "Sync engine paused",
		"sync_paused": true,
	})
}

func (s *Server) handleSyncResume(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	if err := s.db.SetSetting(r.Context(), "sync_paused", "false"); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not persist sync resume; synchronization remains paused")
		return
	}
	s.isPaused.Store(false)
	if s.outboxEngine != nil {
		s.outboxEngine.Resume()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"message":     "Sync engine resumed",
		"sync_paused": false,
	})
}

type dryRunRequest struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) handleSyncDryRun(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	var req dryRunRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid dry-run request")
		return
	}

	if err := s.db.SetSetting(r.Context(), "sync_dry_run", strconv.FormatBool(req.Enabled)); err != nil {
		writeError(w, 500, "Could not persist simulation mode")
		return
	}
	s.isDryRun.Store(req.Enabled)
	if s.outboxEngine != nil {
		s.outboxEngine.SetDryRun(req.Enabled)
	}

	mode := "disabled"
	if req.Enabled {
		mode = "enabled"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"dry_run": req.Enabled,
		"message": fmt.Sprintf("Simulation mode (dry-run) %s", mode),
	})
}

func (s *Server) handleSyncReinitialize(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	mappingsReloaded := false
	if s.mappingsSvc != nil {
		if err := s.mappingsSvc.LoadFromDisk(); err == nil {
			mappingsReloaded = true
		} else if !errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("Could not reload AniBridge mappings: %v", err))
			return
		}
	}

	recovered := int64(0)
	if s.outboxRepo != nil {
		count, err := s.outboxRepo.RecoverStaleProcessing(r.Context(), time.Now().UTC().Add(-5*time.Minute))
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("Could not recover stale sync tasks: %v", err))
			return
		}
		recovered = count
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":                "ok",
		"message":               fmt.Sprintf("Mappings reloaded: %t; stale tasks recovered: %d", mappingsReloaded, recovered),
		"mappings_reloaded":     mappingsReloaded,
		"stale_tasks_recovered": recovered,
	})
}

func (s *Server) handleSyncFullScan(w http.ResponseWriter, r *http.Request) {
	s.runSyncFullScan(w, r, false)
}

func (s *Server) runSyncFullScan(w http.ResponseWriter, r *http.Request, scheduled bool) {
	u := UserFromContext(r.Context())
	recentHistoryOnly := r.URL.Query().Get("recent_history") == "1"
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	trigger := ScanTriggerFromContext(r.Context())
	if scheduled {
		trigger = TriggerScheduled
	}
	r = r.WithContext(WithScanTrigger(r.Context(), trigger))
	isScheduled := (trigger == TriggerScheduled)
	isNested := IsNestedScan(r.Context())
	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load media server connections")
		return
	}

	targetSource := strings.TrimSpace(r.URL.Query().Get("source"))
	if conn, libMod, ok := s.matchModularLibraryScan(conns, targetSource); ok {
		s.runModularLibraryScan(w, r, u, libMod.Describe().ID, trigger, conn, libMod)
		return
	}
	var plexConn *model.MediaConnection
	for i := range conns {
		if (targetSource == "" || targetSource == "plex") && conns[i].IsActive && conns[i].ServerType == "plex" {
			plexConn = &conns[i]
			break
		}
	}

	if plexConn == nil {
		for i := range conns {
			if (targetSource == "" || targetSource == "jellyfin") && conns[i].IsActive && conns[i].ServerType == "jellyfin" {
				s.runJellyfinScan(w, r, &conns[i], recentHistoryOnly)
				return
			}
		}
		s.Log("WARN", fmt.Sprintf("Full scan requested by user %s but no active media server connection found", u.Username))
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Full scan did not run: connect an active media server first"})
		return
	}
	expectedPlexUser := configuredPlexUsername(plexConn, u)
	if expectedPlexUser == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Full scan did not run: select the Plex profile that belongs to this Dango user"})
		return
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync exclusion rules")
		return
	}

	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load tracker configuration")
		return
	}
	enabledTrackers, allMissingClientID := s.enabledTrackerNames(trackers)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Full scan did not run: no enabled trackers have valid credentials", "missing_client_id": allMissingClientID})
		return
	}
	rawToken, err := crypto.Decrypt(plexConn.ServerToken, s.encKey)
	if err != nil || rawToken == "" {
		writeError(w, http.StatusBadGateway, "Unable to decrypt Plex connection credentials")
		return
	}
	if !recentHistoryOnly {
		if removed, err := s.outboxRepo.RemoveExactPendingDuplicates(r.Context(), u.ID); err != nil {
			s.Log("WARN", fmt.Sprintf("Plex full scan could not remove exact pending duplicates: %v", err))
		} else if removed > 0 {
			s.Log("INFO", fmt.Sprintf("Plex full scan removed %d exact pending playback duplicates", removed))
		}
	}
	r = s.refreshScanWatchlist(r, "plex")
	r = s.refreshScanServerRatings(r, "plex")
	profileIdentity := s.boundPlexIdentity(r.Context(), rawToken, plexConn, expectedPlexUser)
	if len(profileIdentity.Aliases) > 1 || len(profileIdentity.AccountIDs) > 0 {
		s.Log("DEBUG", fmt.Sprintf("Resolved configured Plex profile %q to Plex identity aliases=%q account_ids=%v", expectedPlexUser, profileIdentity.Aliases, profileIdentity.AccountIDs))
	}

	manualProfileMatches, plexTokenUser := s.plexTokenMatchesProfile(r.Context(), rawToken, profileIdentity)
	if !manualProfileMatches {
		s.Log("WARN", fmt.Sprintf("Full scan will ignore Plex viewCount/lastViewedAt because token account %q does not match selected profile %q; matching playback history is still usable", plexTokenUser, profileIdentity.Aliases))
	}

	libConn, connErr := s.openPlexLibraryConn(r.Context(), plexConn, rawToken, profileIdentity, manualProfileMatches)
	if connErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed while connecting to Plex provider: %v", connErr))
		return
	}

	module := "SCAN"
	scanName := "Full scan"
	scanLabel := "full scan"
	if recentHistoryOnly {
		module = "POLL"
		scanName = "Poll scan"
		scanLabel = "poll scan"
	}
	if !isNested {
		if isScheduled {
			s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s started on %s for user %q", scanName, plexConn.ServerName, u.Username))
		} else {
			s.Log("INFO", module, fmt.Sprintf("Manual %s started on %s for user %q", scanName, plexConn.ServerName, u.Username))
			s.Log("DEBUG", module, fmt.Sprintf("Manual %s initialization: server=%s, user=%q", scanName, plexConn.ServerName, u.Username))
		}
	}

	minViewedAt := int64(0)
	pollStartedAt := time.Now().UTC()
	var watermarks playbackCheckpoints
	baseCheckpointUnix := int64(0)
	pollCheckpointUnix := int64(0)
	if recentHistoryOnly {
		// Poll scans use a durable per-user/per-Plex-connection checkpoint. Keep
		// a small overlap for Plex's timestamp granularity and delayed history
		// writes; the outbox idempotency key makes that overlap safe to replay.
		pollCheckpointKey := fmt.Sprintf("poll_history_checkpoint_%s_%s", u.ID, plexConn.ID)
		watermarks, err = s.playbackCheckpoints(r.Context(), pollCheckpointKey, plexConn, trackers)
		if err != nil {
			writeError(w, 500, "Could not load Plex playback routes")
			return
		}
		storedCheckpoint, checkpointErr := watermarks.load(r.Context(), s.db)
		if checkpointErr != nil {
			s.Log("ERROR", fmt.Sprintf("Poll scan could not read its Plex history checkpoint for %q: %v", expectedPlexUser, checkpointErr))
			writeError(w, http.StatusInternalServerError, "Could not read Poll Scan checkpoint")
			return
		}
		if storedCheckpoint != "" {
			pollCheckpointUnix, _ = strconv.ParseInt(storedCheckpoint, 10, 64)
			if pollCheckpointUnix > 0 {
				baseCheckpointUnix = pollCheckpointUnix
			}
		}
		if pollCheckpointUnix <= 0 {
			// On first use, only seed the recent activity window. Never backfill
			// the Plex account's entire history just because no cursor exists yet.
			pollCheckpointUnix = pollStartedAt.Add(-5 * time.Minute).Unix()
		}
		const pollHistoryOverlap = 10 * time.Minute
		minViewedAt = pollCheckpointUnix - int64(pollHistoryOverlap.Seconds())
		s.Log("DEBUG", fmt.Sprintf("Poll scan querying Plex history since %s for profile %q (checkpoint=%s, overlap=%s)",
			time.Unix(minViewedAt, 0).UTC().Format(time.RFC3339), expectedPlexUser,
			time.Unix(pollCheckpointUnix, 0).UTC().Format(time.RFC3339), pollHistoryOverlap))
	}

	scanMode := "full"
	if recentHistoryOnly {
		scanMode = "recent_history"
	}
	contScope := scanContinuationScope{
		DestinationScope:   watermarks.signature,
		Provider:           "plex",
		UserID:             u.ID,
		ConnectionID:       plexConn.ID,
		ServerURL:          plexConn.ServerURL,
		ProfileID:          plexConn.RemoteUserID,
		ProfileUser:        expectedPlexUser,
		Mode:               scanMode,
		AllowedLibs:        plexConn.AllowedLibs,
		BaseCheckpointUnix: baseCheckpointUnix,
	}
	contKey := scanContinuationKey("plex", scanMode, u.ID, plexConn.ID)
	contState, resumeCursor, contSince, contUntil, resumed, contStatus, contErrMsg := s.loadScanContinuation(r.Context(), contKey, contScope, r.URL.Query().Get("cursor"))
	if contErrMsg != "" {
		writeError(w, contStatus, contErrMsg)
		return
	}

	var sinceTime time.Time
	if minViewedAt > 0 {
		sinceTime = time.Unix(minViewedAt, 0).UTC()
	}
	untilTime := pollStartedAt
	originUnix := pollStartedAt.Unix()
	initialCursor := ""
	if resumed {
		initialCursor = resumeCursor
		if contSince > 0 {
			minViewedAt = contSince
			sinceTime = time.Unix(contSince, 0).UTC()
		} else {
			minViewedAt = 0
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

	scanPageBudget := s.scanPageLimit()
	var allObs []model.PlaybackObservation
	var manualScanFailures []string
	var verifiedAnchors []scanAnchor
	var attemptAnchors []scanAnchor
	metaIncompleteCoverage := false
	sourceExhausted := false
	if resumed {
		baseReq := contracts.ScanRequest{
			Trigger:               string(trigger),
			Since:                 sinceTime,
			Until:                 untilTime,
			Limit:                 500,
			RecentHistoryOnly:     recentHistoryOnly,
			IncludeManualSections: true,
			IncludeActiveSessions: false,
			PlaybackThreshold:     playbackThreshold(rules),
			VerifyExclusions:      syncRulesHaveExclusions(rules),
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
		}
		if len(realignWarns) > 0 {
			metaIncompleteCoverage = true
			manualScanFailures = append(manualScanFailures, realignWarns...)
		}
	}
	secCount := 0
	serverHistoryCount := 0
	staleHistoryRecords := 0
	matchingIdentityRecords := 0
	matchingIdentityPlayableRecords := 0
	historyUserNamesCount := 0
	var plexAccountIDs []int
	cursor := initialCursor
	nextCursor := ""
	overlapCursor := ""
	seenCursors := make(map[string]struct{})
	if cursor != "" {
		seenCursors[cursor] = struct{}{}
	}
	for pageIdx := 0; pageIdx < scanPageBudget; pageIdx++ {
		if err := r.Context().Err(); err != nil {
			writeError(w, http.StatusRequestTimeout, "Plex scan cancelled")
			return
		}
		page, readErr := libConn.ReadObservations(r.Context(), contracts.ScanRequest{
			Trigger:               string(trigger),
			Since:                 sinceTime,
			Until:                 untilTime,
			Cursor:                cursor,
			Limit:                 500,
			RecentHistoryOnly:     recentHistoryOnly,
			IncludeManualSections: true,
			IncludeActiveSessions: false,
			PlaybackThreshold:     playbackThreshold(rules),
			VerifyExclusions:      syncRulesHaveExclusions(rules),
		})
		if readErr != nil {
			s.Log("ERROR", fmt.Sprintf("Full scan could not load Plex watch history for profile %q: %v", expectedPlexUser, readErr))
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed while reading Plex watch history: %v", readErr))
			return
		}
		if anc, ok := makeScanAnchor(cursor, page); ok {
			attemptAnchors = append(attemptAnchors, anc)
		}
		if pageIdx == 0 {
			secCount = page.SectionCount
			serverHistoryCount = page.RawHistoryCount
			matchingIdentityRecords = page.MatchingIdentityHistory
			matchingIdentityPlayableRecords = page.MatchingIdentityPlayable
			historyUserNamesCount = page.HistoryUserNamesCount
			plexAccountIDs = append([]int(nil), page.HistoryAccountIDs...)
		}
		staleHistoryRecords += page.StaleRecords
		if page.IncompleteCoverage {
			metaIncompleteCoverage = true
		}
		if len(page.CoverageWarnings) > 0 {
			metaIncompleteCoverage = true
			manualScanFailures = append(manualScanFailures, page.CoverageWarnings...)
		}
		allObs = append(allObs, page.Observations...)
		if !page.HasMore {
			sourceExhausted = true
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed: stalled Plex cursor %q", page.NextCursor))
			return
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed: repeated Plex cursor %q", page.NextCursor))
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
		manualScanFailures = append(manualScanFailures, fmt.Sprintf("Plex scan reached %d-page limit with unread items remaining", scanPageBudget))
	}
	coverageComplete := sourceExhausted && !metaIncompleteCoverage
	if !recentHistoryOnly && !resumed {
		if err := s.writeLibrarySnapshot(r.Context(), u); err != nil {
			s.Log("WARN", fmt.Sprintf("Could not create pre-reconciliation library snapshot for %q: %v", u.Username, err))
		}
	}

	totalQueued := 0
	matchedHistory := 0
	matchedManual := 0
	reviewCount := 0
	var queueFailures []string
	libraryFailures := append([]string(nil), manualScanFailures...)
	missingClientIDs := make(map[string]struct{})
	skippedMediaTypes := make(map[string]int)
	skippedLibraries := make(map[string]int)
	skippedExclusions := make(map[string]int)

	type scanItem struct {
		stateKey           string
		ratingKey          string
		seriesTitle        string
		originalTitle      string
		seasonNum          int
		maxEpNum           int
		year               int
		libraryYear        int
		duration           int64
		libraryID          string
		libraryTitle       string
		lastViewedAt       time.Time
		isAnime            bool
		mediaType          string
		videoFormat        string
		seriesIDs          map[string]string
		posterURL          string
		seasonFullyWatched bool
	}

	groups := make(map[string]*scanItem)
	var genericObs []model.PlaybackObservation

	// Keep occurrences, including episode 1 and native catalog boundaries.
	for _, obs := range allObs {
		if obs.ScanMeta == nil {
			matchedHistory++
			genericObs = append(genericObs, obs)
			continue
		}
		if obs.ScanMeta.OriginKind == "manual" {
			matchedManual++
		} else {
			matchedHistory++
		}

		ratingKey := obs.ScanMeta.ExternalItemID
		if ratingKey == "" {
			ratingKey = obs.SourceKey
		}
		libraryAllowed, libraryErr := plexLibraryAllowed(plexConn.AllowedLibs, obs.ScanMeta.LibraryID, obs.ScanMeta.LibraryTitle)
		if libraryErr != nil {
			skippedLibraries["invalid Plex library selection"]++
			s.Log("ERROR", fmt.Sprintf("Full scan skipped %q because the saved Plex library selection is invalid: %v", obs.SeriesTitle, libraryErr))
			continue
		}
		if !libraryAllowed {
			skippedLibraries[obs.ScanMeta.LibraryTitle]++
			continue
		}
		if syncRulesHaveExclusions(rules) {
			if !obs.ScanMeta.MetadataVerified {
				skippedExclusions["metadata unavailable"]++
				s.Log("WARN", fmt.Sprintf("Full scan skipped %q because configured exclusion metadata could not be verified", obs.SeriesTitle))
				continue
			}
			if reason := syncExclusionReason(rules, obs.ScanMeta.Collections, obs.ScanMeta.Tags, obs.ScanMeta.Genres); reason != "" {
				skippedExclusions[reason]++
				s.Log("INFO", fmt.Sprintf("Full scan skipped excluded item %q (%s)", obs.SeriesTitle, reason))
				isAnime := plexLibraryIsAnime(obs.ScanMeta.LibraryTitle, obs.ScanMeta.Genres) || strings.EqualFold(obs.MediaType, "anime") || s.isCatalogAnimeSeries(obs.MediaType, obs.ScanMeta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber)
				mediaType := obs.MediaType
				if isAnime {
					mediaType = "anime"
				}
				targetTrackers := s.routedTrackersForConnection(r.Context(), plexConn, plexConn.UserID, obs.ScanMeta.LibraryTitle, obs.ScanMeta.LibraryID, mediaType, isAnime)
				sourceObs := obs
				if sourceObs.SourceKey == "" {
					sourceObs.SourceKey = plexConn.ServerType + ":" + plexConn.ID + ":" + ratingKey
				}
				s.recordExcludedTimelineEvents(r.Context(), plexConn.UserID, targetTrackers, mediaType, obs.MediaItemID, obs.SeriesTitle, obs.Year, obs.SeasonNumber, obs.EpisodeNumber, sourceVideoFormat(obs.ScanMeta.SourceMediaType), reason, canonicalScanIdempotencyKey(plexConn.UserID, plexConn.ID, plexConn.ServerType, sourceObs.SourceKey, "", obs.WatchedAt), &sourceObs)
				continue
			}
		}

		seriesTitle := obs.SeriesTitle
		seasonNum := obs.SeasonNumber
		epNum := obs.EpisodeNumber
		isMovie := strings.EqualFold(obs.MediaType, "movie") || sourceVideoFormat(obs.ScanMeta.SourceMediaType) == "movie"
		var groupKey string
		if isMovie {
			seasonNum = 1
			epNum = 1
			groupKey = fmt.Sprintf("movie_%s", ratingKey)
		} else {
			if seasonNum < 0 {
				seasonNum = 1
			}
			seriesKey := obs.ScanMeta.SeriesKey
			if seriesKey == "" {
				seriesKey = seriesTitle
			}
			groupKey = fmt.Sprintf("show_%s_S%d", seriesKey, seasonNum)
		}

		viewedAt := time.Time{}
		viewedUnix := int64(0)
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
			viewedAt = obs.WatchedAt.UTC()
			viewedUnix = viewedAt.Unix()
		}
		occurrenceKey := fmt.Sprintf("%s|%s|%d", groupKey, ratingKey, viewedUnix)
		if _, exists := groups[occurrenceKey]; exists {
			continue
		}

		isAnime := plexLibraryIsAnime(obs.ScanMeta.LibraryTitle, obs.ScanMeta.Genres) || strings.EqualFold(obs.MediaType, "anime") || s.isCatalogAnimeSeries(obs.MediaType, obs.ScanMeta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber)
		mediaType := "show"
		if isAnime {
			mediaType = "anime"
		} else if isMovie {
			mediaType = "movie"
		}

		groups[occurrenceKey] = &scanItem{
			stateKey:           groupKey,
			ratingKey:          ratingKey,
			seriesTitle:        seriesTitle,
			originalTitle:      obs.ScanMeta.OriginalSeriesTitle,
			seasonNum:          seasonNum,
			maxEpNum:           epNum,
			year:               obs.Year,
			libraryYear:        obs.Year,
			duration:           obs.ScanMeta.Duration,
			libraryID:          obs.ScanMeta.LibraryID,
			libraryTitle:       obs.ScanMeta.LibraryTitle,
			lastViewedAt:       viewedAt,
			isAnime:            isAnime,
			mediaType:          mediaType,
			videoFormat:        sourceVideoFormat(obs.ScanMeta.SourceMediaType),
			seriesIDs:          obs.ScanMeta.SeriesProviderIDs,
			posterURL:          obs.ScanMeta.PosterURL,
			seasonFullyWatched: obs.ScanMeta.SeasonFullyWatched,
		}
	}
	if matchedHistory == 0 && matchedManual == 0 {
		if staleHistoryRecords > 0 {
			s.Log("DEBUG", fmt.Sprintf("Poll scan discarded %d Plex history record(s) older than its checkpoint overlap", staleHistoryRecords))
		}
		sort.Ints(plexAccountIDs)
		scanLabel := "Full scan"
		if recentHistoryOnly {
			scanLabel = "Poll scan"
		}
		noMatchLevel := "DEBUG"
		if !manualProfileMatches || !coverageComplete || len(manualScanFailures) > 0 {
			noMatchLevel = "WARN"
		}
		s.Log(noMatchLevel, fmt.Sprintf("%s found no watched items for configured Plex identity %q (Home account IDs %v) among %d server history records (history account IDs %v; %d distinct userName values; %d matching identity records, %d episodes/movies; token profile %q matches=%t; library errors=%d)", scanLabel, profileIdentity.Aliases, profileIdentity.AccountIDs, serverHistoryCount, plexAccountIDs, historyUserNamesCount, matchingIdentityRecords, matchingIdentityPlayableRecords, plexTokenUser, manualProfileMatches, len(manualScanFailures)))
		message := "No watched items matched the selected Plex profile; no data was synchronized"
		if recentHistoryOnly {
			message = fmt.Sprintf("No new watched episodes since %s for %q", time.Unix(minViewedAt, 0).UTC().Format(time.RFC3339), expectedPlexUser)
		}
		if !manualProfileMatches {
			message += ". The Plex token cannot read this profile's manually watched state"
		}
		if len(manualScanFailures) > 0 {
			message += fmt.Sprintf(". %d Plex library queries failed", len(manualScanFailures))
		} else if !coverageComplete {
			message += ". Source coverage was incomplete"
		}
		checkpointAdvanced := false
		continuationSaved := false
		if coverageComplete && manualProfileMatches && len(manualScanFailures) == 0 {
			if recentHistoryOnly {
				if err := watermarks.save(r.Context(), s.db, originUnix); err != nil {
					s.Log("ERROR", fmt.Sprintf("Poll scan could not advance its Plex checkpoint for %q: %v", expectedPlexUser, err))
					writeError(w, http.StatusInternalServerError, "Poll Scan finished but could not save its checkpoint")
					return
				}
				checkpointAdvanced = true
			}
			if err := s.clearScanContinuation(r.Context(), contKey); err != nil {
				writeError(w, http.StatusInternalServerError, "Scan finished but could not clear its continuation state")
				return
			}
		} else if truncatedByPageBudget && !metaIncompleteCoverage && nextCursor != "" {
			if err := s.saveScanContinuation(r.Context(), contKey, contScope, sinceUnix, originUnix, nextCursor, overlapCursor, mergeScanAnchors(verifiedAnchors, attemptAnchors)); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not save Plex scan continuation state")
				return
			}
			continuationSaved = true
		}
		status := "empty"
		if !coverageComplete || len(manualScanFailures) > 0 || !manualProfileMatches {
			status = "partial"
		}
		if !recentHistoryOnly && coverageComplete && len(manualScanFailures) == 0 {
			if err := s.pushDangoRatingsToTrackers(r.Context(), u.ID); err != nil {
				s.Log("WARN", fmt.Sprintf("full scan: push dango ratings: %v", err))
			}
		}
		if !isNested {
			if isScheduled {
				s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s idle on %s for profile %q: 0 new items", scanLabel, plexConn.ServerName, expectedPlexUser))
			} else {
				s.Log("INFO", module, fmt.Sprintf("Manual %s completed on %s for profile %q: 0 sync tasks, 0 reviews", scanLabel, plexConn.ServerName, expectedPlexUser))
				s.Log("DEBUG", module, fmt.Sprintf("Manual %s diagnostics for profile %q: 0 history records matched, 0 groups processed", scanLabel, expectedPlexUser))
			}
		}
		resp := map[string]any{
			"status":                              status,
			"scan_mode":                           map[bool]string{true: "recent_history", false: "full"}[recentHistoryOnly],
			"libraries_scanned":                   secCount,
			"history_items":                       0,
			"history_items_before_filters":        0,
			"history_records_outside_poll_window": staleHistoryRecords,
			"poll_checkpoint_advanced":            checkpointAdvanced,
			"has_more":                            truncatedByPageBudget,
			"incomplete_coverage":                 !coverageComplete || incompleteCoverage,
			"resumed_from_continuation":           resumed,
			"manual_watch_items":                  0,
			"server_history_items":                serverHistoryCount,
			"plex_account_ids":                    plexAccountIDs,
			"history_usernames":                   historyUserNamesCount,
			"matching_identity_history":           matchingIdentityRecords,
			"matching_identity_playable_history":  matchingIdentityPlayableRecords,
			"matched_profile_aliases":             profileIdentity.Aliases,
			"matched_profile_account_ids":         profileIdentity.AccountIDs,
			"manual_profile_matches":              manualProfileMatches,
			"library_errors":                      manualScanFailures,
			"queued_tasks":                        0,
			"tasks_queued":                        0,
			"reviews_created":                     0,
			"message":                             message,
		}
		if continuationSaved && nextCursor != "" {
			resp["next_cursor"] = nextCursor
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	for _, obs := range genericObs {
		q, rev, code, errMsg := s.processGenericLibraryObservation(r.Context(), plexConn, "plex", trackers, obs)
		if errMsg != "" {
			writeError(w, code, errMsg)
			return
		}
		totalQueued += q
		reviewCount += rev
	}

	// Apply source observations in viewing order, rather than episode-number
	// order: a final episode can be followed by episode 1 of a new cycle.
	orderedGroups := make([]*scanItem, 0, len(groups))
	for _, it := range groups {
		orderedGroups = append(orderedGroups, it)
	}
	sort.Slice(orderedGroups, func(i, j int) bool {
		if !orderedGroups[i].lastViewedAt.Equal(orderedGroups[j].lastViewedAt) {
			return orderedGroups[i].lastViewedAt.Before(orderedGroups[j].lastViewedAt)
		}
		if orderedGroups[i].seriesTitle != orderedGroups[j].seriesTitle {
			return strings.ToLower(orderedGroups[i].seriesTitle) < strings.ToLower(orderedGroups[j].seriesTitle)
		}
		if orderedGroups[i].seasonNum != orderedGroups[j].seasonNum {
			return orderedGroups[i].seasonNum < orderedGroups[j].seasonNum
		}
		if orderedGroups[i].maxEpNum != orderedGroups[j].maxEpNum {
			return orderedGroups[i].maxEpNum < orderedGroups[j].maxEpNum
		}
		return orderedGroups[i].ratingKey < orderedGroups[j].ratingKey
	})
	scanContext, historyCollector := withScanHistoryBatches(r.Context(), "plex", plexConn.ID)
	r = r.WithContext(scanContext)
	for _, it := range orderedGroups {
		mediaTrackers, mediaMissingClientID := s.enabledTrackerNames(trackers, it.mediaType)
		if len(mediaTrackers) == 0 && len(mediaMissingClientID) == 0 {
			skippedMediaTypes[it.mediaType]++
		}
		for _, tracker := range mediaMissingClientID {
			missingClientIDs[tracker] = struct{}{}
		}
		targetTrackers := s.FilterTrackersForConnection(r.Context(), plexConn, it.libraryTitle, it.libraryID, it.isAnime, mediaTrackers)
		if len(mediaTrackers) > 0 && len(targetTrackers) == 0 {
			skippedLibraries[it.libraryTitle]++
			// An explicit empty/unknown routing entry means the library is ignored.
			// Do not let it appear in the synced media library without any target.
			continue
		}

		// Cross-reference all Plex identifiers with the offline community graph.
		var mapped *mappings.Entry
		mappingSource := ""
		if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
			mapped, it.seasonNum, mappingSource = resolvePlaybackMapping(s.mappingsSvc, it.mediaType, it.seriesIDs, it.seriesTitle, it.originalTitle, it.seasonNum, it.maxEpNum)
		}
		resolvedTVDB, resolvedTMDB := it.seriesIDs["tvdb"], it.seriesIDs["tmdb"]
		resolvedAniDB, resolvedIMDb := it.seriesIDs["anidb"], it.seriesIDs["imdb"]
		if mapped != nil {
			if resolvedTVDB == "" {
				resolvedTVDB = mapped.TVDBID
			}
			if resolvedTMDB == "" {
				resolvedTMDB = mapped.TMDBID
			}
			if resolvedAniDB == "" {
				resolvedAniDB = mapped.AniDBID
			}
			if resolvedIMDb == "" {
				resolvedIMDb = mapped.IMDbID
			}
		}
		if strings.EqualFold(it.mediaType, "anime") {
			if mapped == nil {
				s.Log("WARN", fmt.Sprintf("AniBridge full-scan miss: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q season=%d episode=%d", it.seriesTitle, it.seriesIDs["tvdb"], it.seriesIDs["tmdb"], it.seriesIDs["anidb"], it.seriesIDs["imdb"], it.seasonNum, it.maxEpNum))
			} else {
				s.Log("INFO", fmt.Sprintf("AniBridge full-scan match via %s: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q; mapped TVDB=%q MAL=%d AniList=%d TMDB=%q S%02dE%02d", mappingSource, it.seriesTitle, it.seriesIDs["tvdb"], it.seriesIDs["tmdb"], it.seriesIDs["anidb"], it.seriesIDs["imdb"], resolvedTVDB, mapped.MALID, mapped.AniListID, resolvedTMDB, it.seasonNum, it.maxEpNum))
			}
		}

		sourceKey := ""
		var observation *model.PlaybackObservation
		if !it.lastViewedAt.IsZero() {
			observation, err = s.db.ObserveSourcePlayback(r.Context(), "plex", u.ID, plexConn.ID, it.ratingKey, "", it.lastViewedAt, it.lastViewedAt.Unix(), playbackMatchingWindow(it.duration))
			if err != nil {
				queueFailures = append(queueFailures, "could not record Plex playback occurrence: "+err.Error())
				continue
			}
			observation.Historical = true
			sourceKey = observation.SourceKey
		}

		for _, trk := range targetTrackers {
			idempotencyKey := outbox.GenerateObservedIdempotencyKey(u.ID, it.mediaType, it.ratingKey, it.seasonNum, it.maxEpNum, sourceKey)
			year := it.year

			sourceMediaID := firstSeasonCatalogSource("plex:"+it.ratingKey, it.mediaType, it.seasonNum, it.seriesIDs)
			if resolvedTVDB != "" {
				sourceMediaID = "tvdb:" + resolvedTVDB
			} else if resolvedTMDB != "" {
				sourceMediaID = "tmdb:" + resolvedTMDB
			} else if resolvedIMDb != "" {
				sourceMediaID = "imdb:" + resolvedIMDb
			} else if resolvedAniDB != "" {
				sourceMediaID = "anidb:" + resolvedAniDB
			}
			targetMediaID := ""
			targetEpisode := it.maxEpNum
			specialEpisode := it.mediaType == "anime" && it.seasonNum == 0
			mappedEpisode := false
			if mapped != nil {
				var targetID string
				var remappedEpisode int
				var ok bool
				if specialEpisode {
					targetID, remappedEpisode, ok = mapped.FindTargetEpisode(trk, it.maxEpNum)
				} else {
					targetID, remappedEpisode, ok = mapped.FindTarget(trk, it.maxEpNum)
				}
				if ok && targetID != "" {
					targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
					targetEpisode = remappedEpisode
					mappedEpisode = true
				}
			}
			if needsPreDispatchEpisodeReview(mapped, it.mediaType, trk, it.seasonNum, it.maxEpNum, mappedEpisode) {
				reviewEvent := &model.OutboxItem{
					UserID: u.ID, Tracker: trk, MediaType: it.mediaType,
					MediaItemID: sourceMediaID, SeriesTitle: it.seriesTitle, Year: year,
					SeasonNumber: it.seasonNum, EpisodeNumber: it.maxEpNum,
					IdempotencyKey: idempotencyKey,
				}
				if err := createEpisodeMappingReview(r.Context(), s.db, reviewEvent, trk); err != nil {
					s.Log("ERROR", fmt.Sprintf("Plex scan episode mapping review failed for %q (%s): %v", it.seriesTitle, trk, err))
					queueFailures = append(queueFailures, fmt.Sprintf("%s review for %q: %v", trk, it.seriesTitle, err))
				} else {
					reviewCount++
				}
				continue
			}
			switch trk {
			case "myanimelist", "mal":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "anilist":
				if targetMediaID == "" && mapped != nil && mapped.AniListID > 0 {
					targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
				} else if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "trakt":
				if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			case "simkl":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			}

			item := &model.OutboxItem{
				ID:                      uuid.NewString(),
				IdempotencyKey:          idempotencyKey,
				UserID:                  u.ID,
				Tracker:                 trk,
				MediaType:               it.mediaType,
				VideoFormat:             it.videoFormat,
				MediaItemID:             sourceMediaID,
				TargetMediaID:           targetMediaID,
				SeriesTitle:             it.seriesTitle,
				Year:                    year,
				SeasonNumber:            it.seasonNum,
				EpisodeNumber:           targetEpisode,
				CompletionCheckRequired: strings.EqualFold(it.mediaType, "anime"),
				SeasonFullyWatched:      it.seasonFullyWatched,
				Status:                  "pending",
				MaxRetries:              5,
			}
			if strings.EqualFold(it.mediaType, "anime") {
				// The dispatcher applies AniBridge's source-to-target episode map.
				// Preserve Plex's source episode here so the mapping is applied once.
				item.EpisodeNumber = it.maxEpNum
			}
			if queued, err := s.enqueuePlayback(scanBatchSourceContext(r.Context(), it.ratingKey), item, observation); err == nil {
				if queued {
					totalQueued++
				}
				if resolveErr := s.db.ResolvePendingEpisodeReview(r.Context(), u.ID, trk, idempotencyKey); resolveErr != nil {
					s.Log("WARN", fmt.Sprintf("Could not resolve stale %s episode review for %q: %v", trk, it.seriesTitle, resolveErr))
				}
			} else {
				queueFailures = append(queueFailures, fmt.Sprintf("%s %q S%02dE%02d: %v", trk, it.seriesTitle, it.seasonNum, it.maxEpNum, err))
				s.Log("ERROR", fmt.Sprintf("Plex full scan could not enqueue %s for %q S%02dE%02d: %v", trk, it.seriesTitle, it.seasonNum, it.maxEpNum, err))
			}
		}

		// Record source-level title metadata only; Library rows advance upon tracker confirmation.
		libEntry := &model.LibraryEntry{
			UserID:            u.ID,
			MediaType:         it.mediaType,
			SourceVideoFormat: it.videoFormat,
			Title:             it.seriesTitle,
			OriginalTitle:     it.originalTitle,
		}
		if resolvedTVDB != "" {
			libEntry.TVDBID = &resolvedTVDB
		}
		if resolvedIMDb != "" {
			libEntry.IMDBID = &resolvedIMDb
		}
		if resolvedTMDB != "" {
			libEntry.TMDBID = &resolvedTMDB
		}
		setLibraryCatalogIDs(libEntry, mapped, it.seriesIDs["anilist"], it.seriesIDs["mal"], it.seasonNum)
		if !(it.mediaType == "anime" && it.seasonNum == 0) {
			_ = s.db.UpsertLibrarySourceTitle(r.Context(), u.ID, libEntry.SourceVideoFormat, libEntry.Title, libEntry.OriginalTitle, libEntry.TVDBID, libEntry.TMDBID, libEntry.IMDBID, libEntry.MALID, libEntry.AniListID)
		}
	}

	batchQueued, batchErr := historyCollector.flush(r.Context(), s)
	totalQueued += batchQueued - len(historyCollector.entries)
	if batchErr != nil {
		queueFailures = append(queueFailures, "could not queue saved episode batches: "+batchErr.Error())
	}
	missingClientID := make([]string, 0, len(missingClientIDs))
	for tracker := range missingClientIDs {
		missingClientID = append(missingClientID, tracker)
	}
	sort.Strings(missingClientID)
	status := "ok"
	if !coverageComplete || len(missingClientID) > 0 || len(queueFailures) > 0 || len(libraryFailures) > 0 || !manualProfileMatches || sumIntMap(skippedMediaTypes) > 0 || sumIntMap(skippedLibraries) > 0 || sumIntMap(skippedExclusions) > 0 {
		status = "partial"
	}
	scanLabel = "Full scan"
	if recentHistoryOnly {
		scanLabel = "Poll scan"
	}
	message := fmt.Sprintf("%s completed for %s: %d playback history records matched the Plex profile before filters; %d manually watched items found; %d groups remained after library and exclusion filters; %d tracker tasks queued, %d mappings awaiting review, %d trackers missing Client IDs, %d groups without a compatible tracker.", scanLabel, expectedPlexUser, matchedHistory, matchedManual, len(orderedGroups), totalQueued, reviewCount, len(missingClientID), sumIntMap(skippedMediaTypes))
	checkpointAdvanced := false
	continuationSaved := false
	if coverageComplete && manualProfileMatches && len(queueFailures) == 0 && len(libraryFailures) == 0 && skippedExclusions["metadata unavailable"] == 0 {
		if recentHistoryOnly {
			if err := watermarks.save(r.Context(), s.db, originUnix); err != nil {
				queueFailures = append(queueFailures, "could not save Poll Scan history checkpoint: "+err.Error())
				status = "partial"
			} else {
				checkpointAdvanced = true
			}
		}
		if status != "partial" {
			if err := s.clearScanContinuation(r.Context(), contKey); err != nil {
				writeError(w, http.StatusInternalServerError, "Scan completed but could not clear its continuation state")
				return
			}
		}
	} else if truncatedByPageBudget && !metaIncompleteCoverage && len(queueFailures) == 0 && nextCursor != "" {
		if err := s.saveScanContinuation(r.Context(), contKey, contScope, sinceUnix, originUnix, nextCursor, overlapCursor, mergeScanAnchors(verifiedAnchors, attemptAnchors)); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not save Plex scan continuation state")
			return
		}
		continuationSaved = true
	}
	if recentHistoryOnly {
		message += fmt.Sprintf(" Poll history checkpoint %s.", map[bool]string{true: "advanced", false: "held for retry"}[checkpointAdvanced])
	}
	if !manualProfileMatches {
		message += fmt.Sprintf(" Plex token profile %q does not match the selected profile, so manual watched changes could not be checked.", plexTokenUser)
	}
	var scanDiagnostics []string
	if skipped := sumIntMap(skippedLibraries); skipped > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d items skipped by Plex library selection or Sync Routing", skipped))
	}
	if skipped := sumIntMap(skippedExclusions); skipped > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d items skipped by exclusion rules", skipped))
	}
	if len(queueFailures) > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d queue or review writes failed", len(queueFailures)))
	}
	if len(libraryFailures) > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d library updates failed", len(libraryFailures)))
	}
	if len(scanDiagnostics) > 0 {
		message += " Details: " + strings.Join(scanDiagnostics, "; ") + "."
		s.Log("WARN", "SCAN", fmt.Sprintf("Full scan diagnostics for Plex profile %q: skipped_by_library=%v skipped_by_exclusion=%v skipped_by_media_type=%v queue_failures=%d library_failures=%d", expectedPlexUser, skippedLibraries, skippedExclusions, skippedMediaTypes, len(queueFailures), len(libraryFailures)))
	}
	if !isNested {
		if isScheduled {
			if totalQueued > 0 || reviewCount > 0 {
				s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s completed on %s for profile %q: %d sync tasks, %d reviews", scanLabel, plexConn.ServerName, expectedPlexUser, totalQueued, reviewCount))
			} else {
				s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s idle on %s for profile %q: 0 new items", scanLabel, plexConn.ServerName, expectedPlexUser))
			}
		} else {
			// Manual scan: concise INFO summary and extensive DEBUG diagnostics
			s.Log("INFO", module, fmt.Sprintf("Manual %s completed on %s for profile %q: %d libraries, %d sync tasks, %d reviews", scanLabel, plexConn.ServerName, expectedPlexUser, secCount, totalQueued, reviewCount))
			s.Log("DEBUG", module, fmt.Sprintf("Manual %s diagnostics for profile %q: %d history records matched, %d groups processed, %d sync tasks, %d reviews", scanLabel, expectedPlexUser, matchedHistory, len(orderedGroups), totalQueued, reviewCount))
		}
	}

	if !recentHistoryOnly && coverageComplete && len(queueFailures) == 0 && len(libraryFailures) == 0 {
		// Playback must precede rating reconciliation so a new destination
		// can create its entry before the score-only task is dispatched.
		if err := s.pushDangoRatingsToTrackers(r.Context(), u.ID); err != nil {
			s.Log("WARN", fmt.Sprintf("full scan: push dango ratings: %v", err))
		}
	}
	resp := map[string]any{
		"status":                              status,
		"scan_mode":                           map[bool]string{true: "recent_history", false: "full"}[recentHistoryOnly],
		"libraries_scanned":                   secCount,
		"history_items":                       matchedHistory,
		"history_items_before_filters":        matchedHistory,
		"history_records_outside_poll_window": staleHistoryRecords,
		"poll_checkpoint_advanced":            checkpointAdvanced,
		"has_more":                            truncatedByPageBudget,
		"incomplete_coverage":                 !coverageComplete || incompleteCoverage,
		"resumed_from_continuation":           resumed,
		"manual_watch_items":                  matchedManual,
		"manual_profile_matches":              manualProfileMatches,
		"groups_after_exclusions":             len(orderedGroups),
		"server_history_items":                serverHistoryCount,
		"queued_tasks":                        totalQueued,
		"tasks_queued":                        totalQueued,
		"reviews_created":                     reviewCount,
		"missing_client_id":                   missingClientID,
		"skipped_by_media_type":               skippedMediaTypes,
		"skipped_by_library":                  skippedLibraries,
		"skipped_by_exclusion":                skippedExclusions,
		"queue_errors":                        queueFailures,
		"library_errors":                      libraryFailures,
		"server":                              plexConn.ServerName,
		"message":                             message,
	}
	if continuationSaved && nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncPollScan(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	trigger := ScanTriggerFromContext(r.Context())
	if trigger == TriggerManual {
		if r.URL.Query().Get("scheduled") == "true" || r.URL.Path == "/scheduled-scan" {
			trigger = TriggerScheduled
		}
	}
	scheduled := (trigger == TriggerScheduled)
	r = r.WithContext(WithScanTrigger(r.Context(), trigger))

	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load media server connections")
		return
	}

	targetSource := strings.TrimSpace(r.URL.Query().Get("source"))
	if conn, libMod, ok := s.matchModularLibraryScan(conns, targetSource); ok {
		s.runModularLibraryScan(w, r, u, libMod.Describe().ID, trigger, conn, libMod)
		return
	}
	var plexConn *model.MediaConnection
	for i := range conns {
		if (targetSource == "" || targetSource == "plex") && conns[i].IsActive && conns[i].ServerType == "plex" {
			plexConn = &conns[i]
			break
		}
	}

	if plexConn == nil {
		for i := range conns {
			if (targetSource == "" || targetSource == "jellyfin") && conns[i].IsActive && conns[i].ServerType == "jellyfin" {
				s.runJellyfinScan(w, r, &conns[i], true)
				return
			}
		}
		if scheduled {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan skipped: no active media server connection configured for %s", u.Username))
		} else {
			s.Log("INFO", "POLL", fmt.Sprintf("Poll scan checked: no active media server connection configured for %s", u.Username))
		}
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "active_sessions": 0, "message": "Poll scan did not run: connect an active media server first"})
		return
	}
	expectedPlexUser := configuredPlexUsername(plexConn, u)
	if expectedPlexUser == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Poll scan did not run: select the Plex profile that belongs to this Dango user"})
		return
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync exclusion rules")
		return
	}
	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load tracker configuration")
		return
	}
	enabledTrackers, allMissingClientID := s.enabledTrackerNames(trackers)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "active_sessions": 0, "missing_client_id": allMissingClientID, "message": "Poll scan did not run: no enabled trackers have valid credentials"})
		return
	}

	rawToken, err := crypto.Decrypt(plexConn.ServerToken, s.encKey)
	if err != nil || rawToken == "" {
		writeError(w, http.StatusBadGateway, "Unable to decrypt Plex connection credentials")
		return
	}
	r = s.refreshScanWatchlist(r, "plex")
	r = s.refreshScanServerRatings(r, "plex")
	profileIdentity := s.boundPlexIdentity(r.Context(), rawToken, plexConn, expectedPlexUser)
	if len(profileIdentity.Aliases) > 1 || len(profileIdentity.AccountIDs) > 0 {
		s.Log("DEBUG", fmt.Sprintf("Resolved configured Plex profile %q to Plex identity aliases=%q account_ids=%v", expectedPlexUser, profileIdentity.Aliases, profileIdentity.AccountIDs))
	}

	if strings.TrimSpace(r.URL.Query().Get("cursor")) != "" {
		recentRequest := r.Clone(r.Context())
		query := recentRequest.URL.Query()
		query.Set("recent_history", "1")
		recentRequest.URL.RawQuery = query.Encode()
		s.runSyncFullScan(w, recentRequest, scheduled)
		return
	}

	libConn, connErr := s.openPlexLibraryConn(r.Context(), plexConn, rawToken, profileIdentity, false)
	if connErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to connect to Plex provider %s: %v", plexConn.ServerName, connErr))
		return
	}

	sessPage, sessErr := libConn.ReadObservations(r.Context(), contracts.ScanRequest{
		Trigger:               string(trigger),
		IncludeActiveSessions: true,
		PlaybackThreshold:     playbackThreshold(rules),
		VerifyExclusions:      syncRulesHaveExclusions(rules),
	})
	if sessErr != nil {
		s.Log("WARN", fmt.Sprintf("Poll scan failed to query sessions on %s: %v", plexConn.ServerName, sessErr))
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to query active sessions from %s: %v", plexConn.ServerName, sessErr))
		return
	}

	rawSessionsCount := sessPage.RawHistoryCount
	sessObs := sessPage.Observations
	s.Log("DEBUG", fmt.Sprintf("Poll scan checking %s: found %d active session(s)", plexConn.ServerName, rawSessionsCount))
	if !sessPage.HasActiveProfileSessions && len(sessObs) == 0 {
		// A session-only poll misses a completion as soon as Plex removes the
		// player from /status/sessions. Use Plex's recent watch-history endpoint
		// as the fallback, bounded to the expected five-minute polling window.
		recentRequest := r.Clone(r.Context())
		query := recentRequest.URL.Query()
		query.Set("recent_history", "1")
		recentRequest.URL.RawQuery = query.Encode()
		s.runSyncFullScan(w, recentRequest, scheduled)
		return
	}

	queuedCount := 0
	reviewCount := 0
	var queueFailures []string
	missingClientIDs := make(map[string]struct{})
	skippedMediaTypes := make(map[string]int)
	skippedLibraries := make(map[string]int)
	skippedExclusions := make(map[string]int)
	skippedInactiveSessions := 0
	for _, obs := range sessObs {
		if obs.ScanMeta == nil {
			q, rev, _, errMsg := s.processGenericLibraryObservation(r.Context(), plexConn, "plex", trackers, obs)
			if errMsg != "" {
				queueFailures = append(queueFailures, errMsg)
				continue
			}
			queuedCount += q
			reviewCount += rev
			continue
		}
		if obs.ScanMeta.PlayerState != "" {
			state := strings.ToLower(strings.TrimSpace(obs.ScanMeta.PlayerState))
			if state != "" && state != "playing" && state != "buffering" {
				skippedInactiveSessions++
				s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan skipped inactive Plex session %q for %q (state=%s)", obs.ScanMeta.EpisodeTitle, expectedPlexUser, state))
				continue
			}
		}
		if !obs.ScanMeta.Completed {
			s.Log("DEBUG", fmt.Sprintf("Poll scan waiting for completion threshold: %q position=%d duration=%d", obs.ScanMeta.EpisodeTitle, obs.ScanMeta.ViewOffset, obs.ScanMeta.Duration))
			continue
		}
		libraryAllowed, libraryErr := plexLibraryAllowed(plexConn.AllowedLibs, obs.ScanMeta.LibraryID, obs.ScanMeta.LibraryTitle)
		if libraryErr != nil {
			skippedLibraries["invalid Plex library selection"]++
			s.Log("ERROR", fmt.Sprintf("Poll scan skipped %q because the saved Plex library selection is invalid: %v", obs.ScanMeta.EpisodeTitle, libraryErr))
			continue
		}
		if !libraryAllowed {
			skippedLibraries[obs.ScanMeta.LibraryTitle]++
			continue
		}

		seriesTitle := obs.SeriesTitle
		if seriesTitle == "" {
			seriesTitle = obs.ScanMeta.EpisodeTitle
		}
		seasonNum := obs.SeasonNumber
		epNum := obs.EpisodeNumber
		isMovie := strings.EqualFold(obs.MediaType, "movie") || sourceVideoFormat(obs.ScanMeta.SourceMediaType) == "movie"
		if epNum == 0 && isMovie {
			epNum = 1
		}

		isAnime := plexLibraryIsAnime(obs.ScanMeta.LibraryTitle, obs.ScanMeta.Genres) || strings.EqualFold(obs.MediaType, "anime") || s.isCatalogAnimeSeries(obs.MediaType, obs.ScanMeta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber)
		mediaType := "show"
		if isAnime {
			mediaType = "anime"
		} else if isMovie {
			mediaType = "movie"
		}

		if syncRulesHaveExclusions(rules) {
			if !obs.ScanMeta.MetadataVerified {
				skippedExclusions["metadata unavailable"]++
				s.Log("WARN", fmt.Sprintf("Poll scan skipped %q because configured exclusion metadata could not be verified", seriesTitle))
				continue
			}
			if reason := syncExclusionReason(rules, obs.ScanMeta.Collections, obs.ScanMeta.Tags, obs.ScanMeta.Genres); reason != "" {
				skippedExclusions[reason]++
				s.Log("INFO", fmt.Sprintf("Poll scan skipped excluded item %q (%s)", seriesTitle, reason))
				targetTrackers := s.routedTrackersForConnection(r.Context(), plexConn, plexConn.UserID, obs.ScanMeta.LibraryTitle, obs.ScanMeta.LibraryID, mediaType, isAnime)
				sourceObs := obs
				if sourceObs.SourceKey == "" {
					sourceObs.SourceKey = plexConn.ServerType + ":" + plexConn.ID + ":" + obs.ScanMeta.ExternalItemID
				}
				s.recordExcludedTimelineEvents(r.Context(), plexConn.UserID, targetTrackers, mediaType, obs.MediaItemID, seriesTitle, obs.Year, seasonNum, epNum, sourceVideoFormat(obs.ScanMeta.SourceMediaType), reason, canonicalScanIdempotencyKey(plexConn.UserID, plexConn.ID, plexConn.ServerType, sourceObs.SourceKey, "", obs.WatchedAt), &sourceObs)
				continue
			}
		}

		mediaTrackers, mediaMissingClientID := s.enabledTrackerNames(trackers, mediaType)
		if len(mediaTrackers) == 0 && len(mediaMissingClientID) == 0 {
			skippedMediaTypes[mediaType]++
		}
		for _, tracker := range mediaMissingClientID {
			missingClientIDs[tracker] = struct{}{}
		}
		targetTrackers := s.FilterTrackersForConnection(r.Context(), plexConn, obs.ScanMeta.LibraryTitle, obs.ScanMeta.LibraryID, isAnime, mediaTrackers)
		if len(mediaTrackers) > 0 && len(targetTrackers) == 0 {
			skippedLibraries[obs.ScanMeta.LibraryTitle]++
			continue
		}

		showTVDB := obs.ScanMeta.SeriesProviderIDs["tvdb"]
		showTMDB := obs.ScanMeta.SeriesProviderIDs["tmdb"]
		showAniDB := obs.ScanMeta.SeriesProviderIDs["anidb"]
		showIMDb := obs.ScanMeta.SeriesProviderIDs["imdb"]

		var mapped *mappings.Entry
		mappingSource := ""
		if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
			mapped, seasonNum, mappingSource = resolvePlaybackMapping(s.mappingsSvc, mediaType, obs.ScanMeta.SeriesProviderIDs, seriesTitle, "", seasonNum, epNum)
		}
		resolvedTVDB, resolvedTMDB := showTVDB, showTMDB
		resolvedAniDB, resolvedIMDb := showAniDB, showIMDb
		if mapped != nil {
			if resolvedTVDB == "" {
				resolvedTVDB = mapped.TVDBID
			}
			if resolvedTMDB == "" {
				resolvedTMDB = mapped.TMDBID
			}
			if resolvedAniDB == "" {
				resolvedAniDB = mapped.AniDBID
			}
			if resolvedIMDb == "" {
				resolvedIMDb = mapped.IMDbID
			}
		}
		if strings.EqualFold(mediaType, "anime") {
			if mapped == nil {
				s.Log("WARN", fmt.Sprintf("AniBridge poll miss: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q S%02dE%02d", seriesTitle, showTVDB, showTMDB, showAniDB, showIMDb, seasonNum, epNum))
			} else {
				s.Log("INFO", fmt.Sprintf("AniBridge poll match via %s: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q -> TVDB=%q MAL=%d AniList=%d S%02dE%02d", mappingSource, seriesTitle, showTVDB, showTMDB, showAniDB, showIMDb, resolvedTVDB, mapped.MALID, mapped.AniListID, seasonNum, epNum))
			}
		}

		queuedBeforeSession, reviewsBeforeSession := queuedCount, reviewCount
		watchedAt := time.Now().UTC()
		ratingKey := obs.ScanMeta.ExternalItemID
		if ratingKey == "" {
			ratingKey = obs.SourceKey
		}
		sessionID := obs.ScanMeta.SessionID
		if sessionID == "" {
			// Without a stable occurrence identity, completed server history is
			// safer than inventing another play on every polling cycle.
			continue
		}
		completedAt := int64(0)
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() &&
			obs.WatchedAt.Unix() >= watchedAt.Add(-time.Duration(obs.ScanMeta.ViewOffset)*time.Millisecond).Unix() {
			completedAt = obs.WatchedAt.Unix()
		}
		observation, err := s.db.ObserveSourcePlayback(r.Context(), "plex", u.ID, plexConn.ID, ratingKey, sessionID, watchedAt, completedAt, playbackMatchingWindow(obs.ScanMeta.Duration))
		if err != nil {
			queueFailures = append(queueFailures, "could not record Plex session playback: "+err.Error())
			continue
		}
		sourceKey := observation.SourceKey
		for _, trk := range targetTrackers {
			idempotencyKey := outbox.GenerateObservedIdempotencyKey(u.ID, mediaType, ratingKey, seasonNum, epNum, sourceKey)

			sourceMediaID := firstSeasonCatalogSource("plex:"+ratingKey, mediaType, seasonNum, obs.ScanMeta.SeriesProviderIDs)
			if resolvedTVDB != "" {
				sourceMediaID = "tvdb:" + resolvedTVDB
			} else if resolvedTMDB != "" {
				sourceMediaID = "tmdb:" + resolvedTMDB
			} else if resolvedIMDb != "" {
				sourceMediaID = "imdb:" + resolvedIMDb
			} else if resolvedAniDB != "" {
				sourceMediaID = "anidb:" + resolvedAniDB
			}
			targetMediaID := ""
			targetEpisode := epNum
			specialEpisode := mediaType == "anime" && seasonNum == 0
			mappedEpisode := false
			if mapped != nil {
				var targetID string
				var remappedEpisode int
				var ok bool
				if specialEpisode {
					targetID, remappedEpisode, ok = mapped.FindTargetEpisode(trk, epNum)
				} else {
					targetID, remappedEpisode, ok = mapped.FindTarget(trk, epNum)
				}
				if ok && targetID != "" {
					targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
					targetEpisode = remappedEpisode
					mappedEpisode = true
				}
			}
			if needsPreDispatchEpisodeReview(mapped, mediaType, trk, seasonNum, epNum, mappedEpisode) {
				reviewEvent := &model.OutboxItem{
					UserID: u.ID, Tracker: trk, MediaType: mediaType,
					MediaItemID: sourceMediaID, SeriesTitle: seriesTitle,
					SeasonNumber: seasonNum, EpisodeNumber: epNum,
					IdempotencyKey: idempotencyKey,
				}
				if err := createEpisodeMappingReview(r.Context(), s.db, reviewEvent, trk); err != nil {
					s.Log("ERROR", fmt.Sprintf("Plex poll episode mapping review failed for %q (%s): %v", seriesTitle, trk, err))
				} else {
					reviewCount++
				}
				continue
			}
			switch trk {
			case "myanimelist", "mal":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "anilist":
				if targetMediaID == "" && mapped != nil && mapped.AniListID > 0 {
					targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
				} else if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "trakt":
				if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			case "simkl":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			}

			item := &model.OutboxItem{
				ID:             uuid.NewString(),
				IdempotencyKey: idempotencyKey,
				UserID:         u.ID,
				Tracker:        trk,
				MediaType:      mediaType,
				VideoFormat:    sourceVideoFormat(obs.ScanMeta.SourceMediaType),
				MediaItemID:    sourceMediaID,
				TargetMediaID:  targetMediaID,
				SeriesTitle:    seriesTitle,
				SeasonNumber:   seasonNum,
				EpisodeNumber:  targetEpisode,
				Status:         "pending",
				MaxRetries:     5,
			}
			if queued, err := s.enqueuePlayback(r.Context(), item, observation); err == nil {
				if queued {
					queuedCount++
				}
				if resolveErr := s.db.ResolvePendingEpisodeReview(r.Context(), u.ID, trk, idempotencyKey); resolveErr != nil {
					s.Log("WARN", fmt.Sprintf("Could not resolve stale %s episode review for %q: %v", trk, seriesTitle, resolveErr))
				}
			} else {
				queueFailures = append(queueFailures, fmt.Sprintf("%s %q S%02dE%02d: %v", trk, seriesTitle, seasonNum, epNum, err))
				s.Log("ERROR", fmt.Sprintf("Plex poll scan could not enqueue %s for %q S%02dE%02d: %v", trk, seriesTitle, seasonNum, epNum, err))
			}
		}

		if queuedCount > queuedBeforeSession || reviewCount > reviewsBeforeSession {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan queued active playback: %q S%02dE%02d for user %q", seriesTitle, seasonNum, epNum, u.Username))
		} else {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan did not queue %q for user %q: no eligible tracker for media type %q or library %q", seriesTitle, u.Username, mediaType, obs.ScanMeta.LibraryTitle))
		}
	}
	// Active sessions and completed history are independent sources. A viewer
	// can finish one episode while the next remains active; checking history
	// only when the session pass enqueued nothing loses that completion.
	recentRequest := r.Clone(r.Context())
	query := recentRequest.URL.Query()
	query.Set("recent_history", "1")
	recentRequest.URL.RawQuery = query.Encode()
	recentRequest = recentRequest.WithContext(WithNestedScan(recentRequest.Context(), true))
	recentResponse := httptest.NewRecorder()
	s.runSyncFullScan(recentResponse, recentRequest, scheduled)
	if recentResponse.Code >= http.StatusBadRequest {
		if queuedCount == 0 && reviewCount == 0 {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(recentResponse.Code)
			_, _ = w.Write(recentResponse.Body.Bytes())
			return
		}
		s.Log("WARN", fmt.Sprintf("Poll scan queued %d active-session tasks but recent Plex history failed: %s", queuedCount, strings.TrimSpace(recentResponse.Body.String())))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "partial", "active_sessions": rawSessionsCount,
			"session_queued_tasks": queuedCount, "queued_tasks": queuedCount, "tasks_queued": queuedCount,
			"reviews_created":      reviewCount,
			"recent_history_error": strings.TrimSpace(recentResponse.Body.String()),
			"message":              "Active playback was checked, but recent Plex history could not be checked; the next poll will retry it.",
		})
		return
	}
	var recentResult map[string]any
	if err := json.Unmarshal(recentResponse.Body.Bytes(), &recentResult); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read recent Plex history scan result")
		return
	}
	recentTasks, _ := recentResult["queued_tasks"].(float64)
	recentReviews, _ := recentResult["reviews_created"].(float64)
	totalQueuedTasks := queuedCount + int(recentTasks)
	totalReviewsCreated := reviewCount + int(recentReviews)
	recentResult["active_sessions"] = rawSessionsCount
	recentResult["inactive_sessions_skipped"] = skippedInactiveSessions
	recentResult["session_queued_tasks"] = queuedCount
	recentResult["session_reviews_created"] = reviewCount
	recentResult["queued_tasks"] = totalQueuedTasks
	recentResult["tasks_queued"] = totalQueuedTasks
	recentResult["reviews_created"] = totalReviewsCreated

	missingClientID := make([]string, 0, len(missingClientIDs))
	for tracker := range missingClientIDs {
		missingClientID = append(missingClientID, tracker)
	}
	sort.Strings(missingClientID)
	status := "ok"
	if sessPage.IncompleteCoverage || len(sessPage.CoverageWarnings) > 0 || len(missingClientID) > 0 || len(queueFailures) > 0 || sumIntMap(skippedMediaTypes) > 0 || sumIntMap(skippedLibraries) > 0 || sumIntMap(skippedExclusions) > 0 {
		status = "partial"
	}
	if scheduled {
		if totalQueuedTasks == 0 && totalReviewsCreated == 0 {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Plex poll idle for %q: %d active session(s), 0 tasks queued", expectedPlexUser, rawSessionsCount))
		} else {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Scheduled Plex poll completed for %q: %d session(s), %d tasks queued, %d reviews", expectedPlexUser, rawSessionsCount, totalQueuedTasks, totalReviewsCreated))
		}
	} else {
		// Manual poll scan
		s.Log("INFO", "POLL", fmt.Sprintf("Manual Plex poll scan completed for %q: %d session(s), %d tasks queued, %d reviews", expectedPlexUser, rawSessionsCount, totalQueuedTasks, totalReviewsCreated))
		s.Log("DEBUG", "POLL", fmt.Sprintf("Manual Plex poll diagnostics for %q: returned_sessions=%d skipped_inactive=%d queued=%d reviews=%d queue_errors=%v", expectedPlexUser, rawSessionsCount, skippedInactiveSessions, totalQueuedTasks, totalReviewsCreated, queueFailures))
	}
	if status == "partial" {
		recentResult["status"] = "partial"
		recentResult["incomplete_coverage"] = true
	} else if recentResult["status"] == "empty" && totalQueuedTasks+totalReviewsCreated > 0 {
		recentResult["status"] = "ok"
	}
	recentResult["session_missing_client_id"] = missingClientID
	recentResult["session_skipped_by_media_type"] = skippedMediaTypes
	recentResult["session_skipped_by_library"] = skippedLibraries
	recentResult["session_skipped_by_exclusion"] = skippedExclusions
	recentResult["session_queue_errors"] = queueFailures
	recentResult["message"] = fmt.Sprintf("Poll checked %d active Plex session(s) and recent playback history; %d task(s) queued.", rawSessionsCount, totalQueuedTasks)
	writeJSON(w, http.StatusOK, recentResult)
}
