package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	jfconn "github.com/dango-service/dango/internal/connections/jellyfin"
	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/go-jellyfin"
	"github.com/google/uuid"
)

type jellyfinConnectRequest struct {
	ServerURL string `json:"server_url"`
	APIKey    string `json:"api_key"`
	Username  string `json:"username"`
}

func (s *Server) handleJellyfinTest(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	connections, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read Jellyfin connection")
		return
	}
	for _, conn := range connections {
		if conn.ServerType != "jellyfin" || !conn.IsActive {
			continue
		}
		key, err := crypto.Decrypt(conn.ServerToken, s.encKey)
		if err != nil {
			writeError(w, 500, "Could not read Jellyfin credentials")
			return
		}
		users, err := s.jellyfinSvc.VerifyConnection(r.Context(), conn.ServerURL, key)
		if err != nil {
			writeError(w, 502, "Could not reach Jellyfin with the saved credentials")
			return
		}
		for _, profile := range users {
			if profile.ID == conn.RemoteUserID {
				writeJSON(w, 200, map[string]any{"status": "ok"})
				return
			}
		}
		writeError(w, 502, "The saved Jellyfin profile is unavailable")
		return
	}
	writeError(w, 400, "Connect Jellyfin first")
}

// handleJellyfinConnect verifies credentials and registers a Jellyfin server connection.
func (s *Server) handleJellyfinConnect(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req jellyfinConnectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	serverURL := strings.TrimRight(strings.TrimSpace(req.ServerURL), "/")
	apiKey := strings.TrimSpace(req.APIKey)
	username := strings.TrimSpace(req.Username)
	if serverURL == "" {
		writeError(w, http.StatusBadRequest, "server_url is required")
		return
	}
	var existing *model.MediaConnection
	if connections, err := s.db.GetConnectionsByUserID(r.Context(), u.ID); err == nil {
		for i := range connections {
			if connections[i].ServerType == "jellyfin" && connections[i].IsActive {
				existing = &connections[i]
				break
			}
		}
	} else {
		writeError(w, http.StatusInternalServerError, "Could not load existing Jellyfin connection")
		return
	}
	if apiKey == "" && existing != nil && existing.ServerURL == serverURL {
		var err error
		apiKey, err = crypto.Decrypt(existing.ServerToken, s.encKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not read saved Jellyfin credentials")
			return
		}
	}
	if apiKey == "" {
		writeError(w, http.StatusBadRequest, "An API key is required for a new Jellyfin server")
		return
	}

	// Verify server connection and token validity
	users, err := s.jellyfinSvc.VerifyConnection(r.Context(), serverURL, apiKey)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to connect to Jellyfin server: %v", err))
		return
	}

	// A media connection belongs to exactly one Dango user. Never silently
	// bind a multi-user Jellyfin server to whichever account appears first.
	var remoteUserID string
	if username != "" {
		for _, jfUser := range users {
			if strings.EqualFold(jfUser.Name, username) {
				remoteUserID = jfUser.ID
				break
			}
		}
	} else if len(users) == 1 {
		username = users[0].Name
		remoteUserID = users[0].ID
	}
	if remoteUserID == "" {
		writeError(w, http.StatusBadRequest, "Select an existing Jellyfin username for this Dango account")
		return
	}

	// Encrypt server API key with AES-256-GCM
	encryptedKey, err := crypto.Encrypt(apiKey, s.encKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encrypt Jellyfin token")
		return
	}

	// Generate secure random webhook secret
	secretBytes := make([]byte, 24)
	if _, err := io.ReadFull(rand.Reader, secretBytes); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate webhook secret")
		return
	}
	webhookSecret := hex.EncodeToString(secretBytes)
	connectionID := uuid.NewString()
	allowedLibs := "[]"
	if existing != nil && existing.RemoteUserID == remoteUserID && existing.ServerURL == serverURL {
		connectionID = existing.ID
		webhookSecret = existing.WebhookSecret
		allowedLibs = existing.AllowedLibs
	}

	conn := &model.MediaConnection{
		ID:             connectionID,
		UserID:         u.ID,
		ServerType:     "jellyfin",
		ServerName:     "Jellyfin",
		ServerURL:      serverURL,
		ServerToken:    encryptedKey,
		RemoteUserID:   remoteUserID,
		RemoteUsername: username,
		WebhookSecret:  webhookSecret,
		AllowedLibs:    allowedLibs,
		IsActive:       true,
	}

	if existing != nil && existing.ID != conn.ID {
		err = s.replaceMediaBinding(r.Context(), existing, conn)
	} else {
		err = s.db.UpsertConnection(r.Context(), conn)
	}
	if err != nil {
		writeError(w, 500, "Could not save Jellyfin connection")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "connected",
		"server_type":    "jellyfin",
		"server_url":     conn.ServerURL,
		"username":       conn.RemoteUsername,
		"webhook_secret": conn.WebhookSecret,
		"webhook_url":    fmt.Sprintf("/api/v1/webhooks/jellyfin/%s", conn.WebhookSecret),
	})
}

