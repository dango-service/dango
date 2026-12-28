package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/go-plex"
)

// handlePlexUsers returns registered Plex profiles and home users.
func (s *Server) handlePlexUsers(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var reqBody struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&reqBody)
	}

	rawToken := reqBody.Token
	serverURL := reqBody.URL
	conns, _ := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	for _, c := range conns {
		if c.ServerType == "plex" {
			if rawToken == "" {
				dec, err := crypto.Decrypt(c.ServerToken, s.encKey)
				if err == nil {
					rawToken = dec
				}
			}
			if serverURL == "" {
				serverURL = c.ServerURL
			}
			break
		}
	}

	resp := make([]map[string]any, 0)
	seen := make(map[string]bool)

	if rawToken != "" {
		client := s.httpClient
		if client == nil {
			client = &http.Client{Timeout: 10 * time.Second}
		}

		// 1. Fetch from Plex Home (Plex.tv API v2)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "https://plex.tv/api/v2/home/users", nil)
		if err == nil {
			req.Header.Set("X-Plex-Token", rawToken)
			req.Header.Set("X-Plex-Client-Identifier", "dango-sync-daemon")
			req.Header.Set("Accept", "application/json")

			httpResp, httpErr := client.Do(req)
			if httpErr == nil && httpResp.StatusCode == http.StatusOK {
				defer httpResp.Body.Close()
				var homeData struct {
					Users []struct {
						ID          int64  `json:"id"`
						UUID        string `json:"uuid"`
						Title       string `json:"title"`
						Username    string `json:"username"`
						Email       string `json:"email"`
						Restricted  bool   `json:"restricted"`
						HasPassword bool   `json:"hasPassword"`
						Admin       bool   `json:"admin"`
					} `json:"users"`
				}
				if err := json.NewDecoder(io.LimitReader(httpResp.Body, 1<<20)).Decode(&homeData); err == nil {
					for _, hu := range homeData.Users {
						userLogin := hu.Username
						userTitle := hu.Title
						if userLogin == "" {
							userLogin = userTitle
						}
						if userTitle == "" {
							userTitle = userLogin
						}
						if userLogin == "" || seen[strings.ToLower(userLogin)] {
							continue
						}
						seen[strings.ToLower(userLogin)] = true
						resp = append(resp, map[string]any{
							"id":           hu.ID,
							"managed":      hu.Restricted && !hu.Admin,
							"username":     userLogin,
							"title":        userTitle,
							"is_owner":     hu.Admin,
							"has_password": hu.HasPassword,
						})
					}
				}
			} else if httpResp != nil {
				_ = httpResp.Body.Close()
			}
		}

		// 2. Fetch account owner from Plex.tv
		userReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "https://plex.tv/api/v2/user", nil)
		if err == nil {
			userReq.Header.Set("X-Plex-Token", rawToken)
			userReq.Header.Set("X-Plex-Client-Identifier", "dango-sync-daemon")
			userReq.Header.Set("Accept", "application/json")
			if uResp, uErr := client.Do(userReq); uErr == nil && uResp.StatusCode == http.StatusOK {
				defer uResp.Body.Close()
				var ownerData struct {
					Username string `json:"username"`
					Title    string `json:"title"`
					Email    string `json:"email"`
				}
				if err := json.NewDecoder(io.LimitReader(uResp.Body, 1<<20)).Decode(&ownerData); err == nil {
					oUser := ownerData.Username
					if oUser == "" {
						oUser = ownerData.Title
					}
					if oUser != "" && !seen[strings.ToLower(oUser)] {
						seen[strings.ToLower(oUser)] = true
						resp = append([]map[string]any{{
							"username":     oUser,
							"title":        oUser,
							"is_owner":     true,
							"has_password": true,
						}}, resp...)
					}
				}
			} else if uResp != nil {
				_ = uResp.Body.Close()
			}
		}

		// 3. Fallback: Only if no profiles found from plex.tv, query {serverURL}/accounts with a short timeout
		if len(resp) == 0 && serverURL != "" {
			probeClient := &http.Client{Timeout: 2 * time.Second}
			accountsReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, fmt.Sprintf("%s/accounts", strings.TrimRight(serverURL, "/")), nil)
			if err == nil {
				accountsReq.Header.Set("X-Plex-Token", rawToken)
				accountsReq.Header.Set("Accept", "application/json")
				if aResp, aErr := probeClient.Do(accountsReq); aErr == nil && aResp.StatusCode == http.StatusOK {
					defer aResp.Body.Close()
					var acctData struct {
						MediaContainer struct {
							Account []struct {
								ID      any    `json:"id"`
								Name    string `json:"name"`
								Default bool   `json:"default"`
							} `json:"Account"`
						} `json:"MediaContainer"`
					}
					bodyBytes, _ := io.ReadAll(io.LimitReader(aResp.Body, 1<<20))
					if err := json.Unmarshal(bodyBytes, &acctData); err == nil && len(acctData.MediaContainer.Account) > 0 {
						for _, acc := range acctData.MediaContainer.Account {
							if acc.Name != "" && !seen[strings.ToLower(acc.Name)] {
								seen[strings.ToLower(acc.Name)] = true
								resp = append(resp, map[string]any{
									"username":     acc.Name,
									"title":        acc.Name,
									"is_owner":     acc.Default,
									"has_password": false,
								})
							}
						}
					} else {
						re := regexp.MustCompile(`name="([^"]+)"`)
						matches := re.FindAllStringSubmatch(string(bodyBytes), -1)
						for _, m := range matches {
							if len(m) > 1 && m[1] != "" && !seen[strings.ToLower(m[1])] {
								seen[strings.ToLower(m[1])] = true
								resp = append(resp, map[string]any{
									"username":     m[1],
									"title":        m[1],
									"is_owner":     false,
									"has_password": false,
								})
							}
						}
					}
				} else if aResp != nil {
					_ = aResp.Body.Close()
				}
			}
		}
	}

	// Fallback to explicitly configured Plex remote username if network discovery returned no users
	// Never inject or fallback to local Dango username u.Username!
	if len(resp) == 0 {
		for _, c := range conns {
			if c.ServerType == "plex" && c.RemoteUsername != "" && c.RemoteUsername != u.Username {
				if !seen[strings.ToLower(c.RemoteUsername)] {
					seen[strings.ToLower(c.RemoteUsername)] = true
					resp = append(resp, map[string]any{
						"username":     c.RemoteUsername,
						"title":        c.RemoteUsername,
						"is_owner":     true,
						"has_password": false,
					})
				}
			}
		}
		if u.PlexUser != "" && u.PlexUser != u.Username && !seen[strings.ToLower(u.PlexUser)] {
			seen[strings.ToLower(u.PlexUser)] = true
			resp = append(resp, map[string]any{
				"username":     u.PlexUser,
				"title":        u.PlexUser,
				"is_owner":     true,
				"has_password": false,
			})
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleProfiles returns aggregated tracker sync states for all user profiles.
func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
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
		writeError(w, http.StatusInternalServerError, "Failed to load profiles")
		return
	}

	resp := make([]map[string]any, 0, len(users))
	for _, user := range users {
		var hasPlexAuth bool
		if conns, err := s.db.GetConnectionsByUserID(r.Context(), user.ID); err == nil {
			for _, c := range conns {
				if c.IsActive && c.ServerType == "plex" {
					hasPlexAuth = true
					break
				}
			}
		}

		var aniConn, malConn, traktConn, simklConn bool
		var aniUser, malUser string
		if trks, err := s.db.GetTrackersByUserID(r.Context(), user.ID); err == nil {
			for _, t := range trks {
				if t.IsEnabled {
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
			"title":             user.DisplayName,
			"display_name":      user.DisplayName,
			"role":              user.Role,
			"is_owner":          user.Role == "admin",
			"plex_user":         plexUser,
			"has_plex_auth":     hasPlexAuth,
			"anilist_connected": aniConn,
			"anilist_username":  aniUser,
			"mal_connected":     malConn,
			"mal_username":      malUser,
			"trakt_connected":   traktConn,
			"simkl_connected":   simklConn,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleUserPlexStatus reports whether the current user account is linked to Plex.
func (s *Server) handleUserPlexStatus(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load connection status")
		return
	}

	var connected bool
	var plexUsername string
	for _, c := range conns {
		if c.IsActive && c.ServerType == "plex" {
			connected = true
			plexUsername = c.RemoteUsername
			break
		}
	}
	if plexUsername == "" {
		plexUsername = u.PlexUser
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"connected":     connected,
		"plex_username": plexUsername,
	})
}

// handleUserPlexClaim processes personal Plex account claim for the authenticated user.
func (s *Server) handleUserPlexClaim(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req struct {
		PinID int64 `json:"pin_id"`
		ID    int64 `json:"id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	pinID := req.PinID
	if pinID <= 0 {
		pinID = req.ID
	}
	if pinID <= 0 {
		writeError(w, http.StatusBadRequest, "Valid pin_id is required")
		return
	}

	r.SetPathValue("id", strconv.FormatInt(pinID, 10))
	s.handlePlexCheckPIN(w, r)
}

// findWorkingConnection probes the device's connections to find the best responsive URL.
// It prioritizes local non-docker connections, then remote direct connections, then docker bridge/relays.
func (s *Server) findWorkingConnection(ctx context.Context, srv plex.ServerDevice, token string) string {
	if len(srv.Connections) == 0 {
		return ""
	}

	client := &http.Client{
		Timeout: 2 * time.Second,
	}

	probe := func(uri string) bool {
		cleanURI := strings.TrimRight(uri, "/")
		if cleanURI == "" {
			return false
		}
		probeURL := cleanURI + "/identity"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return false
		}
		req.Header.Set("X-Plex-Token", token)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			return resp.StatusCode >= 200 && resp.StatusCode < 400
		}
		return false
	}

	// 1. First test local non-relay connections (excluding docker bridge)
	for _, c := range srv.Connections {
		if c.Local && !c.Relay && !isDockerBridge(c.URI) {
			if probe(c.URI) {
				return strings.TrimRight(c.URI, "/")
			}
		}
	}

	// 2. Test remote direct non-relay connections
	for _, c := range srv.Connections {
		if !c.Relay && !c.Local {
			if probe(c.URI) {
				return strings.TrimRight(c.URI, "/")
			}
		}
	}

	// 3. Test remaining direct connections (including docker bridge)
	for _, c := range srv.Connections {
		if !c.Relay {
			if probe(c.URI) {
				return strings.TrimRight(c.URI, "/")
			}
		}
	}

	// 4. Test relay connections
	for _, c := range srv.Connections {
		if c.Relay {
			if probe(c.URI) {
				return strings.TrimRight(c.URI, "/")
			}
		}
	}

	// Fallback to srv.BestConnection()
	return srv.BestConnection()
}

func isDockerBridge(uri string) bool {
	return strings.Contains(uri, "172.17.") || strings.Contains(uri, "172.18.") ||
		strings.Contains(uri, "172-17-") || strings.Contains(uri, "172-18-") ||
		strings.Contains(uri, "172.19.") || strings.Contains(uri, "172-19-")
}

// buildDiscoveredServerOptions processes discovered PMS devices and generates all
// possible connection avenues (direct local LAN IP, localhost, secure direct plex.direct,
// remote IP, and relays), inspired by Tautulli's connection discovery architecture.
func (s *Server) buildDiscoveredServerOptions(ctx context.Context, devices []plex.ServerDevice, token string) []DiscoveredOption {
	type candidate struct {
		name    string
		uri     string
		address string
		port    int
		local   bool
		relay   bool
	}

	seenURI := make(map[string]bool)
	var candidates []candidate

	for _, dev := range devices {
		if !strings.Contains(dev.Provides, "server") {
			continue
		}
		for _, c := range dev.Connections {
			port := c.Port
			if port <= 0 {
				port = 32400
			}

			// 1. Direct HTTP on Address (e.g. http://192.0.2.10:32400 or http://198.51.100.5:32400)
			if c.Address != "" {
				httpURI := fmt.Sprintf("http://%s:%d", c.Address, port)
				if !seenURI[httpURI] {
					seenURI[httpURI] = true
					candidates = append(candidates, candidate{
						name:    dev.Name,
						uri:     httpURI,
						address: c.Address,
						port:    port,
						local:   c.Local,
						relay:   false,
					})
				}

				// If local LAN connection, also offer localhost / 127.0.0.1
				if c.Local && c.Address != "127.0.0.1" && c.Address != "localhost" {
					lhURI := fmt.Sprintf("http://127.0.0.1:%d", port)
					if !seenURI[lhURI] {
						seenURI[lhURI] = true
						candidates = append(candidates, candidate{
							name:    dev.Name,
							uri:     lhURI,
							address: "127.0.0.1",
							port:    port,
							local:   true,
							relay:   false,
						})
					}
				}
			}

			// 2. Direct HTTPS / plex.direct URI from Plex.tv
			if c.URI != "" {
				clean := strings.TrimRight(c.URI, "/")
				if !seenURI[clean] {
					seenURI[clean] = true
					candidates = append(candidates, candidate{
						name:    dev.Name,
						uri:     clean,
						address: c.Address,
						port:    port,
						local:   c.Local,
						relay:   c.Relay,
					})
				}
			}
		}
	}

	if len(candidates) == 0 {
		return []DiscoveredOption{}
	}

	probeClient := s.httpClient
	if probeClient == nil {
		probeClient = &http.Client{Timeout: 1500 * time.Millisecond}
	}

	results := make([]DiscoveredOption, len(candidates))
	var wg sync.WaitGroup
	for i, cand := range candidates {
		wg.Add(1)
		go func(idx int, c candidate) {
			defer wg.Done()
			reachable := false
			probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()

			req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, c.uri+"/identity", nil)
			if err == nil {
				if token != "" {
					req.Header.Set("X-Plex-Token", token)
				}
				req.Header.Set("Accept", "application/json")
				if resp, err := probeClient.Do(req); err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode >= 200 && resp.StatusCode < 400 {
						reachable = true
					}
				}
			}
			results[idx] = DiscoveredOption{
				Name:      c.name,
				URI:       c.uri,
				Address:   c.address,
				Port:      c.port,
				Local:     c.local,
				Relay:     c.relay,
				Reachable: reachable,
			}
		}(i, cand)
	}
	wg.Wait()

	// Sort: reachable first, local first, non-relay first
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Reachable != results[j].Reachable {
			return results[i].Reachable && !results[j].Reachable
		}
		if results[i].Local != results[j].Local {
			return results[i].Local && !results[j].Local
		}
		return !results[i].Relay && results[j].Relay
	})

	return results
}
