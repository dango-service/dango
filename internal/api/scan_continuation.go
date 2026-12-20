package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

const (
	defaultScanPageBudget = 200
	maxScanAnchors        = 8
)

type scanAnchor struct {
	Cursor   string   `json:"cursor"`
	Count    int      `json:"count"`
	Keys     []string `json:"keys"`
	RawCount int      `json:"raw_count,omitempty"`
	RawKeys  []string `json:"raw_keys,omitempty"`
}

func (a scanAnchor) hasSignature() bool {
	return (a.Count > 0 && len(a.Keys) > 0) || (a.RawCount > 0 && len(a.RawKeys) > 0)
}

type scanContinuationScope struct {
	DestinationScope   string
	Provider           string
	UserID             string
	ConnectionID       string
	ServerURL          string
	ProfileID          string
	ProfileUser        string
	Mode               string
	AllowedLibs        string
	BaseCheckpointUnix int64
}

type scanContinuationState struct {
	DestinationScope   string       `json:"destination_scope,omitempty"`
	Provider           string       `json:"provider"`
	UserID             string       `json:"user_id"`
	ConnectionID       string       `json:"connection_id"`
	ServerURL          string       `json:"server_url"`
	ProfileID          string       `json:"profile_id"`
	ProfileUser        string       `json:"profile_user"`
	Mode               string       `json:"mode"`
	AllowedLibs        string       `json:"allowed_libs"`
	BaseCheckpointUnix int64        `json:"base_checkpoint_unix"`
	SinceUnix          int64        `json:"since_unix"`
	UntilUnix          int64        `json:"until_unix"`
	NextCursor         string       `json:"next_cursor"`
	OverlapCursor      string       `json:"overlap_cursor,omitempty"`
	Anchors            []scanAnchor `json:"anchors,omitempty"`
}

func scanContinuationKey(provider, mode, userID, connID string) string {
	return fmt.Sprintf("scan_continuation_%s_%s_%s_%s", provider, mode, userID, connID)
}

func (s *Server) scanPageLimit() int {
	if s != nil && s.testScanPageBudget > 0 {
		return s.testScanPageBudget
	}
	return defaultScanPageBudget
}

func (s scanContinuationState) matchesScope(scope scanContinuationScope) bool {
	return s.DestinationScope == scope.DestinationScope && s.Provider == scope.Provider &&
		s.UserID == scope.UserID &&
		s.ConnectionID == scope.ConnectionID &&
		s.ServerURL == scope.ServerURL &&
		s.ProfileID == scope.ProfileID &&
		s.ProfileUser == scope.ProfileUser &&
		s.Mode == scope.Mode &&
		s.AllowedLibs == scope.AllowedLibs &&
		s.BaseCheckpointUnix == scope.BaseCheckpointUnix &&
		s.UntilUnix > 0 &&
		s.NextCursor != ""
}

func observationAnchorSignature(obs []model.PlaybackObservation) (int, []string) {
	if len(obs) == 0 {
		return 0, nil
	}
	keyFor := func(o model.PlaybackObservation) string {
		k := strings.TrimSpace(o.SourceKey)
		if k == "" {
			k = fmt.Sprintf("%s|%s|%d|%d", o.MediaItemID, o.SeriesTitle, o.SeasonNumber, o.EpisodeNumber)
		}
		if o.WatchedAt != nil && !o.WatchedAt.IsZero() {
			k += "@" + o.WatchedAt.UTC().Format("20060102T150405.999999999Z")
		}
		return k
	}
	var keys []string
	if len(obs) <= 4 {
		keys = make([]string, len(obs))
		for i := range obs {
			keys[i] = keyFor(obs[i])
		}
		return len(obs), keys
	}
	keys = []string{
		keyFor(obs[0]),
		keyFor(obs[1]),
		keyFor(obs[len(obs)-2]),
		keyFor(obs[len(obs)-1]),
	}
	return len(obs), keys
}

func makeScanAnchor(cursor string, page contracts.ObservationPage) (scanAnchor, bool) {
	cnt, keys := observationAnchorSignature(page.Observations)
	rawCnt := page.RawPageCount
	var rawKeys []string
	if rawCnt > 0 && len(page.RawPageTokens) > 0 {
		rawKeys = slices.Clone(page.RawPageTokens)
	} else {
		rawCnt = 0
	}
	if (cnt == 0 || len(keys) == 0) && (rawCnt == 0 || len(rawKeys) == 0) {
		return scanAnchor{}, false
	}
	return scanAnchor{
		Cursor:   cursor,
		Count:    cnt,
		Keys:     keys,
		RawCount: rawCnt,
		RawKeys:  rawKeys,
	}, true
}

