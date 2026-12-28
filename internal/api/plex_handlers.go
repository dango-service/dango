package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// DiscoveredOption describes a server network connection discovered via plex.tv.
type DiscoveredOption struct {
	Name      string `json:"name"`
	URI       string `json:"uri"`
	Address   string `json:"address"`
	Port      int    `json:"port"`
	Local     bool   `json:"local"`
	Relay     bool   `json:"relay"`
	Reachable bool   `json:"reachable"`
}

// handlePlexCreatePIN initiates the Plex OAuth PIN workflow.
func (s *Server) handlePlexCreatePIN(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	pin, err := s.plexSvc.CreatePIN(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to generate Plex PIN: %v", err))
		return
	}

	expires := int64(pin.ExpiresIn)
	if expires <= 0 {
		expires = 300
	}
	if _, err := s.db.SQLDB().ExecContext(r.Context(), `INSERT INTO plex_connection_pins(user_id,pin_id,expires_at) VALUES(?,?,?)
      ON CONFLICT(user_id) DO UPDATE SET pin_id=excluded.pin_id,expires_at=excluded.expires_at`, u.ID, pin.ID, time.Now().Unix()+expires); err != nil {
		writeError(w, 500, "Could not start Plex authorization")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"pin_id":     pin.ID,
		"code":       pin.Code,
		"auth_url":   pin.AuthURL(),
		"expires_in": pin.ExpiresIn,
	})
}

// handlePlexCheckPIN polls or claims the Plex OAuth PIN.
func (s *Server) handlePlexCheckPIN(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	pinIDStr := r.PathValue("id")
	pinID, err := strconv.ParseInt(pinIDStr, 10, 64)
	if err != nil || pinID <= 0 {
		writeError(w, http.StatusBadRequest, "Invalid PIN ID")
		return
	}

	var issued bool
	if err := s.db.SQLDB().QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM plex_connection_pins WHERE user_id=? AND pin_id=? AND expires_at>?)", u.ID, pinID, time.Now().Unix()).Scan(&issued); err != nil {
		writeError(w, 500, "Could not verify Plex authorization")
		return
	}
	if !issued {
		writeError(w, 409, "Start Plex authorization from this profile")
		return
	}
	pin, err := s.plexSvc.CheckPIN(r.Context(), pinID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to check Plex PIN: %v", err))
		return
	}

	if !pin.IsClaimed() {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "waiting",
			"claimed": false,
			"expired": pin.IsExpired(),
		})
		return
	}

	// PIN has been claimed by the user - encrypt token and discover server details
	encryptedToken, err := crypto.Encrypt(pin.AuthToken, s.encKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to encrypt Plex token")
		return
	}

	// Discover available server devices using multi-connection detection
	devices, err := s.plexSvc.DiscoverServers(r.Context(), pin.AuthToken)
	var serverName, serverURL string
	var serverOptions []DiscoveredOption
	if err == nil && len(devices) > 0 {
		serverOptions = s.buildDiscoveredServerOptions(r.Context(), devices, pin.AuthToken)
		if len(serverOptions) > 0 {
			serverName = serverOptions[0].Name
			serverURL = serverOptions[0].URI
		}
	}

	account := s.plexTokenAccount(r.Context(), pin.AuthToken)
	ownerUser := account.Username
	if ownerUser == "" {
		ownerUser = account.Title
	}
	ownerID := uuid.NewString()
	if account.ID > 0 {
		ownerID = "account:" + strconv.FormatInt(account.ID, 10)
	}

	// Generate secure random webhook secret
	secretBytes := make([]byte, 24)
	if _, err := io.ReadFull(rand.Reader, secretBytes); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate webhook secret")
		return
	}
	webhookSecret := hex.EncodeToString(secretBytes)

	conn := &model.MediaConnection{
		ID:             uuid.NewString(),
		UserID:         u.ID,
		ServerType:     "plex",
		ServerName:     serverName,
		ServerURL:      serverURL,
		ServerToken:    encryptedToken,
		RemoteUserID:   ownerID,
		RemoteUsername: ownerUser,
		WebhookSecret:  webhookSecret,
		AllowedLibs:    "[]",
		IsActive:       true,
	}

	connections, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read existing Plex source")
		return
	}
	var existing *model.MediaConnection
	for i := range connections {
		if connections[i].ServerType == "plex" {
			existing = &connections[i]
			break
		}
	}
	if existing != nil {
		sameAccount := ownerID == existing.RemoteUserID
		if !sameAccount && account.ID > 0 && existing.ServerURL == serverURL && plexUsernameMatches(existing.RemoteUsername, account.Username, account.Title) {
			if oldToken, e := crypto.Decrypt(existing.ServerToken, s.encKey); e == nil {
				sameAccount = s.plexTokenAccount(r.Context(), oldToken).ID == account.ID
			}
		}
		if account.ID == 0 {
			writeError(w, 502, "Plex did not confirm the account identity. Your saved connection is still active.")
			return
		}
		if sameAccount && serverURL == existing.ServerURL {
			conn.ID, conn.WebhookSecret, conn.AllowedLibs = existing.ID, existing.WebhookSecret, existing.AllowedLibs
			// Retain the identity key and checkpoints of a verified legacy binding.
			conn.RemoteUserID = existing.RemoteUserID
			err = s.db.UpsertConnection(r.Context(), conn)
		} else {
			err = s.replaceMediaBinding(r.Context(), existing, conn)
		}
	} else {
		err = s.db.UpsertConnection(r.Context(), conn)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save Plex connection: %v", err))
		return
	}

	if ownerUser != "" && u.PlexUser != ownerUser {
		u.PlexUser = ownerUser
		_ = s.db.UpdateUser(r.Context(), u)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"plex_user":      ownerUser,
		"plex_username":  ownerUser,
		"status":         "claimed",
		"claimed":        true,
		"connection_id":  conn.ID,
		"server_name":    conn.ServerName,
		"server_url":     conn.ServerURL,
		"url":            conn.ServerURL,
		"username":       ownerUser,
		"token":          pin.AuthToken,
		"webhook_secret": conn.WebhookSecret,
		"webhook_url":    fmt.Sprintf("/api/v1/webhooks/plex/%s", conn.WebhookSecret),
		"servers":        serverOptions,
	})
}

