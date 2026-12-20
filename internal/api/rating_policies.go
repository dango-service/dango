package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

func (s *Server) learnLibraryRatingBindings(r *http.Request, user string, entries []*model.LibraryEntry) error {
	for _, e := range entries {
		ids := map[string]string{}
		if e.AniListID != nil && *e.AniListID > 0 {
			ids["anilist"] = "anilist:" + strconv.Itoa(*e.AniListID)
		}
		if e.MALID != nil && *e.MALID > 0 {
			ids["myanimelist"] = "mal:" + strconv.Itoa(*e.MALID)
		}
		if s.mappingsSvc != nil && e.MediaType == "anime" && s.validateLibraryRatingIdentity(e) == nil {
			ani, mal := 0, 0
			if e.AniListID != nil {
				ani = *e.AniListID
			}
			if e.MALID != nil {
				mal = *e.MALID
			}
			mapped := s.mappingsSvc.FindByAniListForType(ani, e.MediaType)
			if mapped == nil {
				mapped = s.mappingsSvc.FindByMALForType(mal, e.MediaType)
			}
			if mapped != nil {
				for _, tracker := range []string{"trakt", "simkl"} {
					if id, _, ok := mapped.FindTarget(tracker, 1); ok && id != "" {
						ids[tracker] = tracker + ":" + id
					}
				}
			}
		}
		for tracker, target := range ids {
			if err := s.db.LearnRatingBinding(r.Context(), user, tracker, e.MediaType, target, e.Title, e.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) handleRatingPolicies(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	if r.Method == http.MethodPut {
		var setting model.RatingPolicySetting
		decoder := json.NewDecoder(io.LimitReader(r.Body, 16384))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&setting); err != nil {
			writeError(w, 400, "Invalid rating policy")
			return
		}
		if setting.Scope == "tracker" {
			mod, ok := s.ProviderRegistry().GetTracker(setting.Key)
			if !ok {
				writeError(w, 400, "Unknown tracker")
				return
			}
			if _, ok := mod.(contracts.RatingPolicyProvider); !ok {
				writeError(w, 400, "Tracker does not implement native-entry rating policies")
				return
			}
		}
		if err := s.db.SaveRatingPolicySetting(r.Context(), u.ID, setting); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"status": "saved"})
		return
	}
	entries := []*model.LibraryEntry{}
	for offset := 0; ; offset += 100 {
		page, total, err := s.db.GetLibraryEntries(r.Context(), database.LibraryFilter{UserID: u.ID, MediaType: "all", Limit: 100, Offset: offset, SortBy: "title_asc"})
		if err != nil {
			writeError(w, 500, "Could not read library for rating policies")
			return
		}
		entries = append(entries, page...)
		if len(page) == 0 || offset+len(page) >= total {
			break
		}
	}
	if err := s.learnLibraryRatingBindings(r, u.ID, entries); err != nil {
		writeError(w, 500, "Could not resolve rating group memberships")
		return
	}
	settings, err := s.db.RatingPolicySettings(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	groups, err := s.db.RatingGroups(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	conflicts, err := s.db.RatingConflicts(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"defaults": database.DefaultRatingPolicy(), "settings": settings, "groups": groups, "conflicts": conflicts, "entries": entries, "trackers": s.ProviderRegistry().TrackerDescriptors()})
}

func (s *Server) handleRatingGroupSave(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	var g model.RatingGroup
	if err := json.NewDecoder(io.LimitReader(r.Body, 128*1024)).Decode(&g); err != nil {
		writeError(w, 400, "Invalid rating group")
		return
	}
	mod, ok := s.ProviderRegistry().GetTracker(g.Tracker)
	if !ok || !mod.Describe().Capabilities.SupportsRatings {
		writeError(w, 400, "Tracker does not support ratings")
		return
	}
	if _, ok := mod.(contracts.RatingPolicyProvider); !ok {
		writeError(w, 400, "Tracker does not implement native-entry rating policies")
		return
	}
	g.Tracker = mod.Describe().ID
	prefix, raw, ok := strings.Cut(g.TargetID, ":")
	if !ok || raw == "" || database.RatingTracker(prefix) != database.RatingTracker(g.Tracker) {
		writeError(w, 400, "Use a native tracker ID, such as trakt:40 or simkl:100")
		return
	}
	g.MediaType = database.RatingKind(g.Tracker, g.MediaType)
	if !mod.Describe().Capabilities.SupportsMediaType(contracts.MediaType(g.MediaType)) && !(g.MediaType == "manga" && mod.Describe().Capabilities.SupportsMediaType(contracts.MediaTypeNovel)) {
		writeError(w, 400, "Tracker does not support this media type")
		return
	}
	if validator, ok := mod.(contracts.TargetIDValidator); ok {
		normalized, err := validator.ValidateTargetID(r.Context(), raw)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		raw = normalized
	}
	g.TargetID = trackerIDPrefix(g.Tracker) + ":" + raw
	if len(g.Members) > 500 {
		writeError(w, 400, "A rating group can contain at most 500 library entries")
		return
	}
	id, err := s.db.SaveRatingGroup(r.Context(), u.ID, g)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"status": "saved", "id": id})
}

