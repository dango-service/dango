package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// ============================================================================
// Auth & Setup Handlers
// ============================================================================

type setupRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	if !s.authLimiter.Allow(clientIP) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "Too many setup attempts. Please try again later.")
		return
	}

	s.setupMu.Lock()
	defer s.setupMu.Unlock()

	count, err := s.db.CountUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to verify installation state")
		return
	}
	if count > 0 {
		writeError(w, http.StatusBadRequest, "Dango is already set up and configured")
		return
	}

	var req setupRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	req.Username = strings.ToLower(strings.TrimSpace(req.Username))
	if !validUsernameRegex.MatchString(req.Username) {
		writeError(w, http.StatusBadRequest, "Username must be between 3 and 32 characters, lowercase alphanumeric, underscore or hyphen only")
		return
	}

	if len(req.Password) < 8 || len([]byte(req.Password)) > auth.MaxPasswordBytes {
		writeError(w, http.StatusBadRequest, "Password must be between 8 and 72 bytes")
		return
	}

	pwHash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to hash password")
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = req.Username
	}
	if len(displayName) > 64 {
		displayName = displayName[:64]
	}

	user := &model.User{
		ID:           uuid.NewString(),
		Username:     req.Username,
		DisplayName:  displayName,
		PasswordHash: pwHash,
		Role:         "admin",
		Enabled:      true,
	}

	if err := s.db.CreateUser(r.Context(), user); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create administrator account")
		return
	}

	// Create default sync settings for admin
	_ = s.db.UpsertSyncSettings(r.Context(), &model.SyncSettings{
		UserID:              user.ID,
		AutoComplete:        true,
		AutoRewatch:         true,
		AutoResumeAbandoned: true,
		AllowRollback:       false,
		MirrorSeriesInAnime: false,
		CachePostersOnDisk:  true,
		UpdatedAt:           time.Now().UTC(),
	})

	// Create initial session with hashed digest
	sessionToken := auth.GenerateToken()
	expiresAt := time.Now().UTC().Add(30 * 24 * time.Hour)
	sess := &model.UserSession{
		TokenHash: auth.HashToken(sessionToken),
		UserID:    user.ID,
		ExpiresAt: expiresAt,
	}
	_ = s.db.CreateSession(r.Context(), sess)
	auth.SetSessionCookie(w, r, sessionToken, expiresAt)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "First boot setup completed successfully",
		"user":    user,
	})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	if !s.authLimiter.Allow(clientIP) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "Too many login attempts. Please try again later.")
		return
	}

	var req loginRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	req.Username = strings.ToLower(strings.TrimSpace(req.Username))
	if len([]byte(req.Password)) > auth.MaxPasswordBytes {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	u, err := s.db.GetUserByUsername(r.Context(), req.Username)
	if err != nil || u == nil {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	if !auth.CheckPassword(u.PasswordHash, req.Password) {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	if !u.Enabled {
		writeError(w, http.StatusForbidden, "This account is disabled")
		return
	}

	sessionToken := auth.GenerateToken()
	expiresAt := time.Now().UTC().Add(30 * 24 * time.Hour)
	sess := &model.UserSession{
		TokenHash: auth.HashToken(sessionToken),
		UserID:    u.ID,
		ExpiresAt: expiresAt,
	}
	if err := s.db.CreateSession(r.Context(), sess); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create session")
		return
	}

	auth.SetSessionCookie(w, r, sessionToken, expiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Authenticated successfully",
		"user":    u,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(auth.SessionCookieName); err == nil && cookie.Value != "" {
		_ = s.db.DeleteSession(r.Context(), auth.HashToken(cookie.Value))
	}
	auth.ClearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"message": "Logged out successfully",
	})
}

const (
	userThemeSettingPrefix = "user_theme_"
	userLangSettingPrefix  = "user_lang_"
)

var validUIThemes = map[string]bool{
	"dango-sakura":    true,
	"dango-dark":      true,
	"dango-mitarashi": true,
	"dango-daikazoku": true,
	"dango-modern":    true,
	"default":         true,
}