// handlePlexServers returns all Plex Media Server connection options discovered via plex.tv.
func (s *Server) handlePlexServers(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var reqBody struct {
		Token string `json:"token"`
	}
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&reqBody)
	}

	rawToken := strings.TrimSpace(reqBody.Token)
	if rawToken == "" {
		conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
		if err == nil {
			for i := range conns {
				if conns[i].ServerType == "plex" {
					dec, decErr := crypto.Decrypt(conns[i].ServerToken, s.encKey)
					if decErr == nil && dec != "" {
						rawToken = dec
						break
					}
				}
			}
		}
	}

	if rawToken == "" {
		writeError(w, http.StatusBadRequest, "Plex token required to discover servers")
		return
	}

	devices, err := s.plexSvc.DiscoverServers(r.Context(), rawToken)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to query plex.tv servers: %v", err))
		return
	}

	results := s.buildDiscoveredServerOptions(r.Context(), devices, rawToken)
	writeJSON(w, http.StatusOK, results)
}

// handlePlexLibraries returns library sections from the user's Plex Media Server.
func (s *Server) handlePlexLibraries(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if r.URL.Query().Get("server_url") != "" {
		writeError(w, http.StatusBadRequest, "Plex server URL must be provided in the authenticated request body")
		return
	}

	var reqBody struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&reqBody)
	}

	var rawToken string
	var serverURL string
	var plexConn *model.MediaConnection

	if reqBody.URL != "" && reqBody.Token != "" {
		serverURL = reqBody.URL
		rawToken = reqBody.Token
	} else {
		conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Database error retrieving connections")
			return
		}

		for i := range conns {
			if conns[i].ServerType == "plex" {
				plexConn = &conns[i]
				break
			}
		}
		if plexConn == nil {
			writeError(w, http.StatusNotFound, "Plex is not connected")
			return
		}

		decrypted, err := crypto.Decrypt(plexConn.ServerToken, s.encKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to decrypt Plex token")
			return
		}
		rawToken = decrypted
		serverURL = plexConn.ServerURL
	}

	if serverURL == "" {
		writeError(w, http.StatusBadRequest, "No Plex server URL configured")
		return
	}

	sections, err := s.plexSvc.GetLibraries(r.Context(), serverURL, rawToken)
	if err != nil {
		// Attempt self-healing connection discovery if current URL is unreachable
		devices, discErr := s.plexSvc.DiscoverServers(r.Context(), rawToken)
		if discErr == nil {
			for _, d := range devices {
				if strings.Contains(d.Provides, "server") {
					altURL := s.findWorkingConnection(r.Context(), d, rawToken)
					if altURL != "" && altURL != serverURL {
						altSections, altErr := s.plexSvc.GetLibraries(r.Context(), altURL, rawToken)
						if altErr == nil {
							sections = altSections
							err = nil
							if plexConn != nil {
								plexConn.ServerURL = altURL
								_ = s.db.UpsertConnection(r.Context(), plexConn)
							}
							break
						}
					}
				}
			}
		}
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to fetch Plex libraries: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"libraries": sections,
	})
}

