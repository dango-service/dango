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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/go-plex"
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

// handlePlexWebhook processes incoming Plex webhook multipart requests.
func (s *Server) handlePlexWebhook(w http.ResponseWriter, r *http.Request) {
	secret := r.PathValue("secret")
	if secret == "" {
		writeError(w, http.StatusBadRequest, "Missing webhook secret")
		return
	}

	conn, err := s.db.GetConnectionByWebhookSecret(r.Context(), secret)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error verifying webhook secret")
		return
	}
	if conn == nil {
		writeError(w, http.StatusNotFound, "Unknown or inactive Plex webhook destination")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)

	payload, err := s.plexSvc.ParseWebhook(r)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "Plex webhook body exceeds the 10 MB limit")
			return
		}
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not be parsed: %v", err))
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid Plex webhook payload: %v", err))
		return
	}
	s.Log("INFO", fmt.Sprintf("Plex webhook received: event=%s item=%q series=%q source=S%02dE%02d IDs tvdb=%q tmdb=%q anidb=%q imdb=%q library=%q user=%q",
		payload.Event, payload.Metadata.Title, payload.Metadata.GrandparentTitle, payload.Metadata.ParentIndex,
		payload.Metadata.Index, payload.Metadata.TVDB(), payload.Metadata.TMDB(), payload.Metadata.AniDB(), payload.Metadata.IMDb(), payload.Metadata.LibrarySectionTitle, payload.Account.Title))

	// Parse and enforce the saved library selection before normalization. Empty
	// means the user selected no libraries; malformed config must fail closed.
	libraryAllowed, libraryErr := plexLibraryAllowed(conn.AllowedLibs, payload.Metadata.LibrarySectionID.String(), payload.Metadata.LibrarySectionTitle)
	if libraryErr != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook ignored because the saved library selection is invalid: %v", libraryErr))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Invalid Plex library selection"})
		return
	}
	if !libraryAllowed {
		s.Log("INFO", fmt.Sprintf("Plex webhook ignored: library %q is not selected for syncing", payload.Metadata.LibrarySectionTitle))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Plex library is not selected for syncing"})
		return
	}

	// NormalizeWebhook also checks the selected library when non-empty.
	var allowedLibs []string
	if raw := strings.TrimSpace(conn.AllowedLibs); raw != "" {
		if err := json.Unmarshal([]byte(raw), &allowedLibs); err != nil {
			s.Log("ERROR", fmt.Sprintf("Plex webhook ignored because the saved library selection is invalid: %v", err))
			writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Invalid Plex library selection"})
			return
		}
	}

	linkedUser, userErr := s.db.GetUserByID(r.Context(), conn.UserID)
	if userErr != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not load its linked Dango user %q: %v", conn.UserID, userErr))
		writeError(w, http.StatusInternalServerError, "Unable to verify the Plex connection owner")
		return
	}
	expectedPlexUser := configuredPlexUsername(conn, linkedUser)
	if expectedPlexUser == "" {
		s.Log("WARN", fmt.Sprintf("Plex webhook ignored for Dango user %q: no Plex profile is configured", linkedUser.Username))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Select the Plex profile that belongs to this Dango user"})
		return
	}
	if managedID, err := strconv.Atoi(conn.RemoteUserID); err == nil && managedID > 0 && payload.Account.ID > 0 && payload.Account.ID != managedID {
		writeJSON(w, 200, map[string]string{"status": "ignored", "reason": "Plex account did not match the linked managed user"})
		return
	}
	profileIdentity := plexProfileIdentity{Aliases: []string{expectedPlexUser}}
	if managedID, err := strconv.Atoi(conn.RemoteUserID); err == nil && managedID > 0 {
		profileIdentity.AccountIDs = []int{managedID}
	}
	if !plexUsernameMatches(payload.Account.Title, profileIdentity.Aliases...) && !plexAccountIDMatches(payload.Account.ID, profileIdentity.AccountIDs) {
		if rawToken, decryptErr := crypto.Decrypt(conn.ServerToken, s.encKey); decryptErr == nil && rawToken != "" {
			profileIdentity = s.plexProfileIdentity(r.Context(), rawToken, expectedPlexUser)
		}
	}
	if !plexAccountIDMatches(payload.Account.ID, profileIdentity.AccountIDs) && !plexUsernameMatches(payload.Account.Title, profileIdentity.Aliases...) {
		s.Log("WARN", fmt.Sprintf("Plex webhook ignored: event user %q/account_id=%d did not match configured Plex identity aliases=%q account_ids=%v", payload.Account.Title, payload.Account.ID, profileIdentity.Aliases, profileIdentity.AccountIDs))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Plex account did not match the profile selected for this Dango user"})
		return
	}
	if payload.Event == plex.EventMediaRate {
		s.handlePlexRatingEvent(w, r, conn, payload)
		return
	}
	ev, err := plexconn.NormalizeWebhook(payload, allowedLibs, payload.Account.Title)
	if err != nil {
		if errors.Is(err, plexconn.ErrUserMismatch) || errors.Is(err, plexconn.ErrLibraryIgnored) {
			s.Log("WARN", fmt.Sprintf("Plex webhook ignored: %v (event user=%q, configured Plex profile=%q)", err, payload.Account.Title, expectedPlexUser))
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ignored",
				"reason": err.Error(),
			})
			return
		}
		s.Log("INFO", fmt.Sprintf("Plex webhook event ignored: %s (media=%s)", payload.Event, payload.Metadata.Title))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"event":  payload.Event,
		})
		return
	}
	// Episode GUIDs can identify the episode itself. Anime mappings use show
	// IDs, so never promote episode IDs into a series source identity.
	if strings.EqualFold(payload.Metadata.Type, "episode") {
		ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb = "", "", "", ""
	}

	// A personal rating is handled separately and never becomes playback.
	if payload.Event != plex.EventMediaScrobble {
		s.Log("INFO", fmt.Sprintf("Plex playback notification: event=%s, user=%s, title=%q (no scrobble needed)", payload.Event, payload.Account.Title, payload.Metadata.Title))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"event":  payload.Event,
			"reason": "Event is not a scrobble action",
		})
		return
	}

	// Filter by Excluded Collections, Tags, and Genres configured in user SyncRules
	rules, err := s.db.GetSyncRules(r.Context(), conn.UserID)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not load sync exclusion rules: %v", err))
		writeError(w, http.StatusInternalServerError, "Could not load sync exclusion rules")
		return
	}
	if payload.Metadata.Duration > 0 && payload.Metadata.ViewOffset > 0 && !reachedPlaybackThreshold(payload.Metadata.ViewOffset, payload.Metadata.Duration, playbackThreshold(rules)) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Playback has not reached the configured completion threshold"})
		return
	}
	seriesYear := 0
	if rules != nil {
		collections := payload.Metadata.CollectionNames()
		tags := payload.Metadata.TagNames()
		genres := payload.Metadata.GenreNames()

		// Excluded markers commonly live on the show rather than the played episode.
		// Always merge parent metadata; episode metadata may have unrelated collections.
		needsParentMetadata := syncRulesHaveExclusions(rules)
		parentKey := payload.Metadata.GrandparentRatingKey.String()
		if parentKey == "" {
			parentKey = payload.Metadata.ParentRatingKey.String()
		}
		parentMetadataFound := !needsParentMetadata || strings.EqualFold(payload.Metadata.Type, "movie")
		if needsParentMetadata && parentKey != "" && conn.ServerToken != "" && conn.ServerURL != "" {
			if decToken, decErr := crypto.Decrypt(conn.ServerToken, s.encKey); decErr == nil && decToken != "" {
				plexClient := s.plexSvc.Client(conn.ServerURL, decToken)
				showMeta, _, showErr := plexClient.Library.GetMetadata(r.Context(), parentKey)
				if showErr == nil && showMeta != nil {
					parentMetadataFound = true
					if strings.EqualFold(showMeta.Type, "show") {
						mergePlexExternalIDs(ev, showMeta)
						seriesYear = showMeta.Year
					}
					collections = appendUniqueValues(collections, showMeta.CollectionNames()...)
					tags = appendUniqueValues(tags, showMeta.TagNames()...)
					genres = appendUniqueValues(genres, showMeta.GenreNames()...)
					if !strings.EqualFold(showMeta.Type, "show") {
						seriesKey := showMeta.GrandparentRatingKey.String()
						if seriesKey == "" || seriesKey == parentKey {
							parentMetadataFound = false
						} else if seriesMeta, _, seriesErr := plexClient.Library.GetMetadata(r.Context(), seriesKey); seriesErr == nil && seriesMeta != nil {
							mergePlexExternalIDs(ev, seriesMeta)
							seriesYear = seriesMeta.Year
							collections = appendUniqueValues(collections, seriesMeta.CollectionNames()...)
							tags = appendUniqueValues(tags, seriesMeta.TagNames()...)
							genres = appendUniqueValues(genres, seriesMeta.GenreNames()...)
						} else {
							parentMetadataFound = false
						}
					}
				}
			}
		}
		if needsParentMetadata && !parentMetadataFound {
			s.Log("WARN", fmt.Sprintf("Plex event for %q ignored because exclusion metadata could not be verified", ev.SeriesTitle))
			writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not verify configured exclusion rules"})
			return
		}
		if reason := syncExclusionReason(rules, collections, tags, genres); reason != "" {
			s.Log("INFO", fmt.Sprintf("Plex scrobble dropped: %q (%s)", ev.SeriesTitle, reason))
			isAnime := (ev.MediaType == "anime") || strings.Contains(strings.ToLower(payload.Metadata.LibrarySectionTitle), "anime")
			targetTrackers := s.routedTrackersForConnection(r.Context(), conn, conn.UserID, payload.Metadata.LibrarySectionTitle, payload.Metadata.LibrarySectionID.String(), ev.MediaType, isAnime)
			var obs *model.PlaybackObservation
			if payload.Metadata.LastViewedAt > 0 {
				t := time.Unix(payload.Metadata.LastViewedAt, 0).UTC()
				obs = &model.PlaybackObservation{SourceKey: fmt.Sprintf("plex:%s:%s:%d", conn.ID, ev.RatingKey, t.Unix()), WatchedAt: &t}
			} else {
				obs = &model.PlaybackObservation{SourceKey: fmt.Sprintf("plex:%s:%s", conn.ID, ev.RatingKey)}
			}
			sourceMediaID := ev.RatingKey
			if ev.TVDB != "" {
				sourceMediaID = "tvdb:" + ev.TVDB
			} else if ev.TMDB != "" {
				sourceMediaID = "tmdb:" + ev.TMDB
			} else if ev.IMDb != "" {
				sourceMediaID = "imdb:" + ev.IMDb
			}
			s.recordExcludedTimelineEvents(r.Context(), conn.UserID, targetTrackers, ev.MediaType, sourceMediaID, ev.SeriesTitle, seriesYear, ev.SeasonNumber, ev.EpisodeNumber, sourceVideoFormat(payload.Metadata.Type), reason, obs.SourceKey, obs)
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ignored",
				"reason": "Item excluded: " + reason,
			})
			return
		}
	}
	if strings.EqualFold(payload.Metadata.Type, "episode") && seriesYear == 0 {
		// Episode metadata may carry its air year. Prefer the parent show's
		// premiere year when resolving same-title candidates on trackers.
		seriesKey := payload.Metadata.GrandparentRatingKey.String()
		if seriesKey == "" {
			seriesKey = payload.Metadata.ParentRatingKey.String()
		}
		if seriesKey != "" && conn.ServerToken != "" && conn.ServerURL != "" {
			if decToken, decErr := crypto.Decrypt(conn.ServerToken, s.encKey); decErr == nil && decToken != "" {
				plexClient := s.plexSvc.Client(conn.ServerURL, decToken)
				parentMeta, _, parentErr := plexClient.Library.GetMetadata(r.Context(), seriesKey)
				if parentErr == nil && parentMeta != nil {
					if strings.EqualFold(parentMeta.Type, "show") {
						mergePlexExternalIDs(ev, parentMeta)
						seriesYear = parentMeta.Year
					} else if parentMeta.GrandparentRatingKey.String() != "" && parentMeta.GrandparentRatingKey.String() != seriesKey {
						if seriesMeta, _, seriesErr := plexClient.Library.GetMetadata(r.Context(), parentMeta.GrandparentRatingKey.String()); seriesErr == nil && seriesMeta != nil {
							mergePlexExternalIDs(ev, seriesMeta)
							seriesYear = seriesMeta.Year
						}
					}
				}
			}
		}
	}
	if seriesYear > 0 {
		ev.Year = seriesYear
	}

	// Enqueue tasks into the transactional outbox for all user-enabled trackers routed to this library
	trackers, err := s.db.GetTrackersByUserID(r.Context(), conn.UserID)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not load tracker configuration for %q: %v", linkedUser.Username, err))
		writeError(w, http.StatusInternalServerError, "Could not load tracker configuration")
		return
	}
	if s.isCatalogAnimeSeries(ev.MediaType, ev.SeriesProviderIDs(), ev.SeasonNumber, ev.EpisodeNumber) {
		ev.MediaType = "anime"
	}
	enabledTrackers, missingClientID := s.enabledTrackerNames(trackers, ev.MediaType)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_configured", "message": "No enabled tracker supports this media type with valid credentials", "media_type": ev.MediaType, "missing_client_id": missingClientID})
		return
	}

	isAnime := (ev.MediaType == "anime") || strings.Contains(strings.ToLower(payload.Metadata.LibrarySectionTitle), "anime")
	targetTrackers := s.FilterTrackersForConnection(r.Context(), conn, payload.Metadata.LibrarySectionTitle, payload.Metadata.LibrarySectionID.String(), isAnime, enabledTrackers)

	if len(targetTrackers) == 0 {
		s.Log("WARN", fmt.Sprintf("Plex scrobble dropped: library %q is not routed to any enabled tracker", ev.LibraryTitle))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "Library not routed to any enabled tracker",
		})
		return
	}

	var mapped *mappings.Entry
	mappingSource := ""
	reportedSeason, reportedEpisode := ev.SeasonNumber, ev.EpisodeNumber
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		mapped, ev.SeasonNumber, mappingSource = resolvePlaybackMapping(s.mappingsSvc, ev.MediaType, ev.SeriesProviderIDs(), ev.SeriesTitle, "", ev.SeasonNumber, ev.EpisodeNumber)
	} else if ev.MediaType == "anime" {
		s.Log("WARN", fmt.Sprintf("AniBridge mapping index unavailable for %q; Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q; retaining S%02dE%02d (data dir %q)", ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.SeasonNumber, ev.EpisodeNumber, s.cfg.DataDir))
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
	if strings.EqualFold(ev.MediaType, "anime") && mapped != nil {
		s.Log("INFO", fmt.Sprintf("AniBridge Plex match via %s: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q -> mapped TVDB=%q MAL=%d AniList=%d TMDB=%q S%02dE%02d", mappingSource, ev.SeriesTitle, payload.Metadata.TVDB(), payload.Metadata.TMDB(), payload.Metadata.AniDB(), payload.Metadata.IMDb(), ev.TVDB, mapped.MALID, mapped.AniListID, ev.TMDB, ev.SeasonNumber, ev.EpisodeNumber))
	} else if strings.EqualFold(ev.MediaType, "anime") {
		s.Log("WARN", fmt.Sprintf("AniBridge Plex miss: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q S%02dE%02d", ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.SeasonNumber, ev.EpisodeNumber))
	}
	if ev.SeasonNumber != reportedSeason {
		s.Log("INFO", fmt.Sprintf("Plex season normalized from reported S%02dE%02d to catalog S%02dE%02d for %q (tvdb:%s)",
			reportedSeason, reportedEpisode, ev.SeasonNumber, reportedEpisode, ev.SeriesTitle, ev.TVDB))
	}
	if mapped != nil && strings.TrimSpace(mapped.Title) != "" {
		ev.SeriesTitle = mapped.Title
	}

	queuedCount := 0
	reviewCount := 0
	var queueFailures []string
	skippedTrackers := make([]string, 0, len(missingClientID))
	for _, tracker := range missingClientID {
		skippedTrackers = append(skippedTrackers, tracker+": missing Client ID; enter it in Connections and authorize again")
		s.Log("WARN", fmt.Sprintf("Plex sync skipped %s for %q: enter the Client ID in Connections and authorize again", tracker, ev.SeriesTitle))
	}
	var observation *model.PlaybackObservation
	if payload.Metadata.LastViewedAt > 0 {
		t := time.Unix(payload.Metadata.LastViewedAt, 0).UTC()
		observation, err = s.db.ObserveSourcePlayback(r.Context(), "plex", conn.UserID, conn.ID, ev.RatingKey, "", t, t.Unix(), playbackMatchingWindow(payload.Metadata.Duration))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not record the Plex playback occurrence")
			return
		}
	}
	sourceKey := ""
	if observation != nil {
		sourceKey = observation.SourceKey
	}

	for _, trk := range targetTrackers {
		idempotencyKey := outbox.GenerateObservedIdempotencyKey(conn.UserID, ev.MediaType, ev.RatingKey, ev.SeasonNumber, ev.EpisodeNumber, sourceKey)

		sourceMediaID := firstSeasonCatalogSource("plex:"+ev.RatingKey, ev.MediaType, reportedSeason, ev.SeriesProviderIDs())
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
		targetEp := ev.EpisodeNumber
		specialEpisode := ev.MediaType == "anime" && ev.SeasonNumber == 0
		mappedEpisode := false
		if mapped != nil {
			var targetID string
			var remappedEp int
			var ok bool
			if specialEpisode {
				targetID, remappedEp, ok = mapped.FindTargetEpisode(trk, ev.EpisodeNumber)
			} else {
				targetID, remappedEp, ok = mapped.FindTarget(trk, ev.EpisodeNumber)
			}
			if ok && targetID != "" {
				targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
				targetEp = remappedEp
				mappedEpisode = true
				if ev.MediaType == "anime" && (ev.SeasonNumber != reportedSeason || targetEp != reportedEpisode) {
					s.Log("INFO", fmt.Sprintf("Plex episode mapped: %q source S%02dE%02d -> catalog S%02dE%02d -> tracker=%s id=%s episode=%d",
						ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, targetMediaID, targetEp))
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
				s.Log("ERROR", fmt.Sprintf("Plex episode mapping review failed for %q (%s): %v", ev.SeriesTitle, trk, err))
			} else {
				reviewCount++
				skippedTrackers = append(skippedTrackers, trk+": episode mapping required; sent to review")
				s.Log("WARN", fmt.Sprintf("Plex episode awaits manual mapping: %q reported S%02dE%02d, catalog S%02dE%02d, tracker=%s, source=%s",
					ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, sourceMediaID))
			}
			continue
		}
		if s.cfg.Debug && targetMediaID != "" {
			s.Log("DEBUG", fmt.Sprintf("Plex tracker mapping: %q reported S%02dE%02d -> catalog S%02dE%02d -> %s ID %s E%02d",
				ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, targetMediaID, targetEp))
		}
		if targetMediaID == "" {
			switch trk {
			case "myanimelist", "mal":
				if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "anilist":
				if mapped != nil && mapped.AniListID > 0 {
					targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
				} else if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "trakt":
				if ev.TMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", ev.TMDB)
				} else if mapped != nil && mapped.TMDBID != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", mapped.TMDBID)
				} else if ev.IMDb != "" {
					targetMediaID = fmt.Sprintf("imdb:%s", ev.IMDb)
				} else if ev.TVDB != "" {
					targetMediaID = fmt.Sprintf("tvdb:%s", ev.TVDB)
				}
			case "simkl":
				if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if ev.TMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", ev.TMDB)
				} else if mapped != nil && mapped.TMDBID != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", mapped.TMDBID)
				} else if ev.TVDB != "" {
					targetMediaID = fmt.Sprintf("tvdb:%s", ev.TVDB)
				}
			}
		}

		item := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: idempotencyKey,
			UserID:         conn.UserID,
			Tracker:        trk,
			MediaType:      ev.MediaType,
			VideoFormat:    sourceVideoFormat(payload.Metadata.Type),
			MediaItemID:    sourceMediaID,
			TargetMediaID:  targetMediaID,
			SeriesTitle:    ev.SeriesTitle,
			Year:           ev.Year,
			SeasonNumber:   ev.SeasonNumber,
			EpisodeNumber:  targetEp,
			Status:         "pending",
			MaxRetries:     5,
		}
		if strings.EqualFold(ev.MediaType, "anime") {
			// Dispatchers own the one-time source-to-tracker remap. Keeping the
			// source episode here prevents a special such as TVDB S00E20 being
			// translated twice before it reaches the tracker.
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
			s.Log("ERROR", fmt.Sprintf("Plex outbox enqueue failed for %q (%s): %v", ev.SeriesTitle, trk, err))
		}
	}
	if queuedCount == 0 && len(queueFailures) > 0 {
		writeError(w, http.StatusInternalServerError, "Could not queue any tracker sync: "+strings.Join(queueFailures, "; "))
		return
	}

	if queuedCount == 0 && reviewCount > 0 && len(queueFailures) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "needs_review", "reason": "Episode mapping is missing; tracker updates were held for manual review", "reviews_created": reviewCount, "queue_skips": skippedTrackers})
		return
	}
	if queuedCount == 0 && len(skippedTrackers) > 0 && len(queueFailures) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Special episode has no safe mapping for the selected trackers", "queue_skips": skippedTrackers})
		return
	}
	s.Log("INFO", "WEBHOOK", fmt.Sprintf("Plex scrobble handled: %q reported S%02dE%02d, catalog S%02dE%02d for user %q (%d queued, %d awaiting review; trackers %v)",
		ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, payload.Account.Title, queuedCount, reviewCount, targetTrackers))

	// Save source-level title metadata without optimistically creating/advancing Library
	// entries; Library updates happen once >= 1 tracker confirms the sync.
	libEntry := &model.LibraryEntry{
		UserID:            conn.UserID,
		MediaType:         ev.MediaType,
		SourceVideoFormat: sourceVideoFormat(payload.Metadata.Type),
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

	// Save the show poster so Timeline can reuse it after a restart.
	if conn.ServerURL != "" && conn.ServerToken != "" {
		gpThumb := payload.Metadata.GrandparentThumb
		if gpThumb == "" {
			gpThumb = payload.Metadata.Thumb
		}
		if gpThumb != "" {
			go func(serverURL, token, thumbPath, title, tvdbID, ratingKey string) {
				decToken, err := crypto.Decrypt(token, s.encKey)
				if err != nil || decToken == "" {
					return
				}
				thumbURL, urlErr := plexThumbURL(serverURL, thumbPath, decToken)
				if urlErr != nil {
					s.Log("WARN", fmt.Sprintf("Could not cache Plex poster for %q: %v", title, urlErr))
					return
				}
				req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, thumbURL, nil)
				if reqErr != nil {
					return
				}
				client := s.httpClient
				if client == nil {
					client = http.DefaultClient
				}
				resp, err := client.Do(req)
				if err != nil || resp.StatusCode != http.StatusOK {
					if resp != nil {
						_ = resp.Body.Close()
					}
					return
				}
				defer resp.Body.Close()
				data, contentType, err := readPosterBody(resp)
				if err != nil {
					return
				}
				if tvdbID != "" {
					_ = s.putPosterImage(context.Background(), fmt.Sprintf("tvdb_%s.jpg", tvdbID), contentType, data)
				}
				if ratingKey != "" {
					_ = s.putPosterImage(context.Background(), fmt.Sprintf("plex_%s.jpg", ratingKey), contentType, data)
				}
			}(conn.ServerURL, conn.ServerToken, gpThumb, ev.SeriesTitle, ev.TVDB, payload.Metadata.GrandparentRatingKey.String())
		}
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

func mergePlexExternalIDs(event *plexconn.ScrobbleEvent, metadata *plex.MetadataItem) {
	if event == nil || metadata == nil {
		return
	}
	if strings.EqualFold(event.MediaType, "anime") || strings.EqualFold(event.MediaType, "show") {
		if !strings.EqualFold(metadata.Type, "show") {
			return
		}
	}
	// The fetched ancestor is the show (or, when resolved recursively, the
	// series) metadata. Its IDs must take precedence over GUIDs copied onto an
	// episode, which may identify a single episode rather than the show used by
	// AniBridge and tracker catalogs.
	if metadata.Type == "show" && plexLibraryIsAnime(metadata.LibrarySectionTitle, metadata.GenreNames()) {
		event.MediaType = "anime"
	}
	if ani, mal := plexconn.SeriesAnimeIDs(metadata); ani != "" || mal != "" {
		event.AniList, event.MAL = ani, mal
	}
	if id := metadata.TVDB(); id != "" {
		event.TVDB = id
	}
	if id := metadata.TMDB(); id != "" {
		event.TMDB = id
	}
	if id := metadata.IMDb(); id != "" {
		event.IMDb = id
	}
	if id := metadata.AniDB(); id != "" {
		event.AniDB = id
	}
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