func (s *Server) handleRatingGroupAction(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	g, err := s.db.RatingGroup(r.Context(), u.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, 404, "Rating group not found")
		return
	}
	if r.PathValue("action") == "import" {
		if err := s.db.ImportRatingGroup(r.Context(), u.ID, g.ID); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"status": "imported"})
		return
	}
	if r.PathValue("action") != "sync" {
		writeError(w, 404, "Unknown rating action")
		return
	}
	if len(g.Members) == 0 {
		writeError(w, 400, "Choose group members first")
		return
	}
	entry, err := s.db.GetLibraryEntryByID(r.Context(), u.ID, g.Members[0].LibraryID)
	if err != nil || entry == nil {
		writeError(w, 404, "Rating source not found")
		return
	}
	// A deliberate Apply action creates a fresh configuration generation; scans do not.
	if _, err := s.db.SQLDB().ExecContext(r.Context(), `UPDATE rating_groups SET revision=revision+1 WHERE id=? AND user_id=?`, g.ID, u.ID); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	score := 0.0
	if entry.Score != nil {
		score = *entry.Score
	}
	if g.ManualScore != nil {
		score = *g.ManualScore
	}
	queued, diag, err := s.enqueueLibraryRatingWithDiagnostics(r.Context(), u.ID, entry, score, "group-rating:"+g.ID, false, []string{g.Tracker})
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	conflicts, err := s.db.RatingConflicts(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"status": "queued", "queued_trackers": queued, "rating_diagnostics": diag, "rating_conflicts": conflicts})
}

func (s *Server) handleRatingConflict(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	var req struct {
		Score    float64 `json:"score"`
		Accept   bool    `json:"accept"`
		Remember bool    `json:"remember"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&req); err != nil {
		writeError(w, 400, "Invalid rating choice")
		return
	}
	if err := s.db.ResolveRatingConflict(r.Context(), u.ID, r.PathValue("id"), req.Score, req.Accept, req.Remember); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"status": "resolved"})
}

func (s *Server) handleRatingConflicts(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	conflicts, err := s.db.RatingConflicts(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	groups := []model.RatingGroup{}
	seen := map[string]bool{}
	for _, c := range conflicts {
		if seen[c.GroupID] {
			continue
		}
		g, err := s.db.RatingGroup(r.Context(), u.ID, c.GroupID)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		seen[c.GroupID] = true
		groups = append(groups, *g)
	}
	writeJSON(w, 200, map[string]any{"conflicts": conflicts, "groups": groups})
}

func (s *Server) handleLocalRatingPart(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, 401, "Authentication required")
		return
	}
	var req struct {
		Title     string   `json:"title"`
		MediaType string   `json:"media_type"`
		Score     *float64 `json:"score"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&req); err != nil {
		writeError(w, 400, "Invalid local part")
		return
	}
	entry, err := s.db.CreateLocalRatingPart(r.Context(), u.ID, req.Title, req.MediaType, req.Score)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	writeJSON(w, 201, map[string]any{"status": "created", "item": entry})
}