func (a scanAnchor) matches(page contracts.ObservationPage) bool {
	if !a.hasSignature() {
		return false
	}
	if a.RawCount > 0 || len(a.RawKeys) > 0 {
		if page.RawPageCount != a.RawCount || !slices.Equal(page.RawPageTokens, a.RawKeys) {
			return false
		}
	}
	if a.Count > 0 || len(a.Keys) > 0 {
		cnt, keys := observationAnchorSignature(page.Observations)
		if cnt != a.Count || !slices.Equal(keys, a.Keys) {
			return false
		}
	}
	return true
}

func mergeScanAnchors(prior, added []scanAnchor) []scanAnchor {
	combined := make([]scanAnchor, 0, len(prior)+len(added))
	seen := make(map[string]int, len(prior)+len(added))
	appendAnchor := func(a scanAnchor) {
		if !a.hasSignature() {
			return
		}
		if idx, exists := seen[a.Cursor]; exists {
			combined[idx] = a
			return
		}
		seen[a.Cursor] = len(combined)
		combined = append(combined, a)
	}
	for _, a := range prior {
		appendAnchor(a)
	}
	for _, a := range added {
		appendAnchor(a)
	}
	if len(combined) <= maxScanAnchors {
		return combined
	}
	// Preserve earliest head anchor, logarithmic/spaced interior anchors, and tail anchors.
	selected := make([]scanAnchor, 0, maxScanAnchors)
	picked := make(map[int]struct{}, maxScanAnchors)
	pick := func(idx int) {
		if idx < 0 || idx >= len(combined) {
			return
		}
		if _, ok := picked[idx]; !ok {
			picked[idx] = struct{}{}
		}
	}
	pick(0)
	pick(len(combined) - 1)
	if len(combined) >= 2 {
		pick(len(combined) - 2)
	}
	step := 2
	for len(picked) < maxScanAnchors && step < len(combined) {
		pick(len(combined) - 1 - step)
		step *= 2
	}
	if len(picked) < maxScanAnchors {
		stride := (len(combined) - 1) / (maxScanAnchors - len(picked) + 1)
		if stride < 1 {
			stride = 1
		}
		for i := stride; i < len(combined)-1 && len(picked) < maxScanAnchors; i += stride {
			pick(i)
		}
	}
	for i := range combined {
		if _, ok := picked[i]; ok {
			selected = append(selected, combined[i])
		}
	}
	return selected
}

func (s *Server) loadScanContinuation(ctx context.Context, key string, scope scanContinuationScope, explicitCursor string) (state scanContinuationState, cursor string, sinceUnix int64, untilUnix int64, resumed bool, httpStatus int, errMsg string) {
	explicitCursor = strings.TrimSpace(explicitCursor)
	raw, err := s.db.GetSetting(ctx, key)
	if err != nil {
		return scanContinuationState{}, "", 0, 0, false, http.StatusInternalServerError, "Could not read scan continuation state"
	}
	if strings.TrimSpace(raw) == "" {
		if explicitCursor != "" {
			return scanContinuationState{}, "", 0, 0, false, http.StatusConflict, "Scan continuation cursor is not active for this connection; start a fresh scan without cursor"
		}
		return scanContinuationState{}, "", 0, 0, false, 0, ""
	}
	if unmarshalErr := json.Unmarshal([]byte(raw), &state); unmarshalErr != nil || !state.matchesScope(scope) {
		if clearErr := s.db.SetSetting(ctx, key, ""); clearErr != nil {
			return scanContinuationState{}, "", 0, 0, false, http.StatusInternalServerError, "Could not clear incompatible scan continuation state"
		}
		if explicitCursor != "" {
			return scanContinuationState{}, "", 0, 0, false, http.StatusConflict, "Scan continuation cursor does not match the current connection, profile, mode, or library scope"
		}
		return scanContinuationState{}, "", 0, 0, false, 0, ""
	}
	if explicitCursor != "" {
		if explicitCursor != state.NextCursor && (state.OverlapCursor == "" || explicitCursor != state.OverlapCursor) {
			return scanContinuationState{}, "", 0, 0, false, http.StatusConflict, "Requested cursor does not match the active scan continuation for this connection"
		}
		return state, explicitCursor, state.SinceUnix, state.UntilUnix, true, 0, ""
	}
	resumeCursor := state.OverlapCursor
	if resumeCursor == "" {
		resumeCursor = state.NextCursor
	}
	return state, resumeCursor, state.SinceUnix, state.UntilUnix, true, 0, ""
}

