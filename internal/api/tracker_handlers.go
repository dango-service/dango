package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	htmlstd "html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/google/uuid"
)

type oauthDirectTokenRequest struct {
	Tracker      string `json:"tracker"`
	Profile      string `json:"profile,omitempty"`
	Token        string `json:"token"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
}

type syncTriggerSettings struct {
	ScanModes    []string `json:"scan_modes"`
	PollInterval int      `json:"poll_interval"`
	ScanInterval int      `json:"scan_interval"`
}

func defaultSyncTriggerSettings() syncTriggerSettings {
	return syncTriggerSettings{ScanModes: []string{"webhook"}, PollInterval: 60, ScanInterval: 86400}
}

func (s *Server) loadSyncTriggerSettings(ctx context.Context, userID string) syncTriggerSettings {
	settings := defaultSyncTriggerSettings()
	raw, err := s.db.GetSetting(ctx, "sync_triggers_"+userID)
	if err != nil || raw == "" {
		return settings
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return defaultSyncTriggerSettings()
	}
	settings.ScanModes = normalizeScanModes(settings.ScanModes)
	if settings.PollInterval < 10 || settings.PollInterval > 3600 {
		settings.PollInterval = 60
	}
	if settings.ScanInterval < 300 || settings.ScanInterval > 604800 {
		settings.ScanInterval = 86400
	}
	return settings
}

func normalizeScanModes(modes []string) []string {
	valid := map[string]bool{"webhook": true, "poll": true, "periodic": true}
	seen := make(map[string]bool)
	result := make([]string, 0, len(modes))
	for _, mode := range modes {
		mode = strings.ToLower(strings.TrimSpace(mode))
		if valid[mode] && !seen[mode] {
			result = append(result, mode)
			seen[mode] = true
		}
	}
	return result
}

type oauthURLRequest struct {
	Tracker      string `json:"tracker"`
	Profile      string `json:"profile,omitempty"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	RedirectURI  string `json:"redirect_uri,omitempty"`
}

func (s *Server) isolatedOAuthForTarget(ctx context.Context, user *model.User, profile string) (bool, error) {
	if profile != "" && profile != user.Username && user.Role != "admin" {
		return false, fmt.Errorf("only administrators can configure another profile")
	}
	mode, err := s.db.GetSetting(ctx, "profile_oauth_mode")
	if err != nil {
		return false, err
	}
	secondary := user.Role != "admin" || (profile != "" && profile != user.Username)
	return mode == "isolated" && secondary, nil
}

