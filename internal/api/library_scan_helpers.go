package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/google/uuid"
)

func canonicalScanIdempotencyKey(userID, connID, source, sourceKey, tracker string, watchedAt *time.Time) string {
	base := fmt.Sprintf("scan:%s:%s:%s:%s:%s", userID, connID, source, sourceKey, tracker)
	if watchedAt != nil && !watchedAt.IsZero() {
		return fmt.Sprintf("%s:%d", base, watchedAt.UTC().UnixNano())
	}
	return base
}

func (s *Server) isTrackerEligibleForMedia(trk model.TrackerAuth, mediaType string) bool {
	if !trk.IsEnabled {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	switch mt {
	case "anime":
		if !trk.SyncAnime {
			return false
		}
	case "movie", "show", "series":
		if !trk.SyncShows {
			return false
		}
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		if !trk.SyncManga {
			return false
		}
	default:
		if !trk.SyncAnime && !trk.SyncShows && !trk.SyncManga {
			return false
		}
	}

	if reg := s.ProviderRegistry(); reg != nil {
		if mod, ok := reg.GetTracker(trk.Tracker); ok {
			desc := mod.Describe()
			if len(desc.Capabilities.MediaTypes) > 0 {
				var cmt contracts.MediaType
				switch mt {
				case "anime":
					cmt = contracts.MediaTypeAnime
				case "movie":
					cmt = contracts.MediaTypeMovie
				case "show", "series":
					cmt = contracts.MediaTypeShow
				case "manga", "manhwa", "manhua", "reading", "chapter":
					cmt = contracts.MediaTypeManga
				case "novel":
					cmt = contracts.MediaTypeNovel
				}
				if cmt != "" && !desc.Capabilities.SupportsMediaType(cmt) {
					return false
				}
			}
			return true
		}
	}

	name := strings.ToLower(strings.TrimSpace(trk.Tracker))
	switch mt {
	case "anime":
		return name == "anilist" || name == "mal" || name == "myanimelist" || name == "simkl" || name == "trakt"
	case "movie", "show", "series":
		return name == "simkl" || name == "trakt"
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return name == "anilist" || name == "mal" || name == "myanimelist"
	default:
		return true
	}
}

func (s *Server) matchModularLibraryScan(conns []model.MediaConnection, targetSource string) (*model.MediaConnection, contracts.LibraryModule, bool) {
	reg := s.ProviderRegistry()
	if reg == nil {
		return nil, nil, false
	}
	if targetSource != "" {
		if targetSource == "plex" || targetSource == "jellyfin" {
			return nil, nil, false
		}
		libMod, ok := reg.GetLibrary(targetSource)
		if !ok {
			return nil, nil, false
		}
		id := libMod.Describe().ID
		if id == "plex" || id == "jellyfin" {
			return nil, nil, false
		}
		for i := range conns {
			if conns[i].IsActive && (strings.EqualFold(conns[i].ServerType, targetSource) || strings.EqualFold(conns[i].ServerType, id) || libMod.Describe().HasAlias(conns[i].ServerType)) {
				return &conns[i], libMod, true
			}
		}
		return nil, nil, false
	}
	// When no explicit source is requested and neither built-in Plex nor Jellyfin is active,
	// dispatch any active registered custom library provider connection.
	for i := range conns {
		if conns[i].IsActive && (conns[i].ServerType == "plex" || conns[i].ServerType == "jellyfin") {
			return nil, nil, false
		}
	}
	for i := range conns {
		if !conns[i].IsActive {
			continue
		}
		if libMod, ok := reg.GetLibrary(conns[i].ServerType); ok {
			id := libMod.Describe().ID
			if id != "plex" && id != "jellyfin" {
				return &conns[i], libMod, true
			}
		}
	}
	return nil, nil, false
}

// runModularLibraryScan coordinates scanning, pagination, and task creation for registered library modules.
func (s *Server) runModularLibraryScan(w http.ResponseWriter, r *http.Request, u *model.User, targetSource string, trigger ScanTrigger, activeConn *model.MediaConnection, libMod contracts.LibraryModule) {
	r = r.WithContext(WithScanTrigger(r.Context(), trigger))
	r = s.refreshScanWatchlist(r, targetSource)
	if targetSource == "silo" {
		s.runSiloScan(w, r, u, trigger, activeConn, libMod)
		return
	}
	rawToken, decErr := crypto.Decrypt(activeConn.ServerToken, s.encKey)
	if decErr != nil && activeConn.ServerToken != "" {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("decrypt token for %s: %v", targetSource, decErr))
		return
	}
	var scopes []string
	if strings.TrimSpace(activeConn.AllowedLibs) != "" {
		_ = json.Unmarshal([]byte(activeConn.AllowedLibs), &scopes)
	}
	conn, openErr := libMod.OpenConnection(r.Context(), contracts.ConnectionBinding{
		ConnectionID: activeConn.ID,
		ServerURL:    activeConn.ServerURL,
		UserID:       activeConn.UserID,
		ProfileID:    activeConn.RemoteUserID,
		Token:        rawToken,
		Scopes:       scopes,
	})
	if openErr != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("open connection to %s: %v", targetSource, openErr))
		return
	}

	const modularPageBudget = 50
	var allObs []model.PlaybackObservation
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	seenCursors := make(map[string]struct{})
	sourceExhausted := false
	incompleteCoverage := false
	var coverageWarnings []string
	for pageIdx := 0; pageIdx < modularPageBudget; pageIdx++ {
		if err := r.Context().Err(); err != nil {
			writeError(w, http.StatusRequestTimeout, fmt.Sprintf("scan for %s cancelled", targetSource))
			return
		}
		page, readErr := conn.ReadObservations(r.Context(), contracts.ScanRequest{
			Trigger: string(trigger),
			Cursor:  cursor,
			Limit:   50,
		})
		if readErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("read observations from %s: %v", targetSource, readErr))
			return
		}
		if page.IncompleteCoverage {
			incompleteCoverage = true
		}
		if len(page.CoverageWarnings) > 0 {
			incompleteCoverage = true
			coverageWarnings = append(coverageWarnings, page.CoverageWarnings...)
		}
		allObs = append(allObs, page.Observations...)
		if !page.HasMore {
			sourceExhausted = true
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("library provider %s reported HasMore=true with invalid or stalled cursor %q", targetSource, page.NextCursor))
			return
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("library provider %s reported HasMore=true with repeated cursor %q", targetSource, page.NextCursor))
			return
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
	hasMore := !sourceExhausted
	if hasMore {
		incompleteCoverage = true
	}

	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("load trackers for user %s: %v", u.ID, err))
		return
	}

	var queuedCount int
	var reviewsCount int
	if s.outboxRepo != nil {
		for _, obs := range allObs {
			q, rev, code, errMsg := s.processGenericLibraryObservation(r.Context(), activeConn, targetSource, trackers, obs)
			if errMsg != "" {
				writeError(w, code, errMsg)
				return
			}
			queuedCount += q
			reviewsCount += rev
		}
	}

	status := "completed"
	if hasMore || incompleteCoverage {
		status = "partial"
	}

	resp := map[string]any{
		"status":              status,
		"source":              targetSource,
		"active_sessions":     0,
		"checked_count":       len(allObs),
		"queued_tasks":        queuedCount,
		"reviews_created":     reviewsCount,
		"has_more":            hasMore,
		"incomplete_coverage": incompleteCoverage,
	}
	if len(coverageWarnings) > 0 {
		resp["coverage_warnings"] = coverageWarnings
	}
	if hasMore && cursor != "" {
		resp["next_cursor"] = cursor
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) processGenericLibraryObservation(ctx context.Context, activeConn *model.MediaConnection, sourceName string, trackers []model.TrackerAuth, obs model.PlaybackObservation) (int, int, int, string) {
	if s.outboxRepo == nil || activeConn == nil {
		return 0, 0, 0, ""
	}
	queuedCount, reviewsCount := 0, 0
	season := obs.SeasonNumber
	episode := obs.EpisodeNumber
	mediaType := strings.ToLower(strings.TrimSpace(obs.MediaType))
	if mediaType == "" {
		if episode > 0 || season > 0 {
			mediaType = "anime"
		} else {
			mediaType = "movie"
		}
	}

	// Incomplete anime observation lacking episode coordinates:
	// Do not guess from opaque key; route to candidate review for each eligible tracker destination (MOD-U01, MOD-U02)
	if mediaType == "anime" && episode < 1 {
		if s.db != nil {
			mediaID := obs.MediaItemID
			if mediaID == "" {
				mediaID = obs.SourceKey
			}
			sourceProvider := sourceName
			sourceID := mediaID
			if prefix, value, ok := strings.Cut(strings.TrimSpace(mediaID), ":"); ok && value != "" {
				sourceProvider = strings.ToLower(prefix)
				sourceID = value
			}
			seriesTitle := obs.SeriesTitle
			if seriesTitle == "" {
				seriesTitle = obs.SourceKey
			}
			for _, trk := range trackers {
				if !s.isTrackerEligibleForMedia(trk, mediaType) {
					continue
				}
				idempotencyKey := canonicalScanIdempotencyKey(activeConn.UserID, activeConn.ID, sourceName, obs.SourceKey, trk.Tracker, obs.WatchedAt)
				scopeData := map[string]any{
					"idempotency_key":      idempotencyKey,
					"media_type":           mediaType,
					"source_media_item_id": mediaID,
					"source_key":           obs.SourceKey,
					"connection_id":        activeConn.ID,
					"library_provider":     sourceName,
					"source_provider":      sourceName,
					"source_season":        season,
					"historical":           obs.Historical,
				}
				if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
					scopeData["watched_at"] = obs.WatchedAt.UTC().Format(time.RFC3339Nano)
				}
				if obs.Year > 0 {
					scopeData["source_year"] = obs.Year
				}
				scopeJSON, _ := json.Marshal(scopeData)

				rev := &model.ReviewItem{
					ID:             uuid.NewString(),
					UserID:         activeConn.UserID,
					SeriesTitle:    seriesTitle,
					SourceProvider: sourceProvider,
					SourceID:       sourceID,
					SourceScope:    string(scopeJSON),
					Season:         season,
					Episode:        episode,
					TargetProvider: trk.Tracker,
					Status:         "pending",
				}
				storedID, created, err := s.db.CreateReviewRecord(ctx, rev)
				if err != nil {
					return 0, 0, http.StatusInternalServerError, fmt.Sprintf("persist candidate review for %s: %v", sourceName, err)
				}
				rev.ID = storedID
				if err := s.db.SavePlaybackObservation(ctx, storedID, &obs); err != nil {
					return 0, 0, http.StatusInternalServerError, fmt.Sprintf("persist observation for candidate review: %v", err)
				}
				if created {
					reviewsCount++
				}
			}
		}
		return queuedCount, reviewsCount, 0, ""
	}

	mediaItemID := obs.MediaItemID
	if mediaItemID == "" {
		mediaItemID = obs.SourceKey
	}

	seriesTitle := obs.SeriesTitle
	if seriesTitle == "" {
		seriesTitle = obs.SourceKey
	}

	for _, trk := range trackers {
		if !s.isTrackerEligibleForMedia(trk, mediaType) {
			continue
		}
		idempotencyKey := canonicalScanIdempotencyKey(activeConn.UserID, activeConn.ID, sourceName, obs.SourceKey, trk.Tracker, obs.WatchedAt)
		task := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: idempotencyKey,
			UserID:         activeConn.UserID,
			Tracker:        trk.Tracker,
			MediaType:      mediaType,
			MediaItemID:    mediaItemID,
			SeriesTitle:    seriesTitle,
			SeasonNumber:   season,
			EpisodeNumber:  episode,
			Status:         "pending",
			MaxRetries:     5,
			CreatedAt:      time.Now().UTC(),
			UpdatedAt:      time.Now().UTC(),
		}

		if err := s.db.SavePlaybackObservation(ctx, task.ID, &obs); err != nil {
			return 0, 0, http.StatusInternalServerError, fmt.Sprintf("persist playback observation: %v", err)
		}

		queued, enqueueErr := s.outboxRepo.EnqueueWithResult(ctx, task)
		if enqueueErr != nil {
			return 0, 0, http.StatusInternalServerError, fmt.Sprintf("enqueue scan task: %v", enqueueErr)
		}
		if queued {
			queuedCount++
		}
	}
	return queuedCount, reviewsCount, 0, ""
}

func (s *Server) openPlexLibraryConn(ctx context.Context, plexConn *model.MediaConnection, rawToken string, profileIdentity plexProfileIdentity, manualProfileMatches bool) (contracts.LibraryConnection, error) {
	reg := s.ProviderRegistry()
	if reg == nil {
		return nil, fmt.Errorf("provider registry not initialized")
	}
	libMod, ok := reg.GetLibrary("plex")
	if !ok {
		return nil, fmt.Errorf("plex library provider is not registered")
	}
	var scopes []string
	if strings.TrimSpace(plexConn.AllowedLibs) != "" {
		_ = json.Unmarshal([]byte(plexConn.AllowedLibs), &scopes)
	}
	return libMod.OpenConnection(ctx, contracts.ConnectionBinding{
		ConnectionID:         plexConn.ID,
		ServerURL:            plexConn.ServerURL,
		UserID:               plexConn.UserID,
		ProfileID:            plexConn.RemoteUserID,
		ProfileAliases:       profileIdentity.Aliases,
		ProfileAccountIDs:    profileIdentity.AccountIDs,
		ManualProfileMatches: manualProfileMatches,
		Token:                rawToken,
		Scopes:               scopes,
	})
}
