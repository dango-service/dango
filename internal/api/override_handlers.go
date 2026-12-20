package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

const overrideRangeLimit = mappings.OverrideRangeLimit

type overrideTargetPayload struct {
	TargetProvider string                `json:"target_provider"`
	TargetID       string                `json:"target_id"`
	Blocks         []model.OverrideBlock `json:"blocks,omitempty"`
}

type overrideCreatePayload struct {
	ID              string                  `json:"id"`
	SourceRef       string                  `json:"source_ref"`
	TargetRef       string                  `json:"target_ref"`
	SrcRange        string                  `json:"src_range"`
	TargetRange     string                  `json:"target_range"`
	SourceProvider  string                  `json:"source_provider"`
	SourceID        string                  `json:"source_id"`
	SourceScope     string                  `json:"source_scope"`
	TargetProvider  string                  `json:"target_provider"`
	TargetID        string                  `json:"target_id"`
	Action          string                  `json:"action"`
	SrcStart        *int                    `json:"src_start"`
	SrcEnd          *int                    `json:"src_end"`
	Blocks          []model.OverrideBlock   `json:"blocks"`
	Targets         []overrideTargetPayload `json:"targets"`
	TargetProviders []string                `json:"target_providers"`
}

func (s *Server) handleOverrideCreate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req overrideCreatePayload
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	rules, err := parseOverrideMultiPayload(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().UTC()
	for _, ov := range rules {
		ov.ID = uuid.NewString()
		ov.UserID = u.ID
		ov.CreatedAt = now
	}
	if len(rules) == 1 {
		if err := s.db.CreateOverride(r.Context(), rules[0]); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to create override")
			return
		}
	} else {
		if err := s.db.UpsertOverridesBatch(r.Context(), u.ID, rules); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to create overrides")
			return
		}
	}
	msg := "Override created successfully"
	if len(rules) > 1 {
		msg = fmt.Sprintf("Created %d override rules successfully", len(rules))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok", "message": msg, "override": rules[0], "overrides": rules,
	})
}

func (s *Server) handleOverrideUpdate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req overrideCreatePayload
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		writeError(w, http.StatusBadRequest, "Override ID is required")
		return
	}
	ov, err := parseOverridePayload(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.db.UpdateOverride(r.Context(), ov, u.ID); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "Override not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update override")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok", "message": "Override updated successfully", "override": ov,
	})
}

func (s *Server) handleOverrideDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.All {
		if err := s.db.ClearOverridesForUser(r.Context(), u.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to clear overrides")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "message": "All overrides cleared"})
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		writeError(w, http.StatusBadRequest, "Override ID is required")
		return
	}
	if err := s.db.DeleteOverrideByID(r.Context(), id, u.ID); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "Override not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to delete override")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "message": "Override deleted"})
}

func parseOverrideMultiPayload(req overrideCreatePayload) ([]*model.OverrideRule, error) {
	if len(req.Targets) > 0 {
		rules := make([]*model.OverrideRule, 0, len(req.Targets))
		for _, tgt := range req.Targets {
			sub := req
			sub.Targets = nil
			sub.TargetProviders = nil
			sub.TargetProvider = tgt.TargetProvider
			sub.TargetID = tgt.TargetID
			if len(tgt.Blocks) > 0 {
				sub.Blocks = tgt.Blocks
			}
			ov, err := parseOverridePayload(sub)
			if err != nil {
				return nil, err
			}
			rules = append(rules, ov)
		}
		return rules, nil
	}
	if len(req.TargetProviders) > 0 {
		rules := make([]*model.OverrideRule, 0, len(req.TargetProviders))
		for _, provider := range req.TargetProviders {
			sub := req
			sub.TargetProviders = nil
			sub.TargetProvider = provider
			ov, err := parseOverridePayload(sub)
			if err != nil {
				return nil, err
			}
			rules = append(rules, ov)
		}
		return rules, nil
	}
	ov, err := parseOverridePayload(req)
	if err != nil {
		return nil, err
	}
	return []*model.OverrideRule{ov}, nil
}

