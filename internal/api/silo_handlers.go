package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	silomod "github.com/dango-service/dango/internal/providers/libraries/silo"
	siloconn "github.com/dango-service/go-silo"
	"github.com/google/uuid"
)

func (s *Server) siloConnection(ctx context.Context, user string) (*model.MediaConnection, error) {
	conns, err := s.db.GetConnectionsByUserID(ctx, user)
	if err != nil {
		return nil, err
	}
	for i := range conns {
		if conns[i].ServerType == "silo" && conns[i].IsActive {
			return &conns[i], nil
		}
	}
	return nil, nil
}
func (s *Server) siloClient(conn *model.MediaConnection) (*siloconn.Client, error) {
	key, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil {
		return nil, err
	}
	return siloconn.NewClient(conn.ServerURL, key, siloconn.WithProfile(conn.RemoteUserID), siloconn.WithHTTPClient(s.liveHTTPClient()))
}

// Status describes the saved binding even when the source server is offline.
// Testing reachability is a separate read-only operation and never saves drafts.
func (s *Server) handleSiloStatus(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	conn, err := s.siloConnection(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read Silo connection")
		return
	}
	if conn == nil {
		writeJSON(w, 200, map[string]any{"connected": false})
		return
	}
	writeJSON(w, 200, map[string]any{"connected": true, "server_url": conn.ServerURL, "profile_id": conn.RemoteUserID, "profile_name": conn.RemoteUsername})
}

