package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	silomod "github.com/dango-service/dango/internal/providers/libraries/silo"
	siloconn "github.com/dango-service/go-silo"
)

const mangaReadingRoutingKey = database.ReadingRoutingKey

// RoutedLibrary represents a media library detected on Plex or Jellyfin with its associated tracker routes.
type RoutedLibrary struct {
	RouteKey     string   `json:"route_key,omitempty"`
	ConnectionID string   `json:"connection_id,omitempty"`
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Server       string   `json:"server"` // "plex" or "jellyfin"
	ServerURL    string   `json:"server_url,omitempty"`
	Type         string   `json:"type"` // "show", "movie", etc.
	IsAnime      bool     `json:"is_anime"`
	Trackers     []string `json:"trackers"`
}

// SyncRoutingResponse represents the payload returned by GET /api/v1/sync/routing.
type SyncRoutingResponse struct {
	DirectVideoTrackers map[string][]string        `json:"direct_video_trackers"`
	APITokens           []model.UserToken          `json:"api_tokens,omitempty"`
	APITokenScopes      map[string]map[string]bool `json:"api_token_scopes,omitempty"`
	Connections         []routedConnection         `json:"connections"`
	WatchlistTrackers   []string               `json:"watchlist_trackers"`
	WarnSourceOverlap   bool                   `json:"warn_source_overlap"`
	Warnings            []LibrarySourceWarning `json:"warnings,omitempty"`
	Libraries           []RoutedLibrary        `json:"libraries"`
	Routing             map[string][]string    `json:"routing"`
	ConnectedTrackers   []string               `json:"connected_trackers"`
}