func parseOverridePayload(req overrideCreatePayload) (*model.OverrideRule, error) {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "map"
	}
	if action == "ignore" {
		action = "skip"
	}
	if action != "map" && action != "skip" {
		return nil, errors.New("Action must be map or skip")
	}

	ov := &model.OverrideRule{
		ID: strings.TrimSpace(req.ID), SourceProvider: req.SourceProvider,
		SourceID: req.SourceID, SourceScope: strings.TrimSpace(req.SourceScope),
		TargetProvider: req.TargetProvider, TargetID: req.TargetID,
		Action: action, SrcStart: 1, SrcEnd: overrideRangeLimit,
	}
	if ref := strings.TrimSpace(req.SourceRef); ref != "" {
		parts := strings.SplitN(ref, ":", 3)
		if len(parts) == 1 {
			ov.SourceProvider, ov.SourceID = "title", parts[0]
		} else {
			ov.SourceProvider, ov.SourceID = parts[0], parts[1]
			if len(parts) == 3 {
				ov.SourceScope = strings.TrimSpace(parts[2])
			}
		}
	}
	if ref := strings.TrimSpace(req.TargetRef); ref != "" {
		if provider, id, ok := strings.Cut(ref, ":"); ok {
			ov.TargetProvider, ov.TargetID = provider, id
		} else {
			ov.TargetProvider, ov.TargetID = "anilist", ref
		}
	}
	ov.SourceProvider = strings.ToLower(strings.TrimSpace(ov.SourceProvider))
	ov.TargetProvider = strings.ToLower(strings.TrimSpace(ov.TargetProvider))
	ov.SourceID = strings.TrimSpace(ov.SourceID)
	ov.TargetID = strings.TrimSpace(ov.TargetID)
	if ov.SourceProvider == "" || ov.SourceID == "" {
		return nil, errors.New("Source reference is required")
	}
	if ov.TargetProvider == "" {
		if ov.Action == "skip" {
			ov.TargetProvider = "*"
		} else {
			return nil, errors.New("Target tracker is required")
		}
	}
	if len(ov.ID) > 128 || len(ov.SourceID) > 2048 || len(ov.TargetID) > 512 {
		return nil, errors.New("Override reference is too long")
	}
	switch ov.SourceProvider {
	case "title", "plex", "jellyfin", "silo", "tvdb", "tvdb_show", "tmdb", "tmdb_show", "imdb", "anilist", "mal", "myanimelist", "anidb", "trakt", "simkl":
	default:
		return nil, errors.New("Unsupported source provider")
	}
	switch ov.TargetProvider {
	case "myanimelist":
		ov.TargetProvider = "mal"
	case "anilist", "mal", "trakt", "simkl":
	case "*":
		if ov.Action != "skip" && len(req.Blocks) == 0 {
			return nil, errors.New("Wildcard target tracker (*) is only supported for skip rules")
		}
	default:
		return nil, errors.New("Unsupported target provider")
	}
	if err := validateOverrideScope(ov.SourceScope); err != nil {
		return nil, err
	}

	identityOnly := false
	var scope struct {
		IdentityOnly bool `json:"identity_only"`
	}
	if json.Unmarshal([]byte(ov.SourceScope), &scope) == nil {
		identityOnly = scope.IdentityOnly
	}

	if len(req.Blocks) > 0 {
		blocks, minStart, maxEnd, allSkip, err := validateOverrideBlocks(req.Blocks, ov.TargetID, ov.Action, identityOnly)
		if err != nil {
			return nil, err
		}
		ov.Blocks = blocks
		ov.SrcStart = minStart
		ov.SrcEnd = maxEnd
		if allSkip {
			ov.Action = "skip"
			ov.TargetRange = "skip"
		} else {
			ov.Action = "map"
			if blocks[0].TargetExpr != "" {
				ov.TargetRange = blocks[0].TargetExpr
			} else {
				ov.TargetRange = "skip"
			}
			if ov.TargetProvider == "*" {
				return nil, errors.New("Mapping rules require a specific target tracker")
			}
		}
		return ov, nil
	}

	if req.SrcStart != nil {
		ov.SrcStart = *req.SrcStart
	}
	if req.SrcEnd != nil {
		ov.SrcEnd = *req.SrcEnd
	}
	srcExpr := strings.TrimSpace(req.SrcRange)
	if srcExpr == "" {
		srcExpr = mappings.FormatCanonicalRange(ov.SrcStart, ov.SrcEnd)
	}
	targetExpr := strings.TrimSpace(req.TargetRange)
	if targetExpr == "" && ov.Action == "map" {
		targetExpr = "1-"
	}

	if ov.Action == "map" && ov.TargetID == "" {
		return nil, errors.New("Source and target references are required")
	}
	if !identityOnly {
		if _, err := mappings.CompileEpisodeBlock(ov.Action, srcExpr, targetExpr); err != nil {
			return nil, err
		}
	} else {
		if _, _, err := mappings.ParseSourceSegments(srcExpr); err != nil {
			return nil, fmt.Errorf("Invalid source range: %w", err)
		}
		if _, err := mappings.CompileEpisodeBlock("map", "1-", targetExpr); err != nil {
			return nil, err
		}
	}

	minStart, maxEnd, err := mappings.SourceExprBounds(srcExpr)
	if err != nil || minStart < 1 || maxEnd < minStart || maxEnd > overrideRangeLimit {
		return nil, errors.New("Source range must contain positive numbers in ascending order")
	}
	ov.SrcStart, ov.SrcEnd = minStart, maxEnd
	if ov.Action == "skip" {
		ov.TargetRange = "skip"
		ov.Blocks = []model.OverrideBlock{{SrcExpr: srcExpr, Action: "skip"}}
	} else {
		ov.TargetRange = normalizeSimpleTargetExpr(targetExpr)
		if strings.Contains(srcExpr, ",") || strings.Contains(ov.TargetRange, ",") || strings.Contains(ov.TargetRange, "|") {
			ov.Blocks = []model.OverrideBlock{{SrcExpr: srcExpr, Action: "map", TargetExpr: ov.TargetRange}}
		}
	}
	return ov, nil
}

