package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/policy"
	"github.com/google/uuid"
)

// handleLibraryList returns paginated library entries for the authenticated user.
func (s *Server) handleLibraryList(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	q := r.URL.Query()
	mediaType := q.Get("type")
	if mediaType == "" {
		mediaType = q.Get("media_type")
	}
	status := q.Get("status")
	search := q.Get("q")
	if search == "" {
		search = q.Get("search")
	}
	sortBy := q.Get("sort")

	page := 1
	if p, err := strconv.Atoi(q.Get("page")); err == nil && p > 0 {
		page = p
	}

	limit := 30
	if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 {
		limit = l
	}
	if limit > 100 {
		limit = 100
	}
	offset := (page - 1) * limit

	// Series and anime remain separate, regardless of legacy mirror preferences.
	mirrorSeries := false

	filter := database.LibraryFilter{
		CatalogCategories:   true,
		UserID:              u.ID,
		MediaType:           mediaType,
		Status:              status,
		Search:              search,
		MirrorSeriesInAnime: mirrorSeries,
		SortBy:              sortBy,
		Limit:               limit,
		Offset:              offset,
	}

	items, total, err := s.db.GetLibraryEntries(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load library items")
		return
	}

	for i := range items {
		if items[i].ID != "" {
			// Route every library poster through the local cache, even when the
			// database already has a remote URL. This keeps scans from bypassing
			// compressed disk storage and lets failed providers fall back cleanly.
			identity := posterCacheIdentity(items[i])
			version := sha256.Sum256([]byte(identity))
			items[i].PosterURL = fmt.Sprintf("/api/v1/poster/media/%s?v=%s", items[i].ID, hex.EncodeToString(version[:8]))
		}
	}

	totalPages := 0
	if total > 0 {
		totalPages = (total + limit - 1) / limit
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":                  items,
		"total":                  total,
		"page":                   page,
		"limit":                  limit,
		"total_pages":            totalPages,
		"mirror_series_in_anime": mirrorSeries,
	})
}

// handleLibraryStats returns total counters across media categories.
func (s *Server) handleLibraryStats(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	stats, err := s.db.GetLibraryStats(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to calculate library statistics")
		return
	}

	writeJSON(w, http.StatusOK, stats)
}

// handleLibraryItemDetail returns a single library item by ID.
func (s *Server) handleLibraryItemDetail(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing item ID")
		return
	}

	item, err := s.db.GetLibraryEntryByID(r.Context(), u.ID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error retrieving item")
		return
	}
	if item == nil {
		writeError(w, http.StatusNotFound, "Library item not found")
		return
	}

	writeJSON(w, http.StatusOK, item)
}