// handleSyncRoutingGet returns detected libraries and their tracker routing matrix.
func (s *Server) handleSyncRoutingGet(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	warningPreference, err := s.db.GetSetting(r.Context(), "sync_routing_warn_overlap_"+u.ID)
	if err != nil {
		writeError(w, 500, "Could not read routing preferences")
		return
	}

	routingMap := make(map[string][]string)
	raw, err := s.db.GetSetting(r.Context(), "sync_routing_"+u.ID)
	if err != nil || (raw != "" && json.Unmarshal([]byte(raw), &routingMap) != nil) || routingMap == nil {
		writeError(w, 500, "Could not read saved routes")
		return
	}
	routingChanged := removeRetiredTrackerRoutes(routingMap)

	// Retrieve authenticated and enabled trackers for user
	var connectedTrackers []string
	userTrackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err == nil {
		for _, t := range userTrackers {
			if strings.EqualFold(t.Tracker, "kitsu") {
				continue
			}
			if t.IsEnabled && t.AccessToken != "" {
				if (t.Tracker == "simkl" || t.Tracker == "trakt") && strings.TrimSpace(t.ClientID) == "" {
					continue
				}
				name := strings.ToLower(strings.TrimSpace(t.Tracker))
				if name == "mal" {
					name = "myanimelist"
				}
				if !slices.Contains(connectedTrackers, name) {
					connectedTrackers = append(connectedTrackers, name)
				}
			}
		}
	}
	if connectedTrackers == nil {
		connectedTrackers = []string{}
	}
	connTrackerMap := make(map[string]bool)
	for _, ct := range connectedTrackers {
		connTrackerMap[ct] = true
	}
	libraries := make([]RoutedLibrary, 0)
	seenNames := make(map[string]bool)

	// Discover libraries from connected media servers
	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err == nil {
		for _, conn := range conns {
			if !conn.IsActive {
				continue
			}
			if conn.ServerType == "silo" {
				client, clientErr := s.siloClient(&conn)
				if clientErr == nil {
					var libs []siloconn.Library
					libs, clientErr = client.Library.List(r.Context())
					if clientErr == nil {
						for _, lib := range libs {
							if !silomod.VideoLibrary(lib.Type) {
								continue
							}
							key := model.LibraryRouteKey("silo", conn.ID, lib.ID)
							routes, ok := routingMap[key]
							if !ok {
								routes = []string{}
								routingMap[key] = routes
								routingChanged = true
							}
							libraries = append(libraries, RoutedLibrary{ID: lib.ID, ConnectionID: conn.ID, RouteKey: key, Name: lib.Name, Server: "silo", Type: lib.Type, IsAnime: strings.Contains(strings.ToLower(lib.Name), "anime"), Trackers: routes})
						}
					}
				}
				if clientErr != nil {
					s.Log("WARN", "SCAN", "Silo library discovery failed: "+silomod.NormalizeReadError(clientErr).Error())
				}
			}
			if conn.ServerType == "plex" {
				token, decErr := crypto.Decrypt(conn.ServerToken, s.encKey)
				if decErr == nil && conn.ServerURL != "" {
					sections, secErr := s.plexSvc.GetLibraries(r.Context(), conn.ServerURL, token)
					if secErr == nil {
						for _, sec := range sections {
							if seenNames[conn.ID+":"+sec.Key] {
								continue
							}

							allowed, allowedErr := plexLibraryAllowed(conn.AllowedLibs, sec.Key, sec.Title)
							if allowedErr != nil || !allowed {
								continue
							}

							seenNames[conn.ID+":"+sec.Key] = true

							isAnime := strings.Contains(strings.ToLower(sec.Title), "anime")
							trackers, exists := routingMap[sec.Title]
							if !exists {
								trackers, exists = routingMap[sec.Key]
							}
							if !exists {
								// Only default trackers that are actually connected
								trackers = make([]string, 0)
								candidates := []string{"trakt", "simkl"}
								if isAnime {
									candidates = []string{"anilist", "myanimelist", "simkl"}
								}
								for _, cand := range candidates {
									if connTrackerMap[cand] {
										trackers = append(trackers, cand)
									}
								}
								routingMap[sec.Title] = trackers
								routingChanged = true
							}

							libraries = append(libraries, RoutedLibrary{
								ConnectionID: conn.ID,
								ID:           sec.Key,
								Name:         sec.Title,
								Server:       "plex",
								Type:         sec.Type,
								IsAnime:      isAnime,
								Trackers:     trackers,
							})
						}
					}
				}
			}

			if conn.ServerType == "jellyfin" {
				apiKey, decErr := crypto.Decrypt(conn.ServerToken, s.encKey)
				if decErr == nil && conn.ServerURL != "" {
					views, viewErr := s.jellyfinSvc.GetLibraries(r.Context(), conn.ServerURL, apiKey, conn.RemoteUserID)
					if viewErr == nil {
						for _, view := range views {
							if seenNames[conn.ID+":"+view.ID] {
								continue
							}

							seenNames[conn.ID+":"+view.ID] = true

							isAnime := strings.Contains(strings.ToLower(view.Name), "anime")
							trackers, exists := routingMap[view.Name]
							if !exists {
								trackers, exists = routingMap[view.ID]
							}
							if !exists {
								// Preserve a previous Jellyfin library selection when moving
								// its controls from Connections to Sync Routing.
								trackers = make([]string, 0)
								allowed, allowedErr := plexLibraryAllowed(conn.AllowedLibs, view.ID, view.Name)
								if allowedErr == nil && allowed {
									candidates := []string{"trakt", "simkl"}
									if isAnime {
										candidates = []string{"anilist", "myanimelist", "simkl"}
									}
									for _, cand := range candidates {
										if connTrackerMap[cand] {
											trackers = append(trackers, cand)
										}
									}
								}
								routingMap[view.Name] = trackers
								routingChanged = true
							}
							libraryType := strings.TrimSpace(view.CollectionType)
							if libraryType == "" && !strings.EqualFold(view.Type, "CollectionFolder") {
								libraryType = view.Type
							}
							if libraryType == "" {
								libraryType = "mixed"
							}

							libraries = append(libraries, RoutedLibrary{
								ConnectionID: conn.ID,
								ID:           view.ID,
								Name:         view.Name,
								Server:       "jellyfin",
								Type:         libraryType,
								IsAnime:      isAnime,
								Trackers:     trackers,
							})
						}
					}
				}
			}
		}
	}
	for i := range libraries {
		lib := &libraries[i]
		for _, conn := range conns {
			if conn.ID == lib.ConnectionID {
				lib.ServerURL = conn.ServerURL
				break
			}
		}
		if lib.ConnectionID == "" {
			continue
		}
		key := model.LibraryRouteKey(lib.Server, lib.ConnectionID, lib.ID)
		routes, ok := routingMap[key]
		if !ok {
			routes = lib.Trackers
			routingMap[key] = routes
			routingChanged = true
		}
		lib.RouteKey, lib.Trackers = key, routes
	}
	if routingChanged {
		data, marshalErr := json.Marshal(routingMap)
		if marshalErr == nil {
			_, marshalErr = s.db.SQLDB().ExecContext(r.Context(), `INSERT INTO system_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)
              ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at WHERE system_settings.value=?`, "sync_routing_"+u.ID, string(data), raw)
		}
		if marshalErr != nil {
			writeError(w, http.StatusInternalServerError, "Could not save discovered library routes")
			return
		}
	}

	// If no live servers reachable but routing map exists, expose recorded libraries
	if len(libraries) == 0 && len(routingMap) > 0 {
		for name, trackers := range routingMap {
			if isDirectRoute(name) || strings.HasPrefix(name, "library:") {
				continue
			}
			isAnime := strings.Contains(strings.ToLower(name), "anime")
			libraries = append(libraries, RoutedLibrary{
				ID:       name,
				Name:     name,
				Server:   "media",
				Type:     "mixed",
				IsAnime:  isAnime,
				Trackers: trackers,
			})
		}
	}

	connectionViews, err := s.watchlistRoutingConnections(r.Context(), u, conns)
	if err != nil {
		writeError(w, 500, "Could not read watchlist routing")
		return
	}
	watchlistTrackers := []string{}
	for _, desc := range s.ProviderRegistry().TrackerDescriptors() {
		if desc.Capabilities.SupportsWatchlist && desc.Capabilities.SupportsMediaType("anime") {
			watchlistTrackers = append(watchlistTrackers, desc.ID)
		}
	}
	if _, configured := routingMap[mangaReadingRoutingKey]; !configured {
		defaults := make([]string, 0, 2)
		for _, tracker := range []string{"anilist", "myanimelist"} {
			if connTrackerMap[tracker] {
				defaults = append(defaults, tracker)
			}
		}
		routingMap[mangaReadingRoutingKey] = defaults
	}

	directVideo := map[string][]string{}
	for _, mediaType := range []string{"anime", "show", "movie"} {
		key := database.VideoAPIRoute(mediaType)
		names, _ := s.enabledTrackerNames(userTrackers, mediaType)
		for _, name := range names {
			if connTrackerMap[name] && !slices.Contains(directVideo[key], name) {
				directVideo[key] = append(directVideo[key], name)
			}
		}
	}
	apiTokens, _ := s.db.GetUserTokens(r.Context(), u.ID)
	apiTokenScopes, _ := s.db.GetAPITokenScopes(r.Context(), u.ID)
	writeJSON(w, http.StatusOK, SyncRoutingResponse{
		DirectVideoTrackers: directVideo,
		APITokens:           apiTokens,
		APITokenScopes:      apiTokenScopes,
		Connections:         connectionViews,
		WatchlistTrackers:   watchlistTrackers,
		WarnSourceOverlap:   warningPreference != "false",
		Warnings:            librarySourceWarnings(libraries),
		Libraries:           libraries,
		Routing:             routingMap,
		ConnectedTrackers:   connectedTrackers,
	})
}