var validUILanguages = map[string]bool{
	"en": true,
	"es": true,
	"ca": true,
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	theme, _ := s.db.GetSetting(r.Context(), userThemeSettingPrefix+u.ID)
	if !validUIThemes[theme] {
		theme = ""
	}
	lang, _ := s.db.GetSetting(r.Context(), userLangSettingPrefix+u.ID)
	if !validUILanguages[lang] {
		lang = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"current_user": u,
		"theme":        theme,
		"language":     lang,
	})
}

func (s *Server) handleUserPreferences(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !(s.cfg != nil && s.cfg.DevMode) && AuthKindFromContext(r.Context()) == authKindAPIToken {
		writeError(w, http.StatusForbidden, "API tokens cannot modify account preferences")
		return
	}
	var req struct {
		Theme    *string `json:"theme"`
		Language *string `json:"language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	resp := map[string]string{"status": "ok"}
	if req.Theme != nil {
		theme := strings.TrimSpace(*req.Theme)
		if !validUIThemes[theme] {
			writeError(w, http.StatusBadRequest, "Unsupported theme")
			return
		}
		if err := s.db.SetSetting(r.Context(), userThemeSettingPrefix+u.ID, theme); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to save theme preference")
			return
		}
		resp["theme"] = theme
	}
	if req.Language != nil {
		lang := strings.ToLower(strings.TrimSpace(*req.Language))
		if !validUILanguages[lang] {
			writeError(w, http.StatusBadRequest, "Unsupported language")
			return
		}
		if err := s.db.SetSetting(r.Context(), userLangSettingPrefix+u.ID, lang); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to save language preference")
			return
		}
		resp["language"] = lang
	}
	writeJSON(w, http.StatusOK, resp)
}

// ============================================================================
// User & Admin Profile Management
// ============================================================================

func (s *Server) handleUsersList(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	users, err := s.db.GetAllUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load users")
		return
	}

	resp := make([]map[string]any, 0, len(users))
	for _, user := range users {
		if !user.Enabled && u.Role != "admin" {
			continue
		}
		trackers := []string{}
		if trks, err := s.db.GetTrackersByUserID(r.Context(), user.ID); err == nil {
			for _, t := range trks {
				if t.IsEnabled {
					trackers = append(trackers, t.Tracker)
				}
			}
		}

		resp = append(resp, map[string]any{
			"id":           user.ID,
			"username":     user.Username,
			"display_name": user.DisplayName,
			"role":         user.Role,
			"plex_user":    user.PlexUser,
			"trackers":     trackers,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminUsersList(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	users, err := s.db.GetAllUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load users")
		return
	}

	resp := make([]map[string]any, 0, len(users))
	for _, user := range users {
		var hasPlexAuth bool
		sources := []string{}
		if conns, err := s.db.GetConnectionsByUserID(r.Context(), user.ID); err == nil {
			for _, c := range conns {
				if c.IsActive {
					sources = append(sources, c.ServerType)
					hasPlexAuth = hasPlexAuth || c.ServerType == "plex"
				}
			}
		}

		var aniConn, malConn, traktConn, simklConn bool
		var aniUser, malUser string
		if trks, err := s.db.GetTrackersByUserID(r.Context(), user.ID); err == nil {
			for _, t := range trks {
				expired := t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt)
				needsReauth := strings.TrimSpace(t.AuthError) != "" || (expired && strings.TrimSpace(t.RefreshToken) == "")
				if t.IsEnabled && !needsReauth {
					switch t.Tracker {
					case "anilist":
						aniConn = true
						aniUser = t.TrackerUsername
					case "myanimelist", "mal":
						malConn = true
						malUser = t.TrackerUsername
					case "trakt":
						traktConn = true
					case "simkl":
						simklConn = true
					}
				}
			}
		}

		plexUser := user.PlexUser

		resp = append(resp, map[string]any{
			"id":                user.ID,
			"username":          user.Username,
			"display_name":      user.DisplayName,
			"role":              user.Role,
			"plex_user":         plexUser,
			"enabled":           user.Enabled,
			"has_plex_auth":     hasPlexAuth,
			"sources":           sources,
			"anilist_connected": aniConn,
			"anilist_username":  aniUser,
			"mal_connected":     malConn,
			"mal_username":      malUser,
			"trakt_connected":   traktConn,
			"simkl_connected":   simklConn,
			"trackers": map[string]bool{
				"anilist": aniConn,
				"mal":     malConn,
				"trakt":   traktConn,
				"simkl":   simklConn,
			},
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

type adminUserCreateReq struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	PlexUser    string `json:"plex_user"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

func (s *Server) handleAdminUserCreate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	var req adminUserCreateReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if name := strings.TrimSpace(req.PlexUser); name != "" {
		writeError(w, 400, "Link the Plex source separately from the local profile")
		return
	}

	username := strings.ToLower(strings.TrimSpace(req.Username))
	if !validUsernameRegex.MatchString(username) {
		writeError(w, http.StatusBadRequest, "Username must be between 3 and 32 characters, lowercase alphanumeric, underscore or hyphen only")
		return
	}
	if req.Password != "" {
		writeError(w, http.StatusBadRequest, "Initial passwords are generated securely; omit the password field")
		return
	}

	existing, _ := s.db.GetUserByUsername(r.Context(), username)
	if existing != nil {
		writeError(w, http.StatusBadRequest, "Username is already registered")
		return
	}

	temporaryPassword := auth.GenerateToken()
	pwHash, err := auth.HashPassword(temporaryPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate an initial password")
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = username
	}

	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role != "admin" {
		role = "member"
	}

	newUser := &model.User{
		ID:                 uuid.NewString(),
		Username:           username,
		DisplayName:        displayName,
		PasswordHash:       pwHash,
		Role:               role,
		Enabled:            true,
		MustChangePassword: true,
	}

	if err := s.db.CreateUser(r.Context(), newUser); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create user account")
		return
	}

	_ = s.db.UpsertSyncSettings(r.Context(), &model.SyncSettings{
		UserID:              newUser.ID,
		AutoComplete:        true,
		AutoRewatch:         true,
		AutoResumeAbandoned: true,
		AllowRollback:       false,
		MirrorSeriesInAnime: false,
		CachePostersOnDisk:  true,
		UpdatedAt:           time.Now().UTC(),
	})

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"message":            "User profile created successfully",
		"user":               newUser,
		"temporary_password": temporaryPassword,
	})
}