func validateOverrideBlocks(raw []model.OverrideBlock, defaultTargetID, defaultAction string, identityOnly bool) ([]model.OverrideBlock, int, int, bool, error) {
	if len(raw) == 0 {
		return nil, 0, 0, false, errors.New("At least one override block is required")
	}
	if len(raw) > 256 {
		return nil, 0, 0, false, errors.New("Too many blocks in a single override rule")
	}
	blocks := make([]model.OverrideBlock, 0, len(raw))
	minStart := overrideRangeLimit
	maxEnd := 0
	allSkip := true
	for i, blk := range raw {
		act := strings.ToLower(strings.TrimSpace(blk.Action))
		if act == "" {
			act = defaultAction
		}
		if act == "ignore" {
			act = "skip"
		}
		if act != "map" && act != "skip" {
			return nil, 0, 0, false, fmt.Errorf("Block %d: action must be map or skip", i+1)
		}
		if blk.TargetSeason != nil && (*blk.TargetSeason < 0 || *blk.TargetSeason > overrideRangeLimit) {
			return nil, 0, 0, false, fmt.Errorf("Block %d: target_season must be a non-negative integer", i+1)
		}
		srcExpr := strings.TrimSpace(blk.SrcExpr)
		targetExpr := strings.TrimSpace(blk.TargetExpr)
		targetID := strings.TrimSpace(blk.TargetID)
		if !identityOnly {
			if _, err := mappings.CompileEpisodeBlock(act, srcExpr, targetExpr); err != nil {
				return nil, 0, 0, false, fmt.Errorf("Block %d: %w", i+1, err)
			}
		} else if _, _, err := mappings.ParseSourceSegments(srcExpr); err != nil {
			return nil, 0, 0, false, fmt.Errorf("Block %d: %w", i+1, err)
		}
		s, e, err := mappings.SourceExprBounds(srcExpr)
		if err != nil {
			return nil, 0, 0, false, fmt.Errorf("Block %d: %w", i+1, err)
		}
		if s < minStart {
			minStart = s
		}
		if e > maxEnd {
			maxEnd = e
		}
		if act == "skip" {
			blocks = append(blocks, model.OverrideBlock{
				SrcExpr: srcExpr,
				Action:  "skip",
			})
			continue
		}
		allSkip = false
		effectiveTargetID := targetID
		if effectiveTargetID == "" {
			effectiveTargetID = defaultTargetID
		}
		if effectiveTargetID == "" {
			return nil, 0, 0, false, fmt.Errorf("Block %d: target_id is required for mapping blocks", i+1)
		}
		if targetExpr == "" {
			targetExpr = "1-"
		}
		blocks = append(blocks, model.OverrideBlock{
			SrcExpr:      srcExpr,
			Action:       "map",
			TargetID:     targetID,
			TargetSeason: blk.TargetSeason,
			TargetExpr:   targetExpr,
		})
	}
	return blocks, minStart, maxEnd, allSkip, nil
}