// handleJellyfinLibraries retrieves media library views from Jellyfin.
func (s *Server) handleJellyfinLibraries(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	var jfConn *model.MediaConnection
	for i := range conns {
		if conns[i].ServerType == "jellyfin" && conns[i].IsActive {
			jfConn = &conns[i]
			break
		}
	}
	if jfConn == nil {
		writeError(w, http.StatusNotFound, "Jellyfin is not connected")
		return
	}

	rawKey, err := crypto.Decrypt(jfConn.ServerToken, s.encKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to decrypt API key")
		return
	}

	views, err := s.jellyfinSvc.GetLibraries(r.Context(), jfConn.ServerURL, rawKey, jfConn.RemoteUserID)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to fetch Jellyfin libraries: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"libraries":          views,
		"selected_libraries": json.RawMessage(jfConn.AllowedLibs),
	})
}

func (s *Server) handleJellyfinSelectLibraries(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req struct {
		Libraries []string `json:"libraries"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid library selection")
		return
	}
	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	for i := range conns {
		conn := &conns[i]
		if conn.ServerType != "jellyfin" || !conn.IsActive {
			continue
		}
		apiKey, err := crypto.Decrypt(conn.ServerToken, s.encKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not read Jellyfin credentials")
			return
		}
		views, err := s.jellyfinSvc.GetLibraries(r.Context(), conn.ServerURL, apiKey, conn.RemoteUserID)
		if err != nil {
			writeError(w, http.StatusBadGateway, "Could not verify Jellyfin libraries")
			return
		}
		available := make(map[string]bool, len(views))
		for _, view := range views {
			available[view.ID] = true
		}
		for _, id := range req.Libraries {
			if !available[id] {
				writeError(w, http.StatusBadRequest, "Unknown Jellyfin library ID")
				return
			}
		}
		encoded, _ := json.Marshal(req.Libraries)
		conn.AllowedLibs = string(encoded)
		if err := s.db.UpsertConnection(r.Context(), conn); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not save Jellyfin libraries")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "selected_libraries": req.Libraries})
		return
	}
	writeError(w, http.StatusNotFound, "Jellyfin is not connected")
}

// handleJellyfinDisconnect removes the user's Jellyfin connection.
func (s *Server) handleJellyfinDisconnect(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	for _, c := range conns {
		if c.ServerType == "jellyfin" {
			_ = s.db.DeleteConnection(r.Context(), c.ID, u.ID)
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status": "disconnected",
	})
}

// handleJellyfinWebhook processes incoming webhooks from jellyfin-plugin-webhook.
func (s *Server) handleJellyfinWebhook(w http.ResponseWriter, r *http.Request) {
	secret := r.PathValue("secret")
	if secret == "" {
		writeError(w, http.StatusBadRequest, "Missing webhook secret")
		return
	}

	conn, err := s.db.GetConnectionByWebhookSecret(r.Context(), secret)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error verifying secret")
		return
	}
	if conn == nil {
		writeError(w, http.StatusNotFound, "Unknown or inactive Jellyfin webhook destination")
		return
	}

	payload, err := s.jellyfinSvc.ParseWebhook(r)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("Jellyfin webhook could not be parsed: %v", err))
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid Jellyfin webhook payload: %v", err))
		return
	}
	s.Log("INFO", fmt.Sprintf("Jellyfin webhook received: event=%s item=%q item_id=%q series=%q source=S%02dE%02d payload_tvdb=%q user=%q",
		payload.NotificationType, payload.Name, payload.ItemID, payload.SeriesName, payload.Season(), payload.Episode(), payload.ProviderIds.TVDB(), payload.Username))

	expectedJellyfinUser := strings.TrimSpace(conn.RemoteUsername)
	if expectedJellyfinUser == "" {
		s.Log("WARN", fmt.Sprintf("Jellyfin webhook ignored for connection %q: no Jellyfin profile is configured", conn.ID))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Select the Jellyfin profile that belongs to this Dango user"})
		return
	}
	if payload.UserID != "" && conn.RemoteUserID != "" && payload.UserID != conn.RemoteUserID {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Jellyfin user ID does not match this connection"})
		return
	}
	userNameFilter := expectedJellyfinUser
	if payload.UserID != "" && conn.RemoteUserID != "" {
		userNameFilter = ""
	}
	if userNameFilter != "" && !strings.EqualFold(payload.Username, userNameFilter) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Jellyfin user does not match this connection"})
		return
	}
	if payload.IsUserDataSaved() && strings.EqualFold(payload.ItemType, "Series") {
		s.handleJellyfinSeriesRating(w, r, conn, payload.ItemID)
		return
	}
	ev, err := jfconn.NormalizeWebhook(payload, userNameFilter)
	if err != nil {
		if errors.Is(err, jfconn.ErrUserMismatch) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ignored",
				"reason": err.Error(),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": err.Error(),
		})
		return
	}
	// Episode ProviderIds describe the episode, while AniBridge show mappings
	// require IDs belonging to the parent series. In particular Jellyfin may
	// supply a TMDB episode ID that is different from the TMDB show ID.
	if strings.EqualFold(payload.ItemType, "Episode") {
		ev.AniList, ev.MAL, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb = "", "", "", "", "", ""
	}

	// Jellyfin webhooks omit library, tags and genres. Resolve those from the
	// server API so routing and exclusions cannot silently fall back to defaults.
	rules, rulesErr := s.db.GetSyncRules(r.Context(), conn.UserID)
	if rulesErr != nil {
		s.Log("ERROR", fmt.Sprintf("Jellyfin webhook could not load sync exclusion rules: %v", rulesErr))
		writeError(w, http.StatusInternalServerError, "Could not load sync exclusion rules")
		return
	}
	apiKey, decryptErr := crypto.Decrypt(conn.ServerToken, s.encKey)
	metadataUserID := conn.RemoteUserID
	if metadataUserID == "" {
		metadataUserID = payload.UserID
	}
	var itemMeta *jellyfin.BaseItemDto
	scanObs, hasScanObs := r.Context().Value(scanObservationContextKey{}).(*model.PlaybackObservation)
	if hasScanObs && scanObs != nil && scanObs.ScanMeta != nil {
		if scanObs.ScanMeta.MetadataError != "" {
			writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": scanObs.ScanMeta.MetadataError, "retry": true})
			return
		}
		itemType := "Episode"
		if strings.EqualFold(scanObs.MediaType, "movie") {
			itemType = "Movie"
		}
		itemMeta = &jellyfin.BaseItemDto{
			ID:                scanObs.ScanMeta.ExternalItemID,
			Type:              itemType,
			Name:              scanObs.ScanMeta.EpisodeTitle,
			SeriesID:          scanObs.ScanMeta.SeriesKey,
			SeriesName:        scanObs.SeriesTitle,
			ProductionYear:    scanObs.Year,
			ParentIndexNumber: scanObs.SeasonNumber,
			IndexNumber:       scanObs.EpisodeNumber,
			Genres:            append([]string(nil), scanObs.ScanMeta.Genres...),
			Tags:              append([]string(nil), scanObs.ScanMeta.Tags...),
			ProviderIds:       jellyfinProviderIDsFromMap(scanObs.ScanMeta.SeriesProviderIDs),
			UserData: &jellyfin.UserItemDataDto{
				Played:           scanObs.ScanMeta.Completed,
				PlayCount:        scanObs.ScanMeta.PlayCount,
				PlayedPercentage: scanObs.ScanMeta.PlayedPercentage,
				LastPlayedDate:   payload.LastPlayedDate,
			},
		}
		if len(scanObs.ScanMeta.Collections) > 0 {
			itemMeta.Tags = appendUniqueValues(itemMeta.Tags, scanObs.ScanMeta.Collections...)
		}
		ev.LibraryID = scanObs.ScanMeta.LibraryID
		ev.LibraryTitle = scanObs.ScanMeta.LibraryTitle
	} else if decryptErr == nil && payload.ItemID != "" {
		var itemErr error
		itemMeta, itemErr = s.jellyfinSvc.GetItem(r.Context(), conn.ServerURL, apiKey, metadataUserID, payload.ItemID)
		if itemErr != nil {
			s.Log("WARN", fmt.Sprintf("Jellyfin metadata lookup failed for item %q: %v", payload.ItemID, itemErr))
		}
	}
	if itemMeta != nil {
		if strings.EqualFold(itemMeta.Type, "Episode") {
			ev.AniList, ev.MAL, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb = "", "", "", "", "", ""
		} else {
			fillJellyfinProviderIDs(ev, itemMeta.ProviderIds)
		}
		if strings.EqualFold(itemMeta.Type, "Movie") {
			ev.MediaType = "movie"
			ev.SeriesTitle = itemMeta.Name
			ev.SeasonNumber, ev.EpisodeNumber = 1, 1
		}
		if itemMeta.IndexNumber > 0 && ev.EpisodeNumber == 0 {
			ev.EpisodeNumber = itemMeta.IndexNumber
		}
		if itemMeta.ParentIndexNumber > 0 && ev.SeasonNumber <= 0 {
			ev.SeasonNumber = itemMeta.ParentIndexNumber
		}
		if itemMeta.SeriesName != "" {
			ev.SeriesTitle = itemMeta.SeriesName
		}
		ev.Year = itemMeta.ProductionYear
		if strings.EqualFold(itemMeta.Type, "CollectionFolder") {
			ev.LibraryID, ev.LibraryTitle = itemMeta.ID, itemMeta.Name
		}
		if !(hasScanObs && scanObs != nil && scanObs.ScanMeta != nil) {
			parent := itemMeta
			for depth := 0; depth < 8 && parent.ParentID != "" && ev.LibraryID == ""; depth++ {
				parent, err = s.jellyfinSvc.GetItem(r.Context(), conn.ServerURL, apiKey, metadataUserID, parent.ParentID)
				if err != nil || parent == nil {
					break
				}
				if strings.EqualFold(parent.Type, "CollectionFolder") {
					ev.LibraryID, ev.LibraryTitle = parent.ID, parent.Name
					break
				}
			}
		}
		tags := append([]string(nil), itemMeta.Tags...)
		genres := append([]string(nil), itemMeta.Genres...)
		requiresSeriesMetadata := syncRulesHaveExclusions(rules) && strings.EqualFold(itemMeta.Type, "Episode")
		seriesMetadataVerified := !requiresSeriesMetadata
		if hasScanObs && scanObs != nil && scanObs.ScanMeta != nil {
			fillJellyfinProviderIDs(ev, itemMeta.ProviderIds)
			seriesMetadataVerified = !requiresSeriesMetadata || scanObs.ScanMeta.MetadataVerified
		} else {
			if requiresSeriesMetadata && itemMeta.SeriesID == "" {
				s.Log("WARN", fmt.Sprintf("Jellyfin event for %q ignored because the episode has no SeriesId for exclusion checks", ev.SeriesTitle))
				writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not verify configured series exclusion rules"})
				return
			}
			if itemMeta.SeriesID != "" && itemMeta.SeriesID != itemMeta.ID {
				if seriesMeta, seriesErr := s.jellyfinSvc.GetItem(r.Context(), conn.ServerURL, apiKey, metadataUserID, itemMeta.SeriesID); seriesErr == nil && seriesMeta != nil {
					fillJellyfinProviderIDs(ev, seriesMeta.ProviderIds)
					if ev.LibraryID == "" {
						parent := seriesMeta
						for depth := 0; depth < 8 && parent.ParentID != ""; depth++ {
							parent, err = s.jellyfinSvc.GetItem(r.Context(), conn.ServerURL, apiKey, metadataUserID, parent.ParentID)
							if err != nil || parent == nil {
								break
							}
							if strings.EqualFold(parent.Type, "CollectionFolder") {
								ev.LibraryID, ev.LibraryTitle = parent.ID, parent.Name
								break
							}
						}
					}
					if seriesMeta.Name != "" {
						ev.SeriesTitle = seriesMeta.Name
					}
					if seriesMeta.ProductionYear > 0 {
						ev.Year = seriesMeta.ProductionYear
					}
					tags = appendUniqueValues(tags, seriesMeta.Tags...)
					genres = appendUniqueValues(genres, seriesMeta.Genres...)
					seriesMetadataVerified = true
				} else if syncRulesHaveExclusions(rules) {
					s.Log("WARN", fmt.Sprintf("Jellyfin event for %q ignored because series exclusion metadata could not be verified", ev.SeriesTitle))
					writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not verify series exclusion rules", "retry": true})
					return
				}
			}
		}
		if requiresSeriesMetadata && !seriesMetadataVerified {
			s.Log("WARN", fmt.Sprintf("Jellyfin event for %q ignored because series exclusion metadata could not be verified", ev.SeriesTitle))
			writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not verify configured series exclusion rules", "retry": true})
			return
		}
		if rules != nil {
			if reason := syncExclusionReason(rules, tags, tags, genres); reason != "" {
				s.Log("INFO", fmt.Sprintf("Jellyfin scrobble dropped: %q (%s)", ev.SeriesTitle, reason))
				if payload.IsPlaybackStop() || payload.PlayedToCompletion || jellyfinSavedPlaybackComplete(itemMeta, playbackThreshold(rules)) {
					isAnime := ev.MediaType == "anime" || slices.ContainsFunc(genres, func(g string) bool { return strings.EqualFold(strings.TrimSpace(g), "anime") })
					targetTrackers := s.routedTrackersForConnection(r.Context(), conn, conn.UserID, ev.LibraryTitle, ev.LibraryID, ev.MediaType, isAnime)
					obs := &model.PlaybackObservation{SourceKey: fmt.Sprintf("jellyfin:%s:%s", conn.ID, payload.ItemID)}
					sourceMediaID := payload.ItemID
					if ev.TVDB != "" {
						sourceMediaID = "tvdb:" + ev.TVDB
					} else if ev.TMDB != "" {
						sourceMediaID = "tmdb:" + ev.TMDB
					} else if ev.IMDb != "" {
						sourceMediaID = "imdb:" + ev.IMDb
					}
					s.recordExcludedTimelineEvents(r.Context(), conn.UserID, targetTrackers, ev.MediaType, sourceMediaID, ev.SeriesTitle, ev.Year, ev.SeasonNumber, ev.EpisodeNumber, sourceVideoFormat(ev.MediaType), reason, obs.SourceKey, obs)
				}
				writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Item excluded: " + reason})
				return
			}
		}
		for _, genre := range genres {
			if strings.EqualFold(strings.TrimSpace(genre), "anime") {
				ev.MediaType = "anime"
				break
			}
		}
	}
	if ev.LibraryID == "" && decryptErr == nil && payload.ItemID != "" && !(hasScanObs && scanObs != nil && scanObs.ScanMeta != nil) {
		ancestors, ancestorErr := s.jellyfinSvc.GetAncestors(r.Context(), conn.ServerURL, apiKey, metadataUserID, payload.ItemID)
		if ancestorErr != nil {
			s.Log("WARN", fmt.Sprintf("Jellyfin ancestor lookup failed for item %q: %v", payload.ItemID, ancestorErr))
		} else {
			views, viewsErr := s.jellyfinSvc.GetLibraries(r.Context(), conn.ServerURL, apiKey, metadataUserID)
			if viewsErr == nil {
				for _, ancestor := range ancestors {
					for _, view := range views {
						if ancestor.ID != "" && ancestor.ID == view.ID {
							ev.LibraryID, ev.LibraryTitle = view.ID, view.Name
							break
						}
					}
					if ev.LibraryID != "" {
						break
					}
				}
			}
			if ev.LibraryID == "" {
				for _, ancestor := range ancestors {
					if strings.EqualFold(ancestor.Type, "CollectionFolder") {
						ev.LibraryID, ev.LibraryTitle = ancestor.ID, ancestor.Name
						break
					}
				}
			}
		}
	}
	// UserDataSaved is also emitted for favorites and ratings. Read only the
	// authoritative personal score, and keep watched-state checks independent.
	if jellyfinPlaybackDuration(payload) <= 0 && itemMeta != nil {
		payload.RunTimeTicks = itemMeta.RunTimeTicks
	}
	if payload.IsUserDataSaved() && itemMeta != nil && strings.EqualFold(itemMeta.Type, "Movie") {
		queued, ratingErr := s.syncJellyfinRating(r.Context(), conn, itemMeta, rules)
		if ratingErr != nil {
			s.Log("WARN", fmt.Sprintf("Jellyfin personal rating could not be imported for item %s: %v", itemMeta.ID, ratingErr))
		}
		if !jellyfinPlaybackComplete(payload, playbackThreshold(rules)) && !jellyfinSavedPlaybackComplete(itemMeta, playbackThreshold(rules)) && len(queued) > 0 {
			writeJSON(w, http.StatusOK, map[string]any{"status": "rating", "queued_tasks": len(queued), "trackers": queued})
			return
		}
	}
	_, scanned := r.Context().Value(scanPlaybackContextKey{}).(bool)
	complete := jellyfinPlaybackComplete(payload, playbackThreshold(rules))
	if payload.IsUserDataSaved() || scanned {
		complete = payload.PlayedToCompletion || jellyfinSavedPlaybackComplete(itemMeta, playbackThreshold(rules))
	}
	if !complete {
		s.Log("INFO", fmt.Sprintf("Jellyfin webhook ignored for %q: item is not marked watched (metadata_available=%t)", ev.SeriesTitle, itemMeta != nil))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Playback has not reached the configured completion threshold"})
		return
	}
	playCount := payload.PlayCount
	if playCount <= 0 && itemMeta != nil && itemMeta.UserData != nil {
		playCount = itemMeta.UserData.PlayCount
	}
	sessionID := ""
	if playCount > 0 {
		// Jellyfin increments this per-user item counter at playback start;
		// LastPlayedDate changes on every progress report and is not a play ID.
		sessionID = fmt.Sprintf("play-count:%d", playCount)
	} else if payload.PlaySessionID != "" {
		sessionID = "play-session:" + payload.PlaySessionID
	}
	if payload.IsPlaybackProgress() && sessionID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Waiting for playback stop because this notification has no stable play identity"})
		return
	}
	if syncRulesHaveExclusions(rules) && itemMeta == nil {
		s.Log("WARN", fmt.Sprintf("Jellyfin event for %q ignored because exclusion metadata could not be verified", ev.SeriesTitle))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not verify configured exclusion rules", "retry": true})
		return
	}
	if ev.LibraryID == "" || ev.LibraryTitle == "" {
		s.Log("WARN", fmt.Sprintf("Jellyfin webhook ignored for %q: could not identify library for item %q", ev.SeriesTitle, payload.ItemID))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not determine the Jellyfin library for this item", "retry": true})
		return
	}
	// Enqueue into outbox for enabled trackers routed to this library
	trackers, err := s.db.GetTrackersByUserID(r.Context(), conn.UserID)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("Jellyfin webhook could not load tracker configuration: %v", err))
		writeError(w, http.StatusInternalServerError, "Could not load tracker configuration")
		return
	}
	isAnime := ev.MediaType == "anime" || s.isCatalogAnimeSeries(ev.MediaType, ev.SeriesProviderIDs(), ev.SeasonNumber, ev.EpisodeNumber) || strings.Contains(strings.ToLower(ev.LibraryTitle), "anime") || (itemMeta != nil && strings.Contains(strings.ToLower(itemMeta.Path), "anime"))
	if isAnime {
		ev.MediaType = "anime"
	}
	enabledTrackers, missingClientID := s.enabledTrackerNames(trackers, ev.MediaType)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_configured", "message": "No enabled tracker supports this media type with valid credentials", "media_type": ev.MediaType, "missing_client_id": missingClientID})
		return
	}

	targetTrackers := s.FilterTrackersForConnection(r.Context(), conn, ev.LibraryTitle, ev.LibraryID, isAnime, enabledTrackers)

	if len(targetTrackers) == 0 {
		s.Log("INFO", fmt.Sprintf("Jellyfin webhook ignored for %q: library %q (%s) has no enabled tracker route", ev.SeriesTitle, ev.LibraryTitle, ev.LibraryID))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "Library not routed to any enabled tracker",
		})
		return
	}

	queuedCount := 0
	reviewCount := 0
	var queueFailures []string
	skippedTrackers := make([]string, 0, len(missingClientID))
	for _, tracker := range missingClientID {
		skippedTrackers = append(skippedTrackers, tracker+": missing Client ID; enter it in Connections and authorize again")
		s.Log("WARN", fmt.Sprintf("Jellyfin sync skipped %s for %q: enter the Client ID in Connections and authorize again", tracker, ev.SeriesTitle))
	}
	reportedSeason, reportedEpisode := ev.SeasonNumber, ev.EpisodeNumber
	var mapped *mappings.Entry
	mappingSource := ""
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		mapped, ev.SeasonNumber, mappingSource = resolvePlaybackMapping(s.mappingsSvc, ev.MediaType, ev.SeriesProviderIDs(), ev.SeriesTitle, "", ev.SeasonNumber, ev.EpisodeNumber)
	} else if ev.MediaType == "anime" {
		s.Log("WARN", fmt.Sprintf("AniBridge mapping index unavailable for %q; Jellyfin IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q; retaining S%02dE%02d (data dir %q)", ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.SeasonNumber, ev.EpisodeNumber, s.cfg.DataDir))
	}
	if ev.SeasonNumber != reportedSeason {
		s.Log("INFO", fmt.Sprintf("Jellyfin season normalized from reported S%02dE%02d to catalog S%02dE%02d for %q (tvdb:%s)",
			reportedSeason, reportedEpisode, ev.SeasonNumber, reportedEpisode, ev.SeriesTitle, ev.TVDB))
	}
	if mapped != nil && strings.TrimSpace(mapped.Title) != "" {
		ev.SeriesTitle = mapped.Title
	}
	if mapped != nil {
		if ev.TVDB == "" {
			ev.TVDB = mapped.TVDBID
		}
		if ev.TMDB == "" {
			ev.TMDB = mapped.TMDBID
		}
		if ev.AniDB == "" {
			ev.AniDB = mapped.AniDBID
		}
		if ev.IMDb == "" {
			ev.IMDb = mapped.IMDbID
		}
	}
	if strings.EqualFold(ev.MediaType, "anime") {
		if mapped == nil {
			s.Log("WARN", fmt.Sprintf("AniBridge Jellyfin miss: %q resolved series IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q AniList=%q MAL=%q S%02dE%02d (mapping index entries=%d)", ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.AniList, ev.MAL, ev.SeasonNumber, ev.EpisodeNumber, jellyfinMappingCount(s.mappingsSvc)))
		} else {
			s.Log("INFO", fmt.Sprintf("AniBridge Jellyfin match via %s: %q resolved series IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q AniList=%q MAL=%q -> MAL=%d AniList=%d S%02dE%02d", mappingSource, ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.AniList, ev.MAL, mapped.MALID, mapped.AniListID, ev.SeasonNumber, ev.EpisodeNumber))
		}
	}
	var watchedAt *time.Time
	rawTime := payload.UtcTimestamp
	if rawTime == "" {
		rawTime = payload.Timestamp
	}
	lastPlayed := payload.LastPlayedDate
	if lastPlayed == "" && itemMeta != nil && itemMeta.UserData != nil {
		lastPlayed = itemMeta.UserData.LastPlayedDate
	}
	if (payload.IsUserDataSaved() || scanned || payload.IsPlaybackStop() && playCount <= 0) && lastPlayed != "" {
		rawTime = lastPlayed
	}
	if parsed := parseJellyfinPlaybackTime(rawTime); parsed != nil {
		watchedAt = parsed
	}
	sourceKey := ""
	historical, _ := r.Context().Value(scanPlaybackContextKey{}).(bool)
	var observation *model.PlaybackObservation
	if watchedAt != nil {
		completedAt := int64(0)
		if playCount <= 0 && !payload.IsPlaybackProgress() {
			completedAt = watchedAt.Unix()
			if completed := parseJellyfinPlaybackTime(lastPlayed); completed != nil && completed.Sub(*watchedAt).Abs() <= time.Second {
				completedAt = completed.Unix()
			}
		}
		observation, err = s.db.ObserveSourcePlayback(r.Context(), "jellyfin", conn.UserID, conn.ID, ev.RatingKey, sessionID, *watchedAt, completedAt, playbackMatchingWindow(jellyfinPlaybackDuration(payload)/10000))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not record the Jellyfin playback occurrence")
			return
		}
		observation.Historical = historical
		sourceKey = observation.SourceKey
	}

	for _, trk := range targetTrackers {
		sourceMediaID := "jellyfin:" + ev.RatingKey
		if ev.TVDB != "" {
			sourceMediaID = "tvdb:" + ev.TVDB
		} else if ev.TMDB != "" {
			sourceMediaID = "tmdb:" + ev.TMDB
		} else if ev.IMDb != "" {
			sourceMediaID = "imdb:" + ev.IMDb
		} else if ev.AniDB != "" {
			sourceMediaID = "anidb:" + ev.AniDB
		}
		targetMediaID := ""
		targetEpisode := ev.EpisodeNumber
		idempotencyKey := outbox.GenerateObservedIdempotencyKey(conn.UserID, ev.MediaType, ev.RatingKey, ev.SeasonNumber, ev.EpisodeNumber, sourceKey)
		specialEpisode := ev.MediaType == "anime" && ev.SeasonNumber == 0
		mappedEpisode := false
		if mapped != nil {
			var targetID string
			var remappedEpisode int
			var ok bool
			if specialEpisode {
				targetID, remappedEpisode, ok = mapped.FindTargetEpisode(trk, ev.EpisodeNumber)
			} else {
				targetID, remappedEpisode, ok = mapped.FindTarget(trk, ev.EpisodeNumber)
			}
			if ok && targetID != "" {
				targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
				targetEpisode = remappedEpisode
				mappedEpisode = true
				if ev.MediaType == "anime" && (ev.SeasonNumber != reportedSeason || targetEpisode != reportedEpisode) {
					s.Log("INFO", fmt.Sprintf("Jellyfin episode mapped: %q source S%02dE%02d -> catalog S%02dE%02d -> tracker=%s id=%s episode=%d",
						ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, targetMediaID, targetEpisode))
				}
			} else {
				switch trk {
				case "mal", "myanimelist":
					if mapped.MALID > 0 {
						targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
					}
				case "anilist":
					if mapped.AniListID > 0 {
						targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
					} else if mapped.MALID > 0 {
						targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
					}
				}
			}
		}
		// Some Jellyfin metadata providers identify the tracker entry directly.
		// Keep that ID even when the community graph lacks a matching episode
		// range; the dispatcher's catalog check will still require review when
		// the episode number cannot be established safely.
		if targetMediaID == "" && ev.MediaType == "anime" {
			switch trk {
			case "mal", "myanimelist":
				if validAnimeCatalogID(ev.MAL) {
					targetMediaID = "mal:" + ev.MAL
				}
			case "anilist":
				if validAnimeCatalogID(ev.AniList) {
					targetMediaID = "anilist:" + ev.AniList
				}
			}
		}
		needsManualMapping := needsPreDispatchEpisodeReview(mapped, ev.MediaType, trk, ev.SeasonNumber, ev.EpisodeNumber, mappedEpisode)
		if needsManualMapping {
			reviewEvent := &model.OutboxItem{
				UserID: conn.UserID, Tracker: trk, MediaType: ev.MediaType,
				MediaItemID: sourceMediaID, SeriesTitle: ev.SeriesTitle, Year: ev.Year,
				SeasonNumber: ev.SeasonNumber, EpisodeNumber: ev.EpisodeNumber,
				IdempotencyKey: idempotencyKey,
			}
			if err := createEpisodeMappingReview(r.Context(), s.db, reviewEvent, trk); err != nil {
				queueFailures = append(queueFailures, fmt.Sprintf("%s review: %v", trk, err))
				s.Log("ERROR", fmt.Sprintf("Jellyfin episode mapping review failed for %q (%s): %v", ev.SeriesTitle, trk, err))
			} else {
				reviewCount++
				skippedTrackers = append(skippedTrackers, trk+": episode mapping required; sent to review")
				s.Log("WARN", fmt.Sprintf("Jellyfin episode awaits manual mapping: %q reported S%02dE%02d, catalog S%02dE%02d, tracker=%s, source=%s",
					ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, sourceMediaID))
			}
			continue
		}
		if s.cfg.Debug && targetMediaID != "" {
			s.Log("DEBUG", fmt.Sprintf("Jellyfin tracker mapping: %q reported S%02dE%02d -> catalog S%02dE%02d -> %s ID %s E%02d",
				ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, targetMediaID, targetEpisode))
		}
		if targetMediaID == "" {
			switch trk {
			case "trakt":
				if ev.TMDB != "" {
					targetMediaID = "tmdb:" + ev.TMDB
				} else if mapped != nil && mapped.TMDBID != "" {
					targetMediaID = "tmdb:" + mapped.TMDBID
				} else if ev.IMDb != "" {
					targetMediaID = "imdb:" + ev.IMDb
				} else if ev.TVDB != "" {
					targetMediaID = "tvdb:" + ev.TVDB
				}
			case "simkl":
				if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if ev.TMDB != "" {
					targetMediaID = "tmdb:" + ev.TMDB
				} else if mapped != nil && mapped.TMDBID != "" {
					targetMediaID = "tmdb:" + mapped.TMDBID
				} else if ev.IMDb != "" {
					targetMediaID = "imdb:" + ev.IMDb
				} else if ev.TVDB != "" {
					targetMediaID = "tvdb:" + ev.TVDB
				} else if ev.AniDB != "" {
					targetMediaID = "anidb:" + ev.AniDB
				}
			}
		}
		item := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: idempotencyKey,
			UserID:         conn.UserID,
			Tracker:        trk,
			MediaType:      ev.MediaType,
			VideoFormat:    sourceVideoFormat(payload.ItemType),
			MediaItemID:    sourceMediaID,
			TargetMediaID:  targetMediaID,
			SeriesTitle:    ev.SeriesTitle,
			Year:           ev.Year,
			SeasonNumber:   ev.SeasonNumber,
			EpisodeNumber:  targetEpisode,
			Status:         "pending",
			MaxRetries:     5,
		}
		if strings.EqualFold(ev.MediaType, "anime") {
			item.EpisodeNumber = ev.EpisodeNumber
		}
		if queued, err := s.enqueuePlayback(r.Context(), item, observation); err == nil {
			if queued {
				queuedCount++
			}
			if resolveErr := s.db.ResolvePendingEpisodeReview(r.Context(), conn.UserID, trk, idempotencyKey); resolveErr != nil {
				s.Log("WARN", fmt.Sprintf("Could not resolve stale %s episode review for %q: %v", trk, ev.SeriesTitle, resolveErr))
			}
		} else {
			queueFailures = append(queueFailures, fmt.Sprintf("%s: %v", trk, err))
			s.Log("ERROR", fmt.Sprintf("Jellyfin outbox enqueue failed for %q (%s): %v", ev.SeriesTitle, trk, err))
		}
	}
	if queuedCount == 0 && len(queueFailures) > 0 {
		writeError(w, http.StatusInternalServerError, "Could not queue any tracker sync: "+strings.Join(queueFailures, "; "))
		return
	}
	s.Log("INFO", "WEBHOOK", fmt.Sprintf("Jellyfin scrobble handled: %q reported S%02dE%02d, catalog S%02dE%02d for user %q (%d queued, %d awaiting review; trackers %v)",
		ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, payload.Username, queuedCount, reviewCount, targetTrackers))
	if queuedCount == 0 && reviewCount > 0 && len(queueFailures) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "needs_review", "reason": "Episode mapping is missing; tracker updates were held for manual review", "reviews_created": reviewCount, "queue_skips": skippedTrackers})
		return
	}
	if queuedCount == 0 && len(skippedTrackers) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Special episode has no safe mapping for the selected trackers", "queue_skips": skippedTrackers})
		return
	}

	// Save source-level title metadata without optimistically creating/advancing Library
	// entries; Library updates happen once >= 1 tracker confirms the sync.
	libEntry := &model.LibraryEntry{
		UserID:            conn.UserID,
		MediaType:         ev.MediaType,
		SourceVideoFormat: sourceVideoFormat(payload.ItemType),
		Title:             ev.SeriesTitle,
	}
	if ev.TVDB != "" {
		libEntry.TVDBID = &ev.TVDB
	}
	if ev.TMDB != "" {
		libEntry.TMDBID = &ev.TMDB
	}
	if ev.IMDb != "" {
		libEntry.IMDBID = &ev.IMDb
	}
	setLibraryCatalogIDs(libEntry, mapped, ev.AniList, ev.MAL, reportedSeason)
	if queuedCount > 0 && !(ev.MediaType == "anime" && ev.SeasonNumber == 0) {
		_ = s.db.UpsertLibrarySourceTitle(r.Context(), conn.UserID, libEntry.SourceVideoFormat, libEntry.Title, libEntry.OriginalTitle, libEntry.TVDBID, libEntry.TMDBID, libEntry.IMDBID, libEntry.MALID, libEntry.AniListID)
	}

	status := "queued"
	if len(queueFailures) > 0 || len(skippedTrackers) > 0 || reviewCount > 0 {
		status = "partially_queued"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          status,
		"event":           ev.Event,
		"series":          ev.SeriesTitle,
		"episode":         ev.EpisodeNumber,
		"media_type":      ev.MediaType,
		"queued_tasks":    queuedCount,
		"reviews_created": reviewCount,
		"queue_errors":    queueFailures,
		"queue_skips":     skippedTrackers,
	})
}

type scanObservationContextKey struct{}

func withScanObservation(ctx context.Context, obs *model.PlaybackObservation) context.Context {
	return context.WithValue(ctx, scanObservationContextKey{}, obs)
}

func jellyfinProviderIDsFromMap(ids map[string]string) jellyfin.ProviderIds {
	out := make(jellyfin.ProviderIds, len(ids))
	for k, v := range ids {
		if strings.TrimSpace(v) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "tvdb":
			out["Tvdb"] = v
		case "tmdb":
			out["Tmdb"] = v
		case "imdb":
			out["Imdb"] = v
		case "anidb":
			out["AniDB"] = v
		case "anilist":
			out["AniList"] = v
		case "mal", "myanimelist":
			out["MAL"] = v
		default:
			out[k] = v
		}
	}
	return out
}

func fillJellyfinProviderIDs(ev *plexconn.ScrobbleEvent, ids jellyfin.ProviderIds) {
	if ev.AniList == "" {
		ev.AniList = ids.AniList()
	}
	if ev.MAL == "" {
		ev.MAL = ids.MAL()
	}
	if ev.TVDB == "" {
		ev.TVDB = ids.TVDB()
	}
	if ev.TMDB == "" {
		ev.TMDB = ids.TMDB()
	}
	if ev.AniDB == "" {
		ev.AniDB = ids.AniDB()
	}
	if ev.IMDb == "" {
		ev.IMDb = ids.IMDb()
	}
}

func jellyfinMappingCount(svc *mappings.Service) int64 {
	if svc == nil {
		return 0
	}
	return svc.Count()
}

func parseJellyfinPlaybackTime(raw string) *time.Time {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.9999999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			utc := t.UTC()
			return &utc
		}
	}
	return nil
}