// handlePlexDisconnect removes the user's Plex connection.
func (s *Server) handlePlexDisconnect(w http.ResponseWriter, r *http.Request) {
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
		if c.ServerType == "plex" {
			_ = s.db.DeleteConnection(r.Context(), c.ID, u.ID)
		}
	}

	// Reset linked PlexUser on user record
	u.PlexUser = ""
	_ = s.db.UpdateUser(r.Context(), u)

	writeJSON(w, http.StatusOK, map[string]string{
		"status": "disconnected",
	})
}

// handlePlexSaveSettings updates Plex connection parameters (URL, Token, Libraries).
func (s *Server) handlePlexSaveSettings(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req struct {
		URL              string    `json:"url"`
		ServerURL        string    `json:"server_url"`
		Token            string    `json:"token"`
		Username         string    `json:"username"`
		HomeUser         string    `json:"home_user"`
		AllowedLibraries *[]string `json:"allowed_libraries"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.URL == "" && req.ServerURL != "" {
		req.URL = req.ServerURL
	}

	conns, _ := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	var existing *model.MediaConnection
	for _, c := range conns {
		if c.ServerType == "plex" {
			existing = &c
			break
		}
	}

	serverToken := ""
	if existing != nil {
		serverToken = existing.ServerToken
	}
	if req.Token != "" {
		enc, err := crypto.Encrypt(req.Token, s.encKey)
		if err == nil {
			serverToken = enc
		}
	}

	libsJSON := "[]"
	if req.AllowedLibraries != nil {
		if b, err := json.Marshal(*req.AllowedLibraries); err == nil {
			libsJSON = string(b)
		}
	} else if existing != nil {
		libsJSON = existing.AllowedLibs
	}

	webhookSecret := ""
	connID := uuid.NewString()
	remoteUserID := u.ID

	if existing != nil {
		connID = existing.ID
		webhookSecret = existing.WebhookSecret
		if existing.RemoteUserID != "" {
			remoteUserID = existing.RemoteUserID
		}
	} else {
		sec := make([]byte, 24)
		_, _ = rand.Read(sec)
		webhookSecret = hex.EncodeToString(sec)
	}

	serverName := "Plex Media Server"
	if existing != nil && existing.ServerName != "" {
		serverName = existing.ServerName
	}

	remoteUser := req.Username
	if remoteUser == "" {
		remoteUser = req.HomeUser
	}
	if remoteUser == "" && existing != nil {
		remoteUser = existing.RemoteUsername
	}
	if remoteUser == "" {
		remoteUser = u.PlexUser
	}

	conn := &model.MediaConnection{
		ID:             connID,
		UserID:         u.ID,
		ServerType:     "plex",
		ServerName:     serverName,
		ServerURL:      req.URL,
		ServerToken:    serverToken,
		RemoteUserID:   remoteUserID,
		RemoteUsername: remoteUser,
		WebhookSecret:  webhookSecret,
		AllowedLibs:    libsJSON,
		IsActive:       true,
	}

	var saveErr error
	if existing != nil && (existing.ServerURL != conn.ServerURL || !strings.EqualFold(existing.RemoteUsername, conn.RemoteUsername)) {
		conn.ID = uuid.NewString()
		conn.RemoteUserID = conn.ID
		conn.WebhookSecret = uuid.NewString()
		webhookSecret = conn.WebhookSecret
		if req.AllowedLibraries == nil {
			conn.AllowedLibs = "[]"
		}
		saveErr = s.replaceMediaBinding(r.Context(), existing, conn)
	} else {
		saveErr = s.db.UpsertConnection(r.Context(), conn)
	}
	if saveErr != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save Plex settings: %v", saveErr))
		return
	}

	if remoteUser != "" && remoteUser != u.PlexUser {
		u.PlexUser = remoteUser
		_ = s.db.UpdateUser(r.Context(), u)
	}

	proto := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		proto = "https"
	}
	baseURL := fmt.Sprintf("%s://%s", proto, r.Host)
	webhookURL := fmt.Sprintf("%s/api/v1/webhooks/plex/%s", baseURL, webhookSecret)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"message":        "Plex settings saved successfully",
		"webhook_url":    webhookURL,
		"webhook_secret": webhookSecret,
	})
}

// handlePlexTest tests connectivity to a specified Plex Media Server instance.
func (s *Server) handlePlexTest(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	if req.URL == "" {
		writeError(w, http.StatusBadRequest, "Server URL is required")
		return
	}

	client := s.httpClient
	if client == nil {
		client = http.DefaultClient
	}

	testURL := strings.TrimRight(req.URL, "/") + "/identity"
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, testURL, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid server URL: %v", err))
		return
	}
	if req.Token != "" {
		httpReq.Header.Set("X-Plex-Token", req.Token)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to reach Plex Media Server at %s: %v", req.URL, err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusUnauthorized {
		writeError(w, resp.StatusCode, fmt.Sprintf("Plex server responded with status HTTP %d", resp.StatusCode))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"url":     req.URL,
		"message": "Plex Media Server reached successfully!",
	})
}