func normalizeSimpleTargetExpr(expr string) string {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return "1-"
	}
	if strings.Contains(trimmed, ",") || strings.Contains(trimmed, "|") {
		return trimmed
	}
	parts := strings.Split(trimmed, "-")
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return trimmed
	}
	if len(parts) == 1 {
		return strconv.Itoa(start)
	}
	if strings.TrimSpace(parts[1]) == "" {
		return strconv.Itoa(start) + "-"
	}
	end, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return trimmed
	}
	if start == end {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func validateOverrideScope(value string) error {
	if value == "" {
		return nil
	}
	if len(value) > 16384 {
		return errors.New("Source scope is too long")
	}
	if strings.HasPrefix(strings.ToLower(value), "s") {
		seasonText := value[1:]
		if strings.IndexFunc(seasonText, func(char rune) bool { return char < '0' || char > '9' }) == -1 {
			if season, err := strconv.ParseInt(seasonText, 10, 32); err == nil && season >= 0 {
				return nil
			}
		}
	}
	var scope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &scope); err != nil || scope == nil {
		return errors.New("Source scope must be a JSON object or a season such as s2")
	}
	for _, key := range []string{"source_season", "target_season"} {
		if raw, ok := scope[key]; ok && string(raw) != "null" {
			var season int
			if json.Unmarshal(raw, &season) != nil || season < 0 || season > overrideRangeLimit {
				return errors.New("Season values must be nonnegative integers")
			}
		}
	}
	if raw, ok := scope["media_type"]; ok {
		var mediaType string
		if json.Unmarshal(raw, &mediaType) != nil || len(mediaType) > 64 {
			return errors.New("Media type must be a string")
		}
	}
	if raw, ok := scope["identity_only"]; ok {
		var identityOnly bool
		if string(raw) == "null" || json.Unmarshal(raw, &identityOnly) != nil {
			return errors.New("Catalog match mode must be true or false")
		}
	}
	return nil
}

// ============================================================================
// AniBridge v3 JSON Import & Export + Automatic Cache Endpoints
// ============================================================================

type overrideImportRequest struct {
	Data    json.RawMessage `json:"data"`
	Preview bool            `json:"preview"`
	Replace bool            `json:"replace"`
}

func (s *Server) handleOverridesImport(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req overrideImportRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	rawJSON := req.Data
	if len(rawJSON) == 0 {
		writeError(w, http.StatusBadRequest, "JSON data is required")
		return
	}
	// Accept rawJSON passed either as an object/array or as a JSON-encoded string.
	var asString string
	if json.Unmarshal(rawJSON, &asString) == nil && strings.TrimSpace(asString) != "" {
		rawJSON = json.RawMessage(strings.TrimSpace(asString))
	}

	rules, err := parseOverridesImportDocument(rawJSON, u.ID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	blockCount := 0
	for _, rule := range rules {
		if len(rule.Blocks) > 0 {
			blockCount += len(rule.Blocks)
		} else {
			blockCount++
		}
	}

	if req.Preview {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "preview",
			"rule_count":  len(rules),
			"block_count": blockCount,
			"rules":       rules,
		})
		return
	}

	if req.Replace {
		if err := s.db.ClearOverridesForUser(r.Context(), u.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to replace overrides")
			return
		}
	}
	if err := s.db.UpsertOverridesBatch(r.Context(), u.ID, rules); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to save imported overrides")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"message":     fmt.Sprintf("Imported %d override rules (%d blocks)", len(rules), blockCount),
		"rule_count":  len(rules),
		"block_count": blockCount,
		"overrides":   rules,
	})
}