// handleSyncRoutingPost persists the user's library-to-tracker routing map.
func (s *Server) handleSyncRoutingPost(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req struct {
		RouteUpdates      map[string][]string        `json:"route_updates"`
		APITokenScopes    map[string]map[string]bool `json:"api_token_scopes"`
		Watchlist         *model.WatchlistPolicy     `json:"watchlist"`
		Routing           map[string][]string        `json:"routing"`
		WarnSourceOverlap *bool                      `json:"warn_source_overlap"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if req.Watchlist != nil {
		if err := s.validateWatchlistPolicy(r.Context(), u, req.Watchlist); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	if req.Routing != nil && req.RouteUpdates != nil {
		writeError(w, 400, "Choose a route update or a complete routing map")
		return
	}
	if req.Routing == nil && req.RouteUpdates == nil && req.APITokenScopes == nil && req.WarnSourceOverlap == nil && req.Watchlist == nil {
		req.Routing = make(map[string][]string)
	}
	removeRetiredTrackerRoutes(req.Routing)
	data, err := json.Marshal(req.Routing)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encode routing map")
		return
	}

	tx, err := s.db.SQLDB().BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, 500, "Could not save routing preferences")
		return
	}
	defer tx.Rollback()
	if req.Watchlist != nil {
		if err := database.SaveWatchlistPolicyTx(r.Context(), tx, u.ID, *req.Watchlist); err != nil {
			code := 500
			if errors.Is(err, database.ErrWatchlistPolicyConflict) {
				code = 409
			}
			writeError(w, code, err.Error())
			return
		}
	}
	values := map[string]string{}
	if req.RouteUpdates != nil {
		for _, list := range req.RouteUpdates {
			if list == nil {
				writeError(w, 400, "Use an empty list to disable a route")
				return
			}
		}
		updates, err := json.Marshal(req.RouteUpdates)
		if err != nil {
			writeError(w, 400, "Invalid route updates")
			return
		}
		_, err = tx.ExecContext(r.Context(), `INSERT INTO system_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)
            ON CONFLICT(key) DO UPDATE SET value=json_patch(system_settings.value,excluded.value),updated_at=CURRENT_TIMESTAMP`,
			"sync_routing_"+u.ID, string(updates))
		if err != nil {
			writeError(w, 500, "Could not update selected routes")
			return
		}
	}
	if req.Routing != nil {
		values["sync_routing_"+u.ID] = string(data)
	}
	if req.WarnSourceOverlap != nil {
		values["sync_routing_warn_overlap_"+u.ID] = fmt.Sprint(*req.WarnSourceOverlap)
	}
	if req.APITokenScopes != nil {
		existingScopes := map[string]map[string]bool{}
		var rawScopes string
		scopeScanErr := tx.QueryRowContext(r.Context(), `SELECT value FROM system_settings WHERE key = ?`, "api_token_scopes_"+u.ID).Scan(&rawScopes)
		if scopeScanErr != nil && !errors.Is(scopeScanErr, sql.ErrNoRows) {
			writeError(w, 500, "Could not load API token scopes")
			return
		}
		if strings.TrimSpace(rawScopes) != "" {
			if unmarshalErr := json.Unmarshal([]byte(rawScopes), &existingScopes); unmarshalErr != nil {
				writeError(w, 500, "Could not load API token scopes")
				return
			}
		}
		for tokenHash, scopeMap := range req.APITokenScopes {
			if strings.TrimSpace(tokenHash) == "" {
				continue
			}
			if existingScopes[tokenHash] == nil {
				existingScopes[tokenHash] = map[string]bool{}
			}
			for k, v := range scopeMap {
				if k == "video" || k == "reading" {
					existingScopes[tokenHash][k] = v
				}
			}
		}
		encodedScopes, marshalErr := json.Marshal(existingScopes)
		if marshalErr != nil {
			writeError(w, 500, "Could not encode API token scopes")
			return
		}
		values["api_token_scopes_"+u.ID] = string(encodedScopes)
	}
	for key, value := range values {
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO system_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, value); err != nil {
			writeError(w, 500, "Could not save routing preferences")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, 500, "Could not save routing preferences")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "saved",
		"routing": req.Routing,
	})
}

// FilterTrackersForLibrary matches an item's library against user routing rules and returns allowed trackers.
func (s *Server) FilterTrackersForLibrary(ctx context.Context, userID, libraryName, libraryID string, isAnime bool, enabledTrackers []string) []string {
	if len(enabledTrackers) == 0 {
		return nil
	}

	raw, err := s.db.GetSetting(ctx, "sync_routing_"+userID)
	var routingMap map[string][]string
	if err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &routingMap)
	}

	var allowedTrackers []string
	found := false

	if routingMap != nil && hasVideoLibraryRoutes(routingMap) {
		if list, ok := routingMap[libraryID]; ok && strings.HasPrefix(libraryID, "library:") {
			allowedTrackers = list
			found = true
		} else if list, ok := routingMap[libraryName]; ok {
			allowedTrackers = list
			found = true
		} else if list, ok := routingMap[libraryID]; ok {
			allowedTrackers = list
			found = true
		} else {
			for k, v := range routingMap {
				if strings.EqualFold(k, libraryName) || (libraryID != "" && strings.EqualFold(k, libraryID)) {
					allowedTrackers = v
					found = true
					break
				}
			}
		}
		// A saved routing matrix is an explicit allowlist. Unknown or renamed
		// libraries must fail closed instead of receiving smart-default trackers.
		if !found {
			return nil
		}
	}

	// Apply smart defaults when no custom configuration exists for this library
	if !found {
		if isAnime {
			allowedTrackers = []string{"anilist", "myanimelist", "simkl"}
		} else {
			allowedTrackers = []string{"trakt", "simkl"}
		}
	}

	var filtered []string
	for _, trk := range enabledTrackers {
		normTrk := strings.ToLower(strings.TrimSpace(trk))
		for _, allowed := range allowedTrackers {
			if strings.EqualFold(normTrk, strings.TrimSpace(allowed)) {
				filtered = append(filtered, trk)
				break
			}
		}
	}

	return filtered
}

// FilterTrackersForConnection selects the connection's own route. Legacy
// name-based entries remain readable for existing Plex/Jellyfin configurations.
func (s *Server) FilterTrackersForConnection(ctx context.Context, conn *model.MediaConnection, name, id string, anime bool, enabled []string) []string {
	key := model.LibraryRouteKey(conn.ServerType, conn.ID, id)
	raw, err := s.db.GetSetting(ctx, "sync_routing_"+conn.UserID)
	if err != nil {
		return nil
	}
	var routes map[string][]string
	if strings.TrimSpace(raw) != "" {
		if json.Unmarshal([]byte(raw), &routes) != nil {
			return nil
		}
	}
	if conn.ServerType == "silo" {
		// Silo is opt-in even if a legacy library elsewhere has the same name.
		if _, ok := routes[key]; !ok {
			return nil
		}
		return s.FilterTrackersForLibrary(ctx, conn.UserID, key, key, anime, enabled)
	}
	if _, ok := routes[key]; ok {
		return s.FilterTrackersForLibrary(ctx, conn.UserID, key, key, anime, enabled)
	}
	return s.FilterTrackersForLibrary(ctx, conn.UserID, name, id, anime, enabled)
}

// Direct scrobbles and untyped review requests use the same profile routes.
func (s *Server) directActivityTrackers(ctx context.Context, userID, tokenHash string, auths []model.TrackerAuth, mediaType string) (eligible, missing, readers []string, err error) {
	var connected []model.TrackerAuth
	for _, auth := range auths {
		if !auth.IsEnabled || strings.TrimSpace(auth.AccessToken) == "" {
			continue
		}
		auth.Tracker = strings.ToLower(strings.TrimSpace(auth.Tracker))
		if auth.Tracker == "mal" {
			auth.Tracker = "myanimelist"
		}
		connected = append(connected, auth)
		if (auth.Tracker == "anilist" || auth.Tracker == "myanimelist") && !slices.Contains(readers, auth.Tracker) {
			readers = append(readers, auth.Tracker)
		}
	}
	if model.IsReadingMediaType(mediaType) {
		for _, tracker := range readers {
			allowed, err := s.db.APITokenRouteEnabled(ctx, userID, tokenHash, mediaType, tracker)
			if err != nil {
				return nil, nil, nil, err
			}
			if allowed {
				eligible = append(eligible, tracker)
			}
		}
		return eligible, nil, readers, nil
	}
	types := []string{mediaType}
	if mediaType == "unknown" {
		types = []string{"anime", "show", "movie"}
	}
	for _, kind := range types {
		candidates, missingIDs := s.enabledTrackerNames(connected, kind)
		missing = append(missing, missingIDs...)
		for _, name := range candidates {
			allowed, err := s.db.APITokenRouteEnabled(ctx, userID, tokenHash, kind, name)
			if err != nil {
				return nil, nil, nil, err
			}
			if allowed && !slices.Contains(eligible, name) {
				eligible = append(eligible, name)
			}
		}
	}
	return eligible, missing, nil, nil
}

// FilterTrackersForReading applies the dedicated manga/reading route and only
// returns connected tracker clients that support reading progress.
func (s *Server) FilterTrackersForReading(ctx context.Context, userID string, enabledTrackers []string) ([]string, error) {
	var filtered []string
	for _, tracker := range enabledTrackers {
		allowed, err := s.db.ReadingTrackerEnabled(ctx, userID, tracker)
		if err != nil {
			return nil, err
		}
		if allowed {
			filtered = append(filtered, tracker)
		}
	}
	return filtered, nil
}

func isDirectRoute(key string) bool {
	return key == mangaReadingRoutingKey || key == database.AnimeAPIRoutingKey || key == database.VideoAPIRoutingKey || strings.HasPrefix(key, "api:")
}

func hasVideoLibraryRoutes(routing map[string][]string) bool {
	for key := range routing {
		if !isDirectRoute(key) {
			return true
		}
	}
	return false
}

func removeRetiredTrackerRoutes(routing map[string][]string) bool {
	changed := false
	for library, trackers := range routing {
		filtered := make([]string, 0, len(trackers))
		libraryChanged := false
		for _, tracker := range trackers {
			if strings.EqualFold(strings.TrimSpace(tracker), "kitsu") {
				changed = true
				libraryChanged = true
				continue
			}
			filtered = append(filtered, tracker)
		}
		if libraryChanged {
			routing[library] = filtered
		}
	}
	return changed
}