func (s *Server) handleSiloTest(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	conn, err := s.siloConnection(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read Silo connection")
		return
	}
	if conn == nil {
		writeError(w, 400, "Connect Silo first")
		return
	}
	client, err := s.siloClient(conn)
	if err != nil {
		writeError(w, 500, "Could not read Silo credentials")
		return
	}
	if _, err := client.Library.List(r.Context()); err != nil {
		s.writeSiloError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok"})
}
func (s *Server) handleSiloConnect(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	var req struct {
		ServerURL    string `json:"server_url"`
		APIKey       string `json:"api_key"`
		ProfileID    string `json:"profile_id"`
		DiscoverOnly bool   `json:"discover_only"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, 400, "Invalid Silo connection")
		return
	}
	req.ServerURL = strings.TrimRight(strings.TrimSpace(req.ServerURL), "/")
	req.APIKey = strings.TrimSpace(req.APIKey)
	req.ProfileID = strings.TrimSpace(req.ProfileID)
	existing, err := s.siloConnection(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read Silo connection")
		return
	}
	if req.APIKey == "" && existing != nil && existing.ServerURL == req.ServerURL {
		req.APIKey, err = crypto.Decrypt(existing.ServerToken, s.encKey)
		if err != nil {
			writeError(w, 500, "Could not read Silo credentials")
			return
		}
	}
	client, err := siloconn.NewClient(req.ServerURL, req.APIKey, siloconn.WithProfile(req.ProfileID), siloconn.WithHTTPClient(s.liveHTTPClient()))
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	profiles, err := client.Accounts.Profiles(r.Context())
	if err != nil {
		s.writeSiloError(w, err)
		return
	}
	if req.DiscoverOnly {
		writeJSON(w, 200, map[string]any{"status": "select_profile", "profiles": profiles})
		return
	}
	if req.ProfileID == "" && len(profiles) == 1 {
		req.ProfileID = profiles[0].ID
		client, err = siloconn.NewClient(req.ServerURL, req.APIKey, siloconn.WithProfile(req.ProfileID), siloconn.WithHTTPClient(s.liveHTTPClient()))
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	if req.ProfileID == "" {
		writeJSON(w, 200, map[string]any{"status": "select_profile", "profiles": profiles})
		return
	}
	var profile *siloconn.Profile
	for i := range profiles {
		if profiles[i].ID == req.ProfileID {
			profile = &profiles[i]
			break
		}
	}
	if profile == nil {
		writeError(w, 400, "Select an accessible Silo profile")
		return
	}
	libs, err := client.Library.List(r.Context())
	if err != nil {
		s.writeSiloError(w, err)
		return
	}
	cipher, err := crypto.Encrypt(req.APIKey, s.encKey)
	if err != nil {
		writeError(w, 500, "Could not encrypt Silo credentials")
		return
	}
	conn := &model.MediaConnection{ID: uuid.NewString(), UserID: u.ID, WebhookSecret: uuid.NewString(), ServerType: "silo", ServerName: "Silo", ServerURL: req.ServerURL, ServerToken: cipher, RemoteUserID: profile.ID, RemoteUsername: profile.Name, AllowedLibs: "[]", IsActive: true}
	if existing != nil {
		if existing.ServerURL == req.ServerURL && existing.RemoteUserID == profile.ID {
			conn.ID = existing.ID
			conn.WebhookSecret = existing.WebhookSecret
			conn.AllowedLibs = existing.AllowedLibs
		} else {
			// Replace only this user's Silo binding, transactionally, so a reconnect
			// cannot leave the former profile syncing alongside the new one.
			if err := s.replaceMediaBinding(r.Context(), existing, conn); err != nil {
				writeError(w, 500, err.Error())
				return
			}
			writeJSON(w, 200, map[string]any{"status": "connected", "profile": profile, "libraries": libs, "selected_libraries": []string{}})
			return
		}
	}
	if err := s.db.UpsertConnection(r.Context(), conn); err != nil {
		writeError(w, 500, "Could not save Silo connection")
		return
	}
	writeJSON(w, 200, map[string]any{"status": "connected", "profile": profile, "libraries": libs, "selected_libraries": json.RawMessage(conn.AllowedLibs)})
}

func (s *Server) handleSiloLibraries(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	conn, err := s.siloConnection(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read Silo connection")
		return
	}
	if conn == nil {
		writeJSON(w, 200, map[string]any{"connected": false, "libraries": []any{}})
		return
	}
	client, err := s.siloClient(conn)
	if err != nil {
		writeError(w, 500, "Could not read Silo credentials")
		return
	}
	libs, err := client.Library.List(r.Context())
	if err != nil {
		s.writeSiloError(w, err)
		return
	}
	video := make([]siloconn.Library, 0, len(libs))
	available := map[string]bool{}
	for _, l := range libs {
		if silomod.VideoLibrary(l.Type) {
			video = append(video, l)
			available[l.ID] = true
		}
	}
	if r.Method == http.MethodPost {
		var req struct {
			Libraries []string `json:"libraries"`
		}
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "Invalid Silo library selection")
			return
		}
		for _, id := range req.Libraries {
			if !available[id] {
				writeError(w, 400, "Unknown or unsupported Silo library")
				return
			}
		}
		slices.Sort(req.Libraries)
		req.Libraries = slices.Compact(req.Libraries)
		if req.Libraries == nil {
			req.Libraries = []string{}
		}
		encoded, _ := json.Marshal(req.Libraries)
		conn.AllowedLibs = string(encoded)
		if err := s.db.UpsertConnection(r.Context(), conn); err != nil {
			writeError(w, 500, "Could not save Silo library selection")
			return
		}
	}
	writeJSON(w, 200, map[string]any{"connected": true, "server_url": conn.ServerURL, "profile_id": conn.RemoteUserID, "profile_name": conn.RemoteUsername, "libraries": video, "selected_libraries": json.RawMessage(conn.AllowedLibs)})
}
func (s *Server) handleSiloDisconnect(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read connections")
		return
	}
	for _, conn := range conns {
		if conn.ServerType == "silo" {
			if err := s.db.DeleteConnection(r.Context(), conn.ID, u.ID); err != nil {
				writeError(w, 500, "Could not remove Silo connection")
				return
			}
		}
	}
	writeJSON(w, 200, map[string]any{"status": "disconnected"})
}