func (s *Server) handleOverridesExport(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	rules, err := s.db.GetOverrides(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load overrides")
		return
	}
	anibridgeDoc := buildAniBridgeExportDocument(rules)
	writeJSON(w, http.StatusOK, map[string]any{
		"anibridge": anibridgeDoc,
		"rules":     rules,
	})
}

func buildAniBridgeExportDocument(rules []model.OverrideRule) map[string]any {
	doc := make(map[string]any)
	for _, rule := range rules {
		srcKey := formatSourceExportKey(rule)
		srcMap, ok := doc[srcKey].(map[string]any)
		if !ok {
			srcMap = make(map[string]any)
			doc[srcKey] = srcMap
		}
		blocks := rule.Blocks
		if len(blocks) == 0 {
			srcExpr := mappings.FormatCanonicalRange(rule.SrcStart, rule.SrcEnd)
			act := rule.Action
			if act == "" {
				act = "map"
			}
			blocks = []model.OverrideBlock{{
				SrcExpr:    srcExpr,
				Action:     act,
				TargetID:   rule.TargetID,
				TargetExpr: rule.TargetRange,
			}}
		}
		var scope struct {
			TargetSeason *int `json:"target_season"`
		}
		_ = json.Unmarshal([]byte(rule.SourceScope), &scope)

		for _, blk := range blocks {
			if strings.EqualFold(blk.Action, "skip") {
				if rule.TargetProvider == "*" || rule.TargetProvider == "" {
					skipMap, _ := srcMap["skip"].([]string)
					srcMap["skip"] = append(skipMap, blk.SrcExpr)
					continue
				}
				tgtKey := rule.TargetProvider + ":" + strings.TrimSpace(rule.TargetID)
				if rule.TargetID == "" {
					tgtKey = rule.TargetProvider
				}
				epMap, _ := srcMap[tgtKey].(map[string]string)
				if epMap == nil {
					epMap = make(map[string]string)
					srcMap[tgtKey] = epMap
				}
				epMap[blk.SrcExpr] = "skip"
				continue
			}
			tgtID := strings.TrimSpace(blk.TargetID)
			if tgtID == "" {
				tgtID = rule.TargetID
			}
			tgtSeason := blk.TargetSeason
			if tgtSeason == nil {
				tgtSeason = scope.TargetSeason
			}
			tgtKey := rule.TargetProvider + ":" + tgtID
			if tgtSeason != nil && (rule.TargetProvider == "trakt" || rule.TargetProvider == "simkl") {
				tgtKey += fmt.Sprintf(":s%d", *tgtSeason)
			}
			epMap, _ := srcMap[tgtKey].(map[string]string)
			if epMap == nil {
				epMap = make(map[string]string)
				srcMap[tgtKey] = epMap
			}
			expr := blk.TargetExpr
			if expr == "" {
				expr = "1-"
			}
			epMap[blk.SrcExpr] = expr
		}
	}
	return doc
}

func formatSourceExportKey(rule model.OverrideRule) string {
	var scope struct {
		SourceSeason *int   `json:"source_season"`
		MediaType    string `json:"media_type"`
	}
	_ = json.Unmarshal([]byte(rule.SourceScope), &scope)
	prov := rule.SourceProvider
	switch prov {
	case "tvdb":
		if strings.EqualFold(scope.MediaType, "movie") {
			return "tvdb_movie:" + rule.SourceID
		}
		if scope.SourceSeason != nil {
			return fmt.Sprintf("tvdb_show:%s:s%d", rule.SourceID, *scope.SourceSeason)
		}
		return "tvdb:" + rule.SourceID
	case "tmdb":
		if strings.EqualFold(scope.MediaType, "movie") {
			return "tmdb_movie:" + rule.SourceID
		}
		if scope.SourceSeason != nil {
			return fmt.Sprintf("tmdb_show:%s:s%d", rule.SourceID, *scope.SourceSeason)
		}
		return "tmdb:" + rule.SourceID
	case "anidb":
		if scope.SourceSeason != nil && *scope.SourceSeason == 0 {
			return "anidb:" + rule.SourceID + ":S"
		}
		if scope.SourceSeason != nil && *scope.SourceSeason == 1 {
			return "anidb:" + rule.SourceID + ":R"
		}
		return "anidb:" + rule.SourceID
	default:
		base := prov + ":" + rule.SourceID
		if scope.SourceSeason != nil {
			base += fmt.Sprintf(":s%d", *scope.SourceSeason)
		}
		return base
	}
}