// realignScanContinuation verifies anchored observation positions before trusting an offset cursor.
// If deletions or insertions shifted items before an anchor, it safely walks back to the latest
// verified matching anchor (provided the head anchor is also intact) or resets cleanly to "".
func (s *Server) realignScanContinuation(ctx context.Context, libConn contracts.LibraryConnection, baseReq contracts.ScanRequest, st scanContinuationState, requestedCursor string) (startCursor string, retainedAnchors []scanAnchor, incompleteCoverage bool, warnings []string, httpStatus int, errMsg string) {
	if err := ctx.Err(); err != nil {
		return "", nil, false, nil, http.StatusRequestTimeout, "Scan cancelled"
	}
	if len(st.Anchors) == 0 {
		// An unanchored continuation (e.g. pre-anchor legacy state or filtered pages
		// without raw position evidence) cannot validate an offset cursor. Restart from "".
		return "", nil, false, nil, 0, ""
	}
	probe := func(cursor string) (contracts.ObservationPage, int, string) {
		if err := ctx.Err(); err != nil {
			return contracts.ObservationPage{}, http.StatusRequestTimeout, "Scan cancelled"
		}
		req := baseReq
		req.Cursor = cursor
		page, err := libConn.ReadObservations(ctx, req)
		if err != nil {
			return contracts.ObservationPage{}, http.StatusBadGateway, fmt.Sprintf("Failed to validate scan continuation anchor: %v", err)
		}
		if page.IncompleteCoverage {
			incompleteCoverage = true
		}
		if len(page.CoverageWarnings) > 0 {
			incompleteCoverage = true
			warnings = append(warnings, page.CoverageWarnings...)
		}
		return page, 0, ""
	}

	tailIdx := len(st.Anchors) - 1
	tailAnchor := st.Anchors[tailIdx]
	headAnchor := st.Anchors[0]
	if !tailAnchor.hasSignature() || !headAnchor.hasSignature() {
		return "", nil, false, nil, 0, ""
	}
	tailPage, code, pErr := probe(tailAnchor.Cursor)
	if pErr != "" {
		return "", nil, incompleteCoverage, warnings, code, pErr
	}

	headChecked := tailIdx == 0
	headOK := tailAnchor.matches(tailPage)
	if tailAnchor.matches(tailPage) {
		if headAnchor.Cursor != tailAnchor.Cursor {
			headPage, hCode, hErr := probe(headAnchor.Cursor)
			if hErr != "" {
				return "", nil, incompleteCoverage, warnings, hCode, hErr
			}
			headChecked = true
			headOK = headAnchor.matches(headPage)
		}
		if headOK {
			return requestedCursor, st.Anchors, incompleteCoverage, warnings, 0, ""
		}
	}

	// Tail or head anchor shifted: verify head first if not yet checked; if head itself moved, restart from "".
	if !headChecked {
		headPage, hCode, hErr := probe(headAnchor.Cursor)
		if hErr != "" {
			return "", nil, incompleteCoverage, warnings, hCode, hErr
		}
		headOK = headAnchor.matches(headPage)
	}
	if !headOK {
		return "", nil, incompleteCoverage, warnings, 0, ""
	}

	// Head is intact while tail shifted: walk backward from tail-1 to find the latest intact anchor.
	for i := tailIdx - 1; i >= 0; i-- {
		cand := st.Anchors[i]
		if i == 0 {
			return cand.Cursor, st.Anchors[:1], incompleteCoverage, warnings, 0, ""
		}
		candPage, cCode, cErr := probe(cand.Cursor)
		if cErr != "" {
			return "", nil, incompleteCoverage, warnings, cCode, cErr
		}
		if cand.matches(candPage) {
			return cand.Cursor, st.Anchors[:i+1], incompleteCoverage, warnings, 0, ""
		}
	}
	return "", nil, incompleteCoverage, warnings, 0, ""
}

func (s *Server) saveScanContinuation(ctx context.Context, key string, scope scanContinuationScope, sinceUnix, untilUnix int64, nextCursor, overlapCursor string, anchors []scanAnchor) error {
	state := scanContinuationState{
		DestinationScope:   scope.DestinationScope,
		Provider:           scope.Provider,
		UserID:             scope.UserID,
		ConnectionID:       scope.ConnectionID,
		ServerURL:          scope.ServerURL,
		ProfileID:          scope.ProfileID,
		ProfileUser:        scope.ProfileUser,
		Mode:               scope.Mode,
		AllowedLibs:        scope.AllowedLibs,
		BaseCheckpointUnix: scope.BaseCheckpointUnix,
		SinceUnix:          sinceUnix,
		UntilUnix:          untilUnix,
		NextCursor:         nextCursor,
		OverlapCursor:      overlapCursor,
		Anchors:            mergeScanAnchors(nil, anchors),
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.db.SetSetting(ctx, key, string(raw))
}

func (s *Server) clearScanContinuation(ctx context.Context, key string) error {
	return s.db.SetSetting(ctx, key, "")
}