type oauthExchangeRequest struct {
	Tracker      string `json:"tracker"`
	Profile      string `json:"profile,omitempty"`
	Code         string `json:"code"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	CodeVerifier string `json:"code_verifier,omitempty"`
	RedirectURI  string `json:"redirect_uri,omitempty"`
}

type genericDisconnectRequest struct {
	Tracker    string `json:"tracker,omitempty"`
	ServerType string `json:"server_type,omitempty"`
	Profile    string `json:"profile,omitempty"`
}

func writeProviderAuthError(w http.ResponseWriter, fallbackStatus int, err error) {
	var authErr *contracts.AuthError
	if errors.As(err, &authErr) && authErr.StatusCode > 0 {
		writeError(w, authErr.StatusCode, authErr.Error())
		return
	}
	writeError(w, fallbackStatus, err.Error())
}

func trackerSyncFlagsFromDescriptor(desc contracts.ProviderDescriptor) (syncAnime, syncShows, syncManga bool) {
	syncAnime = desc.Capabilities.SupportsMediaType(contracts.MediaTypeAnime)
	syncShows = desc.Capabilities.SupportsMediaType(contracts.MediaTypeShow) || desc.Capabilities.SupportsMediaType(contracts.MediaTypeMovie)
	syncManga = desc.Capabilities.SupportsMediaType(contracts.MediaTypeManga) || desc.Capabilities.SupportsMediaType(contracts.MediaTypeNovel)
	return
}

// handleOAuthDirectToken connects a tracker directly via a user-supplied personal access token or OAuth token.
func (s *Server) handleOAuthDirectToken(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req oauthDirectTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	rawToken := strings.TrimSpace(req.Token)
	if rawToken == "" {
		writeError(w, http.StatusBadRequest, "Token cannot be empty")
		return
	}

	reg := s.ProviderRegistry()
	mod, ok := reg.GetTracker(strings.TrimSpace(req.Tracker))
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Unsupported tracker %q for direct token authentication", req.Tracker))
		return
	}
	desc := mod.Describe()
	tracker := desc.ID
	req.ClientID = strings.TrimSpace(req.ClientID)
	if desc.Capabilities.RequiresClientID && req.ClientID == "" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%s Client ID is required (enter it in Connections, then authorize)", strings.ToUpper(tracker)))
		return
	}

	var (
		username string
		err      error
	)
	switch verifier := mod.(type) {
	case contracts.DirectTokenWithClientVerifier:
		username, err = verifier.VerifyTokenWithClient(r.Context(), req.ClientID, rawToken)
	case contracts.DirectTokenVerifier:
		username, err = verifier.VerifyToken(r.Context(), rawToken)
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Unsupported tracker %q for direct token authentication", req.Tracker))
		return
	}
	if err != nil {
		writeProviderAuthError(w, http.StatusUnauthorized, err)
		return
	}

	// Encrypt token before persisting
	encToken, err := crypto.Encrypt(rawToken, s.encKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encrypt access token")
		return
	}
	var encClientSecret string
	if strings.TrimSpace(req.ClientSecret) != "" {
		encClientSecret, err = crypto.Encrypt(strings.TrimSpace(req.ClientSecret), s.encKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to encrypt tracker client secret")
			return
		}
	}

	targetUserID := u.ID
	if req.Profile != "" && req.Profile != u.Username {
		if u.Role != "admin" {
			writeError(w, http.StatusForbidden, "Only administrators can configure tracker credentials for other profiles")
			return
		}
		targetUser, err := s.db.GetUserByUsername(r.Context(), req.Profile)
		if err != nil || targetUser == nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Target profile %q not found", req.Profile))
			return
		}
		targetUserID = targetUser.ID
	}

	if username == "authenticated" {
		username = ""
	}

	syncAnime, syncShows, syncManga := trackerSyncFlagsFromDescriptor(desc)
	trackerAuth := &model.TrackerAuth{
		ID:              uuid.NewString(),
		UserID:          targetUserID,
		Tracker:         tracker,
		TrackerUsername: username,
		AccessToken:     encToken,
		ClientID:        req.ClientID,
		ClientSecret:    encClientSecret,
		TokenType:       "Bearer",
		IsEnabled:       true,
		SyncAnime:       syncAnime,
		SyncShows:       syncShows,
		SyncManga:       syncManga,
	}

	if err := s.db.UpsertTrackerAuth(r.Context(), trackerAuth); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Database error storing tracker credentials: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "connected",
		"tracker":  tracker,
		"username": username,
	})
}

func (s *Server) resolveTrackerDevCredentials(ctx context.Context, userID, tracker string) (string, string) {
	candidates := []string{tracker}
	if tracker == "mal" {
		candidates = append(candidates, "myanimelist")
	} else if tracker == "myanimelist" {
		candidates = append(candidates, "mal")
	}

	// 1. Check specified user's existing tracker auth
	if userID != "" {
		for _, trk := range candidates {
			if auth, err := s.db.GetTrackerAuth(ctx, userID, trk); err == nil && auth != nil && auth.ClientID != "" {
				secret := ""
				if auth.ClientSecret != "" {
					if dec, err := crypto.Decrypt(auth.ClientSecret, s.encKey); err == nil {
						secret = dec
					}
				}
				return auth.ClientID, secret
			}
		}
	}

	// 2. Check primary admin user
	var adminID string
	err := s.db.SQLDB().QueryRowContext(ctx, `SELECT id FROM users WHERE role = 'admin' ORDER BY created_at ASC LIMIT 1`).Scan(&adminID)
	if err == nil && adminID != "" && adminID != userID {
		for _, trk := range candidates {
			if auth, err := s.db.GetTrackerAuth(ctx, adminID, trk); err == nil && auth != nil && auth.ClientID != "" {
				secret := ""
				if auth.ClientSecret != "" {
					if dec, err := crypto.Decrypt(auth.ClientSecret, s.encKey); err == nil {
						secret = dec
					}
				}
				return auth.ClientID, secret
			}
		}
	}
	return "", ""
}

func (s *Server) saveTrackerDevCredentials(ctx context.Context, userID, tracker, clientID, clientSecret string) error {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" {
		return nil
	}
	var encSecret string
	if clientSecret != "" {
		var err error
		encSecret, err = crypto.Encrypt(clientSecret, s.encKey)
		if err != nil {
			return err
		}
	}
	existing, err := s.db.GetTrackerAuth(ctx, userID, tracker)
	if err == nil && existing != nil {
		existing.ClientID = clientID
		if encSecret != "" {
			existing.ClientSecret = encSecret
		}
		return s.db.UpsertTrackerAuth(ctx, existing)
	}
	auth := &model.TrackerAuth{
		ID:           uuid.NewString(),
		UserID:       userID,
		Tracker:      tracker,
		ClientID:     clientID,
		ClientSecret: encSecret,
		IsEnabled:    false,
	}
	return s.db.UpsertTrackerAuth(ctx, auth)
}

// handleOAuthURL generates an OAuth2 authorization URL for tracker authentication.
// handleOAuthURL generates an OAuth2 authorization URL for tracker authentication.
func (s *Server) handleOAuthURL(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req oauthURLRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	reg := s.ProviderRegistry()
	mod, ok := reg.GetTracker(strings.TrimSpace(req.Tracker))
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("OAuth URL flow not supported for tracker %q", req.Tracker))
		return
	}
	desc := mod.Describe()
	tracker := desc.ID
	req.ClientID = strings.TrimSpace(req.ClientID)

	isolated, modeErr := s.isolatedOAuthForTarget(r.Context(), u, req.Profile)
	if modeErr != nil {
		writeError(w, http.StatusForbidden, "Cannot configure OAuth for this profile")
		return
	}
	if isolated && req.ClientID == "" {
		writeError(w, http.StatusBadRequest, "This profile requires its own OAuth Client ID")
		return
	}

	// Save admin credentials if explicitly supplied
	if u.Role == "admin" && req.Profile == "" && req.ClientID != "" {
		_ = s.saveTrackerDevCredentials(r.Context(), u.ID, tracker, req.ClientID, req.ClientSecret)
	}

	// Resolve shared server credentials if ClientID is not passed
	if req.ClientID == "" {
		storedID, storedSecret := s.resolveTrackerDevCredentials(r.Context(), u.ID, tracker)
		req.ClientID = storedID
		if req.ClientSecret == "" {
			req.ClientSecret = storedSecret
		}
	}

	stateBytes := make([]byte, 16)
	_, _ = rand.Read(stateBytes)
	state := hex.EncodeToString(stateBytes)

	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = "http://localhost:8080/api/v1/integrations/oauth-callback"
	}

	var (
		urlRes *contracts.AuthorizationURLResult
		err    error
	)
	switch flow := mod.(type) {
	case contracts.PKCEOAuthFlowHandler:
		urlRes, err = flow.PrepareAuthorizationURL(r.Context(), req.ClientID, redirectURI, state, nil)
	case contracts.OAuthFlowHandler:
		var rawURL string
		rawURL, err = flow.GetAuthorizationURL(r.Context(), req.ClientID, redirectURI, state, nil)
		if err == nil {
			urlRes = &contracts.AuthorizationURLResult{AuthURL: rawURL}
		}
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("OAuth URL flow not supported for tracker %q", req.Tracker))
		return
	}
	if err != nil {
		writeProviderAuthError(w, http.StatusBadRequest, err)
		return
	}

	payload := map[string]string{
		"auth_url": urlRes.AuthURL,
		"state":    state,
	}
	if urlRes.CodeVerifier != "" {
		payload["code_verifier"] = urlRes.CodeVerifier
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleOAuthExchange exchanges an authorization code for an access token with a tracker provider.
func (s *Server) handleOAuthExchange(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req oauthExchangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	reg := s.ProviderRegistry()
	mod, ok := reg.GetTracker(strings.TrimSpace(req.Tracker))
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("OAuth exchange not supported for tracker %q", req.Tracker))
		return
	}
	oauthHandler, ok := mod.(contracts.OAuthFlowHandler)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("OAuth exchange not supported for tracker %q", req.Tracker))
		return
	}

	desc := mod.Describe()
	tracker := desc.ID
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.RedirectURI = strings.TrimSpace(req.RedirectURI)
	req.CodeVerifier = strings.TrimSpace(req.CodeVerifier)
	req.ClientSecret = strings.TrimSpace(req.ClientSecret)

	isolated, err := s.isolatedOAuthForTarget(r.Context(), u, req.Profile)
	if err != nil {
		writeError(w, http.StatusForbidden, "Cannot configure OAuth for this profile")
		return
	}
	if isolated && req.ClientID == "" {
		writeError(w, http.StatusBadRequest, "This profile requires its own OAuth Client ID")
		return
	}
	var storedID, storedSecret string
	if !isolated {
		storedID, storedSecret = s.resolveTrackerDevCredentials(r.Context(), u.ID, tracker)
	}
	if req.ClientID == "" {
		req.ClientID = storedID
	}
	if req.ClientSecret == "" && req.ClientID == storedID {
		req.ClientSecret = storedSecret
	}

	tokenRes, err := oauthHandler.ExchangeCode(r.Context(), req.ClientID, req.ClientSecret, req.RedirectURI, req.Code, req.CodeVerifier)
	if err != nil {
		writeProviderAuthError(w, http.StatusBadRequest, err)
		return
	}
	if tokenRes == nil || strings.TrimSpace(tokenRes.AccessToken) == "" {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("%s token exchange returned an empty access token", desc.DisplayName))
		return
	}

	var expiresAt *time.Time
	if tokenRes.ExpiresIn > 0 {
		exp := time.Now().Add(time.Duration(tokenRes.ExpiresIn) * time.Second)
		expiresAt = &exp
	}

	encAccess, err := crypto.Encrypt(tokenRes.AccessToken, s.encKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encrypt access token")
		return
	}

	var encRefresh string
	if tokenRes.RefreshToken != "" {
		encRefresh, err = crypto.Encrypt(tokenRes.RefreshToken, s.encKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to encrypt refresh token")
			return
		}
	}
	var encClientSecret string
	if !tokenRes.OmitClientSecret && req.ClientSecret != "" {
		encClientSecret, err = crypto.Encrypt(req.ClientSecret, s.encKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to encrypt tracker client secret")
			return
		}
	}

	targetUserID := u.ID
	if req.Profile != "" && req.Profile != u.Username {
		if u.Role != "admin" {
			writeError(w, http.StatusForbidden, "Only administrators can configure tracker credentials for other profiles")
			return
		}
		targetUser, err := s.db.GetUserByUsername(r.Context(), req.Profile)
		if err != nil || targetUser == nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Target profile %q not found", req.Profile))
			return
		}
		targetUserID = targetUser.ID
	}

	username := tokenRes.Username
	if username == "authenticated" {
		username = ""
	}

	syncAnime, syncShows, syncManga := trackerSyncFlagsFromDescriptor(desc)
	trackerAuth := &model.TrackerAuth{
		ID:              uuid.NewString(),
		UserID:          targetUserID,
		Tracker:         tracker,
		TrackerUsername: username,
		AccessToken:     encAccess,
		RefreshToken:    encRefresh,
		ClientID:        req.ClientID,
		ClientSecret:    encClientSecret,
		RedirectURI:     req.RedirectURI,
		TokenType:       "Bearer",
		ExpiresAt:       expiresAt,
		IsEnabled:       true,
		SyncAnime:       syncAnime,
		SyncShows:       syncShows,
		SyncManga:       syncManga,
	}

	if err := s.db.UpsertTrackerAuth(r.Context(), trackerAuth); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Database error storing tracker credentials: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "connected",
		"tracker":  tracker,
		"username": username,
	})
}

// handleGenericDisconnect handles disconnection of any tracker or media server.
func (s *Server) handleGenericDisconnect(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req genericDisconnectRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	if req.Tracker != "" {
		tracker := strings.ToLower(strings.TrimSpace(req.Tracker))
		if tracker == "mal" {
			tracker = "myanimelist"
		}
		_ = s.db.DeleteTrackerAuth(r.Context(), u.ID, tracker)
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "disconnected",
			"tracker": tracker,
		})
		return
	}

	if req.ServerType != "" {
		serverType := strings.ToLower(strings.TrimSpace(req.ServerType))
		conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to load media server connections")
			return
		}
		profile := strings.TrimSpace(req.Profile)
		deleted := 0
		for _, conn := range conns {
			if !strings.EqualFold(conn.ServerType, serverType) {
				continue
			}
			if profile != "" && !strings.EqualFold(conn.RemoteUserID, profile) && !strings.EqualFold(conn.RemoteUsername, profile) {
				continue
			}
			if err := s.db.DeleteConnection(r.Context(), conn.ID, u.ID); err != nil {
				writeError(w, http.StatusInternalServerError, "Failed to disconnect media server")
				return
			}
			deleted++
		}
		if deleted == 0 && profile != "" {
			writeError(w, http.StatusNotFound, "Matching media server connection not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "disconnected",
			"server_type": serverType,
			"profile":     profile,
		})
		return
	}

	writeError(w, http.StatusBadRequest, "Provide either tracker or server_type to disconnect")
}

// handleSyncOptions manages user synchronization preferences (GET or POST).
func (s *Server) handleSyncOptions(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	if r.Method == http.MethodGet {
		settings, err := s.db.GetSyncSettings(r.Context(), u.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to load sync settings")
			return
		}
		rules, _ := s.db.GetSyncRules(r.Context(), u.ID)
		triggers := s.loadSyncTriggerSettings(r.Context(), u.ID)
		maintenance := s.loadSyncMaintenanceSettings(r.Context(), u.ID)
		refresh := s.loadMappingRefreshSettings(r.Context())
		resp := map[string]any{
			"user_id":                        settings.UserID,
			"dry_run":                        s.isDryRun.Load(),
			"auto_complete":                  settings.AutoComplete,
			"auto_rewatch":                   settings.AutoRewatch,
			"auto_resume_abandoned":          settings.AutoResumeAbandoned,
			"allow_rollback":                 false,
			"mirror_series_in_anime":         false,
			"cache_posters_on_disk":          true,
			"poster_cache_retention_days":    s.posterCacheRetentionDays(r.Context()),
			"backfill_previous_episodes":     settings.BackfillPreviousEpisodes,
			"trakt_episode_suggestions":      settings.TraktEpisodeSuggestions,
			"updated_at":                     settings.UpdatedAt,
			"excluded_collections":           []string{},
			"excluded_tags":                  []string{},
			"excluded_genres":                []string{},
			"search_fallback_threshold":      85,
			"novel_catalog_lookup":           true,
			"novel_skip_missing_review":      false,
			"rule_user_rating":               true,
			"rule_rating_requires_completed": true,
			"rule_started_at":                true,
			"rule_finished_at":               true,
			"rule_repeats":                   true,
			"scrobble_threshold":             0.85,
			"scan_modes":                     triggers.ScanModes,
			"poll_interval":                  triggers.PollInterval,
			"scan_interval":                  triggers.ScanInterval,
			"completed_retention":            maintenance.CompletedRetention,
			"dead_retention":                 maintenance.DeadRetention,
			"backup_retention_days":          maintenance.BackupRetentionDays,
			"rebuild_schedule":               refresh.Schedule,
			"anime_mappings_url":             refresh.AnimeURL,
			"manga_mappings_url":             refresh.MangaURL,
			"mappings_url":                   refresh.MangaURL,
		}
		profileOAuthMode, _ := s.db.GetSetting(r.Context(), "profile_oauth_mode")
		if profileOAuthMode == "" {
			profileOAuthMode = "shared"
		}
		resp["profile_oauth_mode"] = profileOAuthMode
		if rules != nil {
			if rules.ExcludedCollections != nil {
				resp["excluded_collections"] = rules.ExcludedCollections
			}
			if rules.ExcludedTags != nil {
				resp["excluded_tags"] = rules.ExcludedTags
			}
			if rules.ExcludedGenres != nil {
				resp["excluded_genres"] = rules.ExcludedGenres
			}
			resp["search_fallback_threshold"] = rules.SearchFallbackThreshold
			resp["novel_catalog_lookup"] = rules.NovelCatalogLookup
			resp["novel_skip_missing_review"] = rules.NovelSkipMissingReview
			resp["private_adult_anime"] = rules.PrivateAdultAnime
			resp["private_adult_reading"] = rules.PrivateAdultReading
			resp["rule_progress"] = rules.ProgressEnabled()
			resp["rule_status"] = rules.StatusEnabled()
			resp["watchlist_sync"], _ = s.db.WatchlistSyncEnabled(r.Context(), u.ID, rules)
			resp["rule_user_rating"] = rules.UserRating
			resp["rule_rating_requires_completed"] = rules.RatingRequiresCompleted
			resp["rule_started_at"] = rules.StartedAt
			resp["rule_finished_at"] = rules.FinishedAt
			resp["rule_update_dates_on_rewatch"] = rules.UpdateDatesOnRewatch
			resp["rule_update_dates_on_reread"] = rules.UpdateDatesOnReread
			resp["rule_repeats"] = rules.Repeats
			resp["scrobble_threshold"] = rules.ScrobbleThreshold
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	var options map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024*64)).Decode(&options); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	values := map[string]string{}
	for _, key := range []string{"auto_complete", "auto_rewatch", "auto_resume_abandoned", "allow_rollback", "mirror_series_in_anime", "backfill_previous_episodes", "novel_catalog_lookup", "novel_skip_missing_review", "private_adult_anime", "private_adult_reading", "rule_progress", "rule_status", "watchlist_sync", "dry_run", "rule_user_rating", "rule_rating_requires_completed", "rule_started_at", "rule_finished_at", "rule_update_dates_on_rewatch", "rule_update_dates_on_reread", "rule_repeats", "trakt_episode_suggestions"} {
		if value, exists := options[key]; exists {
			if _, ok := value.(bool); !ok {
				writeError(w, http.StatusBadRequest, key+" must be a boolean")
				return
			}
		}
	}
	if raw, exists := options["scrobble_threshold"]; exists {
		value, ok := raw.(float64)
		if !ok || value <= 0 || value > 1 {
			writeError(w, http.StatusBadRequest, "scrobble_threshold must be greater than 0 and at most 1")
			return
		}
	}
	if raw, exists := options["dry_run"]; exists && raw.(bool) != s.isDryRun.Load() && u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Only administrators can change global simulation mode")
		return
	}
	for _, key := range []string{"excluded_collections", "excluded_tags", "excluded_genres"} {
		if raw, exists := options[key]; exists {
			list, ok := raw.([]any)
			if !ok {
				writeError(w, 400, key+" must be an array of strings")
				return
			}
			for _, value := range list {
				if _, ok := value.(string); !ok {
					writeError(w, 400, key+" must contain strings")
					return
				}
			}
		}
	}
	if raw, exists := options["search_fallback_threshold"]; exists {
		number, ok := raw.(float64)
		if !ok || number != float64(int(number)) || number < -1 || number > 100 {
			writeError(w, 400, "search_fallback_threshold must be an integer between -1 and 100")
			return
		}
	}
	if raw, exists := options["profile_oauth_mode"]; exists {
		mode, ok := raw.(string)
		if !ok || (mode != "shared" && mode != "isolated") {
			writeError(w, 400, "Invalid profile_oauth_mode")
			return
		}
		if u.Role != "admin" {
			writeError(w, 403, "Admin role required")
			return
		}
		values["profile_oauth_mode"] = mode
	}
	retentionDays := s.posterCacheRetentionDays(r.Context())
	if raw, exists := options["poster_cache_retention_days"]; exists {
		if u.Role != "admin" {
			writeError(w, http.StatusForbidden, "Only administrators can change poster cache retention")
			return
		}
		value, ok := raw.(float64)
		if !ok || value != float64(int(value)) || value < 1 || value > 3650 {
			writeError(w, http.StatusBadRequest, "poster_cache_retention_days must be an integer between 1 and 3650")
			return
		}
		retentionDays = int(value)
	}
	triggers := s.loadSyncTriggerSettings(r.Context(), u.ID)
	if rawModes, exists := options["scan_modes"]; exists {
		values, ok := rawModes.([]any)
		if !ok {
			writeError(w, http.StatusBadRequest, "scan_modes must be an array of webhook, poll, or periodic")
			return
		}
		modes := make([]string, 0, len(values))
		for _, value := range values {
			mode, ok := value.(string)
			if !ok {
				writeError(w, http.StatusBadRequest, "scan_modes must contain only webhook, poll, or periodic")
				return
			}
			mode = strings.ToLower(strings.TrimSpace(mode))
			if mode != "webhook" && mode != "poll" && mode != "periodic" {
				writeError(w, http.StatusBadRequest, "scan_modes must contain only webhook, poll, or periodic")
				return
			}
			modes = append(modes, mode)
		}
		triggers.ScanModes = normalizeScanModes(modes)
	}
	for key, target := range map[string]*int{"poll_interval": &triggers.PollInterval, "scan_interval": &triggers.ScanInterval} {
		if raw, exists := options[key]; exists {
			value, ok := raw.(float64)
			min, max := 10.0, 3600.0
			if key == "scan_interval" {
				min, max = 300, 604800
			}
			if !ok || value != float64(int(value)) || value < min || value > max {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("%s must be an integer between %.0f and %.0f", key, min, max))
				return
			}
			*target = int(value)
		}
	}
	maintenance := s.loadSyncMaintenanceSettings(r.Context(), u.ID)
	if raw, exists := options["completed_retention"]; exists {
		value, ok := raw.(string)
		if !ok {
			writeError(w, http.StatusBadRequest, "completed_retention must be a Go duration such as 60m or 720h, or 0 to keep all")
			return
		}
		if _, err := parseRetentionDuration(value); err != nil {
			writeError(w, http.StatusBadRequest, "completed_retention must be 0 or a duration up to 10 years")
			return
		}
		maintenance.CompletedRetention = strings.TrimSpace(value)
	}
	if raw, exists := options["dead_retention"]; exists {
		value, ok := raw.(string)
		if !ok {
			writeError(w, http.StatusBadRequest, "dead_retention must be a Go duration such as 720h, or 0 to keep all")
			return
		}
		if _, err := parseRetentionDuration(value); err != nil {
			writeError(w, http.StatusBadRequest, "dead_retention must be 0 or a duration up to 10 years")
			return
		}
		maintenance.DeadRetention = strings.TrimSpace(value)
	}
	if raw, exists := options["backup_retention_days"]; exists {
		value, ok := raw.(float64)
		if !ok || value != float64(int(value)) || value < 0 || value > 3650 {
			writeError(w, http.StatusBadRequest, "backup_retention_days must be an integer between 0 and 3650; 0 keeps all snapshots")
			return
		}
		maintenance.BackupRetentionDays = int(value)
	}
	refresh := s.loadMappingRefreshSettings(r.Context())
	if u.Role == "admin" {
		if raw, exists := options["rebuild_schedule"]; exists {
			value, ok := raw.(string)
			if !ok {
				writeError(w, http.StatusBadRequest, "rebuild_schedule must be a five-field cron expression")
				return
			}
			if _, err := parseCronSchedule(value); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid rebuild_schedule: %v", err))
				return
			}
			refresh.Schedule = strings.TrimSpace(value)
		}
		for key, target := range map[string]*string{"anime_mappings_url": &refresh.AnimeURL, "manga_mappings_url": &refresh.MangaURL} {
			if raw, exists := options[key]; exists {
				value, ok := raw.(string)
				if !ok || !validHTTPURL(value) {
					writeError(w, http.StatusBadRequest, key+" must be a valid HTTP or HTTPS URL")
					return
				}
				*target = strings.TrimSpace(value)
			}
		}
		refresh.MangaURL = mappings.NormalizeSourceURL("manga", refresh.MangaURL)
	}

	settings, err := s.db.GetSyncSettings(r.Context(), u.ID)
	if err != nil || settings == nil {
		settings = &model.SyncSettings{
			UserID:              u.ID,
			AutoComplete:        true,
			AutoRewatch:         true,
			AutoResumeAbandoned: true,
			AllowRollback:       false,
			MirrorSeriesInAnime: false,
			CachePostersOnDisk:  true,
		}
	}

	if v, ok := options["auto_complete"].(bool); ok {
		settings.AutoComplete = v
	}
	if v, ok := options["auto_rewatch"].(bool); ok {
		settings.AutoRewatch = v
	}
	if v, ok := options["auto_resume_abandoned"].(bool); ok {
		settings.AutoResumeAbandoned = v
	}
	settings.AllowRollback, settings.MirrorSeriesInAnime = false, false
	settings.CachePostersOnDisk = true
	if v, ok := options["backfill_previous_episodes"].(bool); ok {
		settings.BackfillPreviousEpisodes = v
	}
	if v, ok := options["trakt_episode_suggestions"].(bool); ok {
		settings.TraktEpisodeSuggestions = v
	}

	parseStringSlice := func(key string) []string {
		var res []string
		if val, exists := options[key]; exists && val != nil {
			if slice, ok := val.([]any); ok {
				for _, item := range slice {
					if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
						res = append(res, strings.TrimSpace(str))
					}
				}
			}
		}
		return res
	}

	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync matching options")
		return
	}
	if _, exists := options["excluded_collections"]; exists {
		rules.ExcludedCollections = parseStringSlice("excluded_collections")
	}
	if _, exists := options["excluded_tags"]; exists {
		rules.ExcludedTags = parseStringSlice("excluded_tags")
	}
	if _, exists := options["excluded_genres"]; exists {
		rules.ExcludedGenres = parseStringSlice("excluded_genres")
	}
	if raw, ok := options["search_fallback_threshold"].(float64); ok {
		rules.SearchFallbackThreshold = int(raw)
	}
	if rules.SearchFallbackThreshold < -1 || rules.SearchFallbackThreshold > 100 {
		writeError(w, http.StatusBadRequest, "search_fallback_threshold must be between -1 and 100")
		return
	}
	if value, ok := options["novel_catalog_lookup"].(bool); ok {
		rules.NovelCatalogLookup = value
	}
	if value, ok := options["novel_skip_missing_review"].(bool); ok {
		rules.NovelSkipMissingReview = value
	}
	if value, ok := options["private_adult_anime"].(bool); ok {
		rules.PrivateAdultAnime = value
	}
	if value, ok := options["private_adult_reading"].(bool); ok {
		rules.PrivateAdultReading = value
	}
	if value, ok := options["rule_progress"].(bool); ok {
		rules.Progress = &value
	}
	if value, ok := options["rule_status"].(bool); ok {
		rules.Status = &value
	}
	if value, ok := options["watchlist_sync"].(bool); ok {
		rules.WatchlistSync = &value
	}
	if value, ok := options["rule_user_rating"].(bool); ok {
		rules.UserRating = value
	}
	if value, ok := options["rule_rating_requires_completed"].(bool); ok {
		rules.RatingRequiresCompleted = value
	}
	if value, ok := options["rule_started_at"].(bool); ok {
		rules.StartedAt = value
	}
	if value, ok := options["rule_finished_at"].(bool); ok {
		rules.FinishedAt = value
	}
	if value, ok := options["rule_update_dates_on_rewatch"].(bool); ok {
		rules.UpdateDatesOnRewatch = value
	}
	if value, ok := options["rule_update_dates_on_reread"].(bool); ok {
		rules.UpdateDatesOnReread = value
	}
	if value, ok := options["rule_repeats"].(bool); ok {
		rules.Repeats = value
	}
	if value, ok := options["scrobble_threshold"].(float64); ok {
		rules.ScrobbleThreshold = value
	}
	if _, exists := options["poster_cache_retention_days"]; exists {
		values["poster_cache_retention_days"] = strconv.Itoa(retentionDays)
	}
	triggerJSON, err := json.Marshal(triggers)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encode scan trigger settings")
		return
	}
	values["sync_triggers_"+u.ID] = string(triggerJSON)
	maintenanceJSON, err := json.Marshal(maintenance)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encode retention settings")
		return
	}
	values[maintenanceSettingsPrefix+u.ID] = string(maintenanceJSON)
	if u.Role == "admin" {
		refreshJSON, err := json.Marshal(refresh)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to encode mapping refresh settings")
			return
		}
		values[mappingRefreshSettingsKey] = string(refreshJSON)
	}

	if raw, exists := options["dry_run"]; exists && u.Role == "admin" {
		values["sync_dry_run"] = strconv.FormatBool(raw.(bool))
	}
	if err := s.db.SaveSyncPreferences(r.Context(), settings, rules, values); err != nil {
		writeError(w, 500, "Failed to persist sync preferences: "+err.Error())
		return
	}
	if raw, exists := options["dry_run"]; exists && u.Role == "admin" {
		s.isDryRun.Store(raw.(bool))
		if s.outboxEngine != nil {
			s.outboxEngine.SetDryRun(raw.(bool))
		}
	}
	if _, exists := options["poster_cache_retention_days"]; exists {
		s.posterCacheCleanupAt.Store(0)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":                      "saved",
		"settings":                    settings,
		"rules":                       rules,
		"poster_cache_retention_days": retentionDays,
		"scan_modes":                  triggers.ScanModes,
		"poll_interval":               triggers.PollInterval,
		"scan_interval":               triggers.ScanInterval,
		"completed_retention":         maintenance.CompletedRetention,
		"dead_retention":              maintenance.DeadRetention,
		"backup_retention_days":       maintenance.BackupRetentionDays,
		"rebuild_schedule":            refresh.Schedule,
		"anime_mappings_url":          refresh.AnimeURL,
		"manga_mappings_url":          refresh.MangaURL,
	})
}

// handleOAuthCallback serves an HTML response to complete the popup OAuth2 flow
// by posting the authorization code and state back to the parent window and closing the popup.
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	errParam := r.URL.Query().Get("error")
	errDesc := r.URL.Query().Get("error_description")
	codeHTML := htmlstd.EscapeString(code)
	codeJS, _ := json.Marshal(code)
	stateJS, _ := json.Marshal(state)
	errJS, _ := json.Marshal(errParam)
	errDescJS, _ := json.Marshal(errDesc)

	html := fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <title>Dango OAuth Authorization</title>
  <style>
    body {
      background: #0d0f12;
      color: #f1f5f9;
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      min-height: 100vh;
      margin: 0;
      padding: 1.5rem;
      text-align: center;
      box-sizing: border-box;
    }
    .card {
      background: #181c24;
      border: 1px solid #2e384d;
      border-radius: 12px;
      padding: 2rem;
      max-width: 480px;
      width: 100%%;
      box-shadow: 0 8px 24px rgba(0,0,0,0.4);
    }
    h2 { margin: 0 0 0.75rem; font-size: 1.25rem; }
    p { color: #94a3b8; font-size: 0.9rem; line-height: 1.5; margin: 0 0 1rem; }
    code { background: #0b0d11; padding: 0.35rem 0.65rem; border-radius: 6px; font-size: 0.85rem; color: #38bdf8; word-break: break-all; }
  </style>
</head>
<body>
  <div class="card">
    <h2>Connecting to Dango...</h2>
    <p id="msg">Completing authorization, please wait...</p>
    <div id="fallback" style="display:none; margin-top:1rem;">
      <p>If this window does not close automatically, copy this code into Dango:</p>
      <code>%s</code>
    </div>
  </div>
  <script>
    (function() {
      const code = %s;
      const state = %s;
      const error = %s;
      const errDesc = %s;

      if (window.opener) {
        try {
          window.opener.postMessage({
            type: "oauth-callback",
            code: code,
            state: state,
            error: error || errDesc
          }, window.location.origin);
          document.getElementById("msg").textContent = "Success! Closing window...";
          setTimeout(function() { window.close(); }, 600);
          return;
        } catch (e) {
          console.error("postMessage failed:", e);
        }
      }
      if (code) {
        document.getElementById("fallback").style.display = "block";
        document.getElementById("msg").textContent = "Authorization approved!";
      } else if (error) {
        document.getElementById("msg").textContent = "Authorization error: " + (errDesc || error);
        document.getElementById("msg").style.color = "#ef4444";
      }
    })();
  </script>
</body>
</html>`, codeHTML, codeJS, stateJS, errJS, errDescJS)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}