type adminUserUpdateReq struct {
	Username    string `json:"username"`
	PlexUser    string `json:"plex_user"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleAdminUserUpdate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	origUsername := r.PathValue("username")
	targetUser, err := s.db.GetUserByUsername(r.Context(), origUsername)
	if err != nil || targetUser == nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}

	var req adminUserUpdateReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if name := strings.TrimSpace(req.PlexUser); name != "" && name != targetUser.PlexUser {
		writeError(w, 400, "Link the Plex source separately from the local profile")
		return
	}

	if req.Username != "" {
		newUsername := strings.ToLower(strings.TrimSpace(req.Username))
		if !validUsernameRegex.MatchString(newUsername) {
			writeError(w, http.StatusBadRequest, "Invalid username format")
			return
		}
		if newUsername != targetUser.Username {
			if existing, _ := s.db.GetUserByUsername(r.Context(), newUsername); existing != nil {
				writeError(w, http.StatusBadRequest, "Username is already taken")
				return
			}
			targetUser.Username = newUsername
		}
	}

	if req.DisplayName != "" {
		targetUser.DisplayName = strings.TrimSpace(req.DisplayName)
	}

	if err := s.db.UpdateUser(r.Context(), targetUser); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update user")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "User updated successfully",
		"user":    targetUser,
	})
}

type toggleStatusReq struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) handleAdminUserToggleStatus(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	targetUsername := r.PathValue("username")
	if targetUsername == u.Username {
		writeError(w, http.StatusBadRequest, "Cannot toggle own administrator status")
		return
	}

	var req toggleStatusReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if err := s.db.UpdateUserStatus(r.Context(), targetUsername, req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update user status")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"enabled": req.Enabled,
	})
}

func (s *Server) handleAdminUserResetPassword(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	targetUsername := r.PathValue("username")
	targetUser, err := s.db.GetUserByUsername(r.Context(), targetUsername)
	if err != nil || targetUser == nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}
	temporaryPassword := auth.GenerateToken()
	pwHash, err := auth.HashPassword(temporaryPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate a temporary password")
		return
	}

	if err := s.db.UpdateUserPasswordAndRevokeSessions(r.Context(), targetUsername, pwHash, true, "", true); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to reset password")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"message":            "Password reset; the user must choose a new password when signing in",
		"temporary_password": temporaryPassword,
	})
}

func (s *Server) handleAdminUserDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	targetUsername := r.PathValue("username")
	if targetUsername == u.Username {
		writeError(w, http.StatusBadRequest, "Cannot delete your own administrator account")
		return
	}

	if err := s.db.DeleteUser(r.Context(), targetUsername); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to delete user")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "User profile deleted",
	})
}

type userProfileReq struct {
	Username    string `json:"username"`
	PlexUser    string `json:"plex_user"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleUserProfile(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req userProfileReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if name := strings.TrimSpace(req.PlexUser); name != "" && name != u.PlexUser {
		writeError(w, 400, "Link the Plex source separately from the local profile")
		return
	}

	if req.Username != "" {
		newUsername := strings.ToLower(strings.TrimSpace(req.Username))
		if !validUsernameRegex.MatchString(newUsername) {
			writeError(w, http.StatusBadRequest, "Invalid username format")
			return
		}
		if newUsername != u.Username {
			if existing, _ := s.db.GetUserByUsername(r.Context(), newUsername); existing != nil {
				writeError(w, http.StatusBadRequest, "Username is already taken")
				return
			}
			u.Username = newUsername
		}
	}

	if req.DisplayName != "" {
		u.DisplayName = strings.TrimSpace(req.DisplayName)
	}

	if err := s.db.UpdateUser(r.Context(), u); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update profile")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Profile updated successfully",
		"user":    u,
	})
}

