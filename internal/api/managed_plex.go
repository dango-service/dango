package api

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// Store only the managed user's credential on the destination profile.
func (s *Server) handleLinkPlexHome(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	if admin == nil || admin.Role != "admin" {
		writeError(w, 403, "Administrator required")
		return
	}
	var input struct {
		ID  int64
		PIN string
	}
	if err := readJSON(r, &input); err != nil || input.ID <= 0 {
		writeError(w, 400, "Select a managed Plex Home user")
		return
	}
	target, err := s.db.GetUserByUsername(r.Context(), r.PathValue("username"))
	if err != nil {
		writeError(w, 500, "Could not read profile")
		return
	}
	if target == nil {
		writeError(w, 404, "Profile not found")
		return
	}
	connections, err := s.db.GetConnectionsByUserID(r.Context(), admin.ID)
	if err != nil {
		writeError(w, 500, "Could not read Plex connection")
		return
	}
	var source *model.MediaConnection
	for i := range connections {
		c := &connections[i]
		if c.ServerType == "plex" && c.IsActive && c.ServerURL != "" {
			source = c
			break
		}
	}
	if source == nil {
		writeError(w, 409, "Connect the Plex Home administrator in Connections first")
		return
	}
	token, err := crypto.Decrypt(source.ServerToken, s.encKey)
	if err != nil || token == "" {
		writeError(w, 409, "Reconnect the administrator's Plex source")
		return
	}
	endpoint := "https://plex.tv/api/home/users/" + strconv.FormatInt(input.ID, 10) + "/switch"
	form := url.Values{}
	if input.PIN != "" {
		form.Set("pin", input.PIN)
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		writeError(w, 500, "Could not initialize Plex request")
		return
	}
	request.Header.Set("X-Plex-Token", token)
	request.Header.Set("X-Plex-Client-Identifier", "dango-sync-daemon")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/xml")
	response, err := s.liveHTTPClient().Do(request)
	if err != nil {
		writeError(w, 502, "Plex Home is unavailable")
		return
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		writeError(w, 409, "Plex declined the profile switch. Check the managed profile and its PIN.")
		return
	}
	var managed struct {
		ID         int64  `xml:"id,attr"`
		Restricted bool   `xml:"restricted,attr"`
		Title      string `xml:"title,attr"`
		Token      string `xml:"authenticationToken,attr"`
	}
	if xml.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&managed) != nil || managed.ID != input.ID || !managed.Restricted || managed.Title == "" || managed.Token == "" || managed.Token == token {
		writeError(w, 409, "Plex did not confirm a managed user credential")
		return
	}
	cipher, err := crypto.Encrypt(managed.Token, s.encKey)
	if err != nil {
		writeError(w, 500, "Could not save managed credential")
		return
	}
	remoteID := strconv.FormatInt(managed.ID, 10)
	result, err := s.db.SQLDB().ExecContext(r.Context(), `INSERT INTO user_connections
        (id,user_id,server_type,server_name,server_url,server_token,remote_user_id,remote_username,webhook_secret,allowed_libs,is_active)
        SELECT ?,?,'plex',?,?,?,?,?,?,'[]',1
        WHERE NOT EXISTS (SELECT 1 FROM user_connections WHERE server_type='plex' AND
          (user_id=? OR (server_url=? AND (remote_user_id=? OR remote_username=? COLLATE NOCASE))))`,
		uuid.NewString(), target.ID, source.ServerName, source.ServerURL, cipher, remoteID, managed.Title, auth.GenerateToken(), target.ID, source.ServerURL, remoteID, managed.Title)
	if err != nil {
		writeError(w, 500, "Could not link managed user")
		return
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		writeError(w, 409, "The profile already has a Plex source or the managed user is already linked")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "linked", "username": managed.Title})
}