// handleLibraryItemUpdate updates the selected fields of a library item.
func (s *Server) handleLibraryItemUpdate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing item ID")
		return
	}

	var req struct {
		Status   string   `json:"status"`
		Progress *int     `json:"progress"`
		Score    *float64 `json:"score"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024*32)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.Score != nil {
		s.ratingsMu.Lock()
		defer s.ratingsMu.Unlock()
	}

	existing, err := s.db.GetLibraryEntryByID(r.Context(), u.ID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error checking item")
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "Library item not found")
		return
	}

	progress := existing.Progress
	if req.Progress != nil {
		progress = *req.Progress
	}
	if req.Progress != nil && (progress < 0 || progress > 10000) {
		writeError(w, http.StatusBadRequest, "Progress must be between 0 and 10000")
		return
	}
	if req.Score != nil && !validLibraryScore(*req.Score) {
		writeError(w, http.StatusBadRequest, "Score must be between 0 and 10 with at most one decimal place; use 0 to remove it")
		return
	}
	if req.Score != nil {
		if err := s.validateLibraryRatingIdentity(existing); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
	}
	status := existing.Status
	if req.Status != "" {
		status = strings.ToUpper(strings.TrimSpace(req.Status))
	}
	if req.Progress != nil || req.Status != "" {
		switch status {
		case "CURRENT", "COMPLETED", "PAUSED", "DROPPED", "PLANNING", "REPEATING":
		default:
			writeError(w, http.StatusBadRequest, "Invalid library status")
			return
		}
	}
	queued := []string{}
	correctionDiagnostics := make(map[string]string)
	correctionGroupID := uuid.NewString()
	playbackChanged := progress != existing.Progress || status != existing.Status
	oldScore := 0.0
	if existing.Score != nil {
		oldScore = *existing.Score
	}
	changed := playbackChanged || req.Score != nil && *req.Score != oldScore
	// Saving an explicit progress value also reconciles a tracker that missed
	// an earlier correction, even when the local library already has that value.
	if playbackChanged || req.Progress != nil {
		reading := model.IsReadingMediaType(existing.MediaType)
		if reading || existing.MediaType == "anime" {
			aniID, malID := 0, 0
			if existing.AniListID != nil {
				aniID = *existing.AniListID
			}
			if existing.MALID != nil {
				malID = *existing.MALID
			}
			if s.mappingsSvc != nil {
				mapped := s.mappingsSvc.FindByAniListForType(aniID, existing.MediaType)
				if mapped == nil && malID > 0 {
					mapped = s.mappingsSvc.FindByMALForType(malID, existing.MediaType)
				}
				if mapped != nil && model.IsReadingMediaType(mapped.Type) == reading && (!reading || model.ReadingFormatsCompatible(existing.MediaType, mapped.Type)) && (aniID == 0 || mapped.AniListID == aniID) && (malID == 0 || mapped.MALID == malID) {
					if aniID == 0 && mapped.AniListID > 0 {
						aniID = mapped.AniListID
					}
					if malID == 0 && mapped.MALID > 0 {
						malID = mapped.MALID
					}
				}
			}
			sourceID := "title:" + strings.ToLower(existing.Title)
			if aniID > 0 {
				sourceID = fmt.Sprintf("anilist:%d", aniID)
			} else if malID > 0 {
				sourceID = fmt.Sprintf("mal:%d", malID)
			}
			mediaType := "edit_anime"
			if reading {
				mediaType = "edit_manga"
			}
			reg := s.ProviderRegistry()
			trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "Failed to read tracker connections")
				return
			}
			seenTrackers := make(map[string]bool)
			for _, auth := range trackers {
				canonicalTracker := strings.ToLower(strings.TrimSpace(auth.Tracker))
				targetID := sourceID
				if reg != nil {
					mod, ok := reg.GetTracker(canonicalTracker)
					if !ok {
						continue
					}
					desc := mod.Describe()
					canonicalTracker = desc.ID
					if !desc.Capabilities.SupportsManualEdits {
						continue
					}
					if desc.Capabilities.RequiresClientID && strings.TrimSpace(auth.ClientID) == "" {
						continue
					}
					if reading {
						if !desc.Capabilities.SupportsMediaType(contracts.MediaTypeManga) && !desc.Capabilities.SupportsMediaType(contracts.MediaTypeNovel) {
							continue
						}
					} else if !desc.Capabilities.SupportsMediaType(contracts.MediaTypeAnime) {
						continue
					}
				}
				baseMedia := "anime"
				if reading {
					baseMedia = "manga"
				}
				routeEnabled, err := policy.RouteEnabled(r.Context(), s.db, &auth, canonicalTracker, "edit", baseMedia)
				if err != nil {
					writeError(w, http.StatusInternalServerError, "Could not read correction route")
					return
				}
				if !routeEnabled {
					correctionDiagnostics[canonicalTracker] = "sync_type_disabled"
					if !auth.IsEnabled {
						correctionDiagnostics[canonicalTracker] = "disabled"
					}
					continue
				}
				if seenTrackers[canonicalTracker] {
					continue
				}
				switch canonicalTracker {
				case "anilist":
					if aniID <= 0 {
						continue
					}
					targetID = fmt.Sprintf("anilist:%d", aniID)
				case "myanimelist":
					if malID <= 0 {
						continue
					}
					targetID = fmt.Sprintf("mal:%d", malID)
				case "simkl":
					if reading || (aniID == 0 && malID == 0) {
						continue
					}
					targetID = "unmapped"
				case "trakt":
					continue
				}
				seenTrackers[canonicalTracker] = true
				task := &model.OutboxItem{ID: uuid.NewString(), IdempotencyKey: "library-edit:" + u.ID + ":" + uuid.NewString(), UserID: u.ID,
					Tracker: canonicalTracker, MediaType: mediaType, MediaItemID: sourceID, TargetMediaID: targetID,
					SeriesTitle: existing.Title, EpisodeNumber: progress, SeasonNumber: 1}
				if err := s.db.SaveManualCorrection(r.Context(), task.ID, correctionGroupID, id, status, existing.Status, existing.Progress); err != nil {
					writeError(w, http.StatusInternalServerError, "Could not save tracker correction")
					return
				}
				if err := s.outboxRepo.Enqueue(r.Context(), task); err != nil {
					writeError(w, http.StatusInternalServerError, "Could not queue tracker correction")
					return
				}
				queued = append(queued, canonicalTracker)
			}
		}
	}

	if playbackChanged || req.Progress != nil || req.Status != "" {
		if err := s.db.UpdateLibraryEntryProgress(r.Context(), u.ID, id, status, progress); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to update library item")
			return
		}
	}
	var ratingDiagnostics map[string]string
	if req.Score != nil {
		ratingTrackers, diag, err := s.enqueueLibraryRatingWithDiagnostics(r.Context(), u.ID, existing, *req.Score, "library-rating", false)
		if err != nil {
			if errors.Is(err, errRatingIdentityConflict) {
				writeError(w, http.StatusConflict, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "Could not queue tracker rating")
			return
		}
		ratingDiagnostics = diag
		for _, tracker := range ratingTrackers {
			if !ratingTrackerAllowed(tracker, queued) {
				queued = append(queued, tracker)
			}
		}
		if err := s.db.UpdateLibraryEntryScore(r.Context(), u.ID, id, *req.Score); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to update library rating")
			return
		}
	}

	updated, _ := s.db.GetLibraryEntryByID(r.Context(), u.ID, id)
	resp := map[string]any{
		"status":          "updated",
		"item":            updated,
		"changed":         changed,
		"queued_trackers": queued,
	}
	if len(ratingDiagnostics) > 0 {
		resp["rating_diagnostics"] = ratingDiagnostics
	}
	if req.Score != nil {
		if conflicts, err := s.db.RatingConflicts(r.Context(), u.ID); err == nil {
			resp["rating_conflicts"] = conflicts
		}
	}
	if len(correctionDiagnostics) > 0 {
		resp["correction_diagnostics"] = correctionDiagnostics
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleLibraryItemDelete deletes an item from the user's library.
func (s *Server) handleLibraryItemDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing item ID")
		return
	}

	if err := s.db.DeleteLibraryEntry(r.Context(), u.ID, id); err != nil {
		writeError(w, http.StatusNotFound, "Library item not found or already deleted")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "deleted",
		"item_id": id,
	})
}