type userPasswordReq struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

func (s *Server) handleUserPassword(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req userPasswordReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if u.PasswordHash != "" {
		if !u.MustChangePassword || req.OldPassword != "" {
			if !auth.CheckPassword(u.PasswordHash, req.OldPassword) {
				writeError(w, http.StatusBadRequest, "Current password does not match")
				return
			}
		}
	}

	if len(req.NewPassword) < 8 || len([]byte(req.NewPassword)) > auth.MaxPasswordBytes {
		writeError(w, http.StatusBadRequest, "New password must be between 8 and 72 bytes")
		return
	}

	pwHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to hash new password")
		return
	}

	if err := s.db.UpdateUserPasswordAndRevokeSessions(r.Context(), u.Username, pwHash, false, currentSessionTokenHash(r), u.MustChangePassword); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to save new password")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Password updated successfully",
	})
}

func currentSessionTokenHash(r *http.Request) string {
	token := ""
	if cookie, err := r.Cookie(auth.SessionCookieName); err == nil {
		token = cookie.Value
	}
	if token == "" {
		if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			token = strings.TrimPrefix(authHeader, "Bearer ")
		} else if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
			token = apiKey
		} else if queryToken := r.URL.Query().Get("token"); queryToken != "" {
			token = queryToken
		} else if queryKey := r.URL.Query().Get("api_key"); queryKey != "" {
			token = queryKey
		}
	}
	if token == "" {
		return ""
	}
	return auth.HashToken(token)
}