func parseOverridesImportDocument(raw json.RawMessage, userID string) ([]*model.OverrideRule, error) {
	// Support Dango rule array or wrapper {rules: [...]} / {overrides: [...]}
	var wrapper struct {
		Rules     []overrideCreatePayload `json:"rules"`
		Overrides []overrideCreatePayload `json:"overrides"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && (len(wrapper.Rules) > 0 || len(wrapper.Overrides) > 0) {
		items := wrapper.Overrides
		if len(items) == 0 {
			items = wrapper.Rules
		}
		var out []*model.OverrideRule
		for _, item := range items {
			parsed, err := parseOverrideMultiPayload(item)
			if err != nil {
				return nil, err
			}
			for _, ov := range parsed {
				ov.UserID = userID
				ov.ID = ""
			}
			out = append(out, parsed...)
		}
		if len(out) == 0 {
			return nil, errors.New("No valid override rules found in JSON")
		}
		return out, nil
	}

	var arr []overrideCreatePayload
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		var out []*model.OverrideRule
		for _, item := range arr {
			parsed, err := parseOverrideMultiPayload(item)
			if err != nil {
				return nil, err
			}
			for _, ov := range parsed {
				ov.UserID = userID
				ov.ID = ""
			}
			out = append(out, parsed...)
		}
		return out, nil
	}

	// AniBridge v3 object map: {"tvdb_show:464419:s0": {"anilist:199448": {"18-20": "1-3"}, "skip": "1-17"}}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) == 0 {
		return nil, errors.New("Expected an AniBridge v3 JSON object or Dango override rule list")
	}

	sourceKeys := make([]string, 0, len(doc))
	for k := range doc {
		if strings.HasPrefix(k, "$") || strings.EqualFold(k, "_meta") {
			continue
		}
		sourceKeys = append(sourceKeys, k)
	}
	sort.Strings(sourceKeys)

	var out []*model.OverrideRule
	for _, srcKey := range sourceKeys {
		var targets map[string]json.RawMessage
		if err := json.Unmarshal(doc[srcKey], &targets); err != nil || len(targets) == 0 {
			return nil, fmt.Errorf("Source %q must map to an object of tracker entries or skip rules", srcKey)
		}
		srcProv, srcID, srcScope, err := parseImportSourceDescriptor(srcKey)
		if err != nil {
			return nil, err
		}

		// Group blocks by target_provider so multiple target IDs on the same tracker
		// (e.g. two AniList OVA IDs mapped from S00) combine cleanly into one multi-block rule.
		type groupKey struct {
			targetProvider string
		}
		groupedBlocks := make(map[groupKey][]model.OverrideBlock)
		groupDefaultTarget := make(map[groupKey]string)
		var groupOrder []groupKey

		addBlock := func(tgtProv, tgtID string, blk model.OverrideBlock) {
			gk := groupKey{targetProvider: tgtProv}
			if _, exists := groupedBlocks[gk]; !exists {
				groupOrder = append(groupOrder, gk)
				groupDefaultTarget[gk] = tgtID
			}
			groupedBlocks[gk] = append(groupedBlocks[gk], blk)
		}

		targetKeys := make([]string, 0, len(targets))
		for k := range targets {
			targetKeys = append(targetKeys, k)
		}
		sort.Strings(targetKeys)

		for _, tgtKey := range targetKeys {
			normKey := strings.ToLower(strings.TrimSpace(tgtKey))
			if normKey == "skip" || normKey == "ignore" {
				skips, err := parseImportSkipEntry(targets[tgtKey])
				if err != nil {
					return nil, fmt.Errorf("%s -> %s: %w", srcKey, tgtKey, err)
				}
				for _, sk := range skips {
					addBlock(sk.tracker, "", model.OverrideBlock{SrcExpr: sk.expr, Action: "skip"})
				}
				continue
			}

			tgtProv, tgtID, tgtSeason, supported := parseImportTargetDescriptor(tgtKey)
			if !supported {
				continue // Ignore non-Dango hub cross-links (e.g. anidb, tvdb, imdb inside a copied AniBridge snippet)
			}
			var epMap map[string]string
			if err := json.Unmarshal(targets[tgtKey], &epMap); err != nil {
				return nil, fmt.Errorf("%s -> %s must be an episode map object {\"src\": \"dst\"}", srcKey, tgtKey)
			}
			if len(epMap) == 0 {
				continue
			}
			epKeys := make([]string, 0, len(epMap))
			for k := range epMap {
				epKeys = append(epKeys, k)
			}
			sort.Strings(epKeys)
			for _, srcExpr := range epKeys {
				dstExpr := strings.TrimSpace(epMap[srcExpr])
				act := "map"
				if strings.EqualFold(dstExpr, "skip") || strings.EqualFold(dstExpr, "ignore") {
					act = "skip"
					dstExpr = ""
				}
				if _, err := mappings.CompileEpisodeBlock(act, srcExpr, dstExpr); err != nil {
					return nil, fmt.Errorf("%s -> %s (%s -> %q): %w", srcKey, tgtKey, srcExpr, epMap[srcExpr], err)
				}
				addBlock(tgtProv, tgtID, model.OverrideBlock{
					SrcExpr:      strings.TrimSpace(srcExpr),
					Action:       act,
					TargetID:     tgtID,
					TargetSeason: tgtSeason,
					TargetExpr:   dstExpr,
				})
			}
		}

		for _, gk := range groupOrder {
			blocks := groupedBlocks[gk]
			if len(blocks) == 0 {
				continue
			}
			defaultTargetID := groupDefaultTarget[gk]
			ov, err := parseOverridePayload(overrideCreatePayload{
				SourceProvider: srcProv,
				SourceID:       srcID,
				SourceScope:    srcScope,
				TargetProvider: gk.targetProvider,
				TargetID:       defaultTargetID,
				Blocks:         blocks,
			})
			if err != nil {
				return nil, fmt.Errorf("%s (%s): %w", srcKey, gk.targetProvider, err)
			}
			ov.UserID = userID
			out = append(out, ov)
		}
	}

	if len(out) == 0 {
		return nil, errors.New("No supported tracker rules (anilist, mal, trakt, simkl, or skip) found in JSON")
	}
	return out, nil
}

type skipSpec struct {
	expr    string
	tracker string
}

func parseImportSkipEntry(raw json.RawMessage) ([]skipSpec, error) {
	var single string
	if json.Unmarshal(raw, &single) == nil && strings.TrimSpace(single) != "" {
		if _, _, err := mappings.ParseSourceSegments(single); err != nil {
			return nil, err
		}
		return []skipSpec{{expr: strings.TrimSpace(single), tracker: "*"}}, nil
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
		out := make([]skipSpec, 0, len(list))
		for _, expr := range list {
			if _, _, err := mappings.ParseSourceSegments(expr); err != nil {
				return nil, err
			}
			out = append(out, skipSpec{expr: strings.TrimSpace(expr), tracker: "*"})
		}
		return out, nil
	}
	var perExpr map[string][]string
	if json.Unmarshal(raw, &perExpr) == nil && len(perExpr) > 0 {
		var out []skipSpec
		keys := make([]string, 0, len(perExpr))
		for k := range perExpr {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, expr := range keys {
			if _, _, err := mappings.ParseSourceSegments(expr); err != nil {
				return nil, err
			}
			trackers := perExpr[expr]
			if len(trackers) == 0 {
				out = append(out, skipSpec{expr: strings.TrimSpace(expr), tracker: "*"})
				continue
			}
			for _, trk := range trackers {
				norm := strings.ToLower(strings.TrimSpace(trk))
				if norm == "myanimelist" {
					norm = "mal"
				}
				switch norm {
				case "anilist", "mal", "trakt", "simkl", "*":
					out = append(out, skipSpec{expr: strings.TrimSpace(expr), tracker: norm})
				default:
					return nil, fmt.Errorf("unsupported tracker %q in skip list", trk)
				}
			}
		}
		return out, nil
	}
	return nil, errors.New(`skip must be a range string ("1-17"), array (["1-17"]), or map ({"1-17": ["anilist","mal"]})`)
}

func parseImportSourceDescriptor(descriptor string) (provider, id, scopeJSON string, err error) {
	parts := strings.Split(strings.TrimSpace(descriptor), ":")
	if len(parts) < 2 {
		return "title", strings.TrimSpace(descriptor), "", nil
	}
	rawProv := strings.ToLower(strings.TrimSpace(parts[0]))
	id = strings.TrimSpace(parts[1])
	if rawProv == "" || id == "" {
		return "", "", "", fmt.Errorf("invalid source descriptor %q", descriptor)
	}
	scope := make(map[string]any)
	switch rawProv {
	case "tvdb_show", "tvdb":
		provider = "tvdb"
	case "tvdb_movie":
		provider = "tvdb"
		scope["media_type"] = "movie"
	case "tmdb_show", "tmdb":
		provider = "tmdb"
	case "tmdb_movie":
		provider = "tmdb"
		scope["media_type"] = "movie"
	case "imdb_movie":
		provider = "imdb"
		scope["media_type"] = "movie"
	case "imdb_show", "imdb":
		provider = "imdb"
	case "myanimelist":
		provider = "mal"
	case "anidb", "anilist", "mal", "trakt", "simkl", "plex", "jellyfin", "silo", "title":
		provider = rawProv
	default:
		return "", "", "", fmt.Errorf("unsupported source provider %q in %q", rawProv, descriptor)
	}

	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		suffix := strings.ToUpper(strings.TrimSpace(parts[2]))
		switch {
		case suffix == "S":
			scope["source_season"] = 0
		case suffix == "R":
			scope["source_season"] = 1
		case strings.HasPrefix(suffix, "S"):
			if s, convErr := strconv.Atoi(suffix[1:]); convErr == nil && s >= 0 {
				scope["source_season"] = s
			} else {
				return "", "", "", fmt.Errorf("invalid season coordinate %q in %q", parts[2], descriptor)
			}
		}
	}
	if len(scope) > 0 {
		rawScope, _ := json.Marshal(scope)
		scopeJSON = string(rawScope)
	}
	return provider, id, scopeJSON, nil
}

func parseImportTargetDescriptor(descriptor string) (provider, id string, season *int, ok bool) {
	parts := strings.Split(strings.TrimSpace(descriptor), ":")
	if len(parts) < 2 {
		return "", "", nil, false
	}
	prov := strings.ToLower(strings.TrimSpace(parts[0]))
	if prov == "myanimelist" {
		prov = "mal"
	}
	switch prov {
	case "anilist", "mal", "trakt", "simkl":
	default:
		return "", "", nil, false
	}
	id = strings.TrimSpace(parts[1])
	if id == "" {
		return "", "", nil, false
	}
	if len(parts) >= 3 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(parts[2])), "s") {
		if s, err := strconv.Atoi(strings.TrimSpace(parts[2])[1:]); err == nil && s >= 0 {
			season = &s
		}
	}
	return prov, id, season, true
}

func (s *Server) handleOverridesCacheGet(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	items, err := s.db.GetAutomaticIdentities(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load automatic identity cache")
		return
	}
	if items == nil {
		items = []model.AutomaticIdentity{}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleOverridesCacheDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	_ = readJSON(r, &req)
	id := strings.TrimSpace(req.ID)
	if id != "" && !req.All {
		if err := s.db.DeleteAutomaticIdentityByID(r.Context(), id, u.ID); errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Cached identity not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to delete cached identity")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "message": "Cached identity removed"})
		return
	}
	cleared, err := s.db.ClearAutomaticIdentities(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to clear automatic identity cache")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "cleared": cleared})
}
