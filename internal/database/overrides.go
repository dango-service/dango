package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// OverrideResolution describes the concrete episode/target decision when a
// personal override matches an outbox item.
type OverrideResolution struct {
	Rule          *model.OverrideRule
	Action        string // "map" or "skip"
	TargetID      string
	TargetSeason  *int
	MappedEpisode int
	Matched       bool
}

func normalizeTargetProvider(provider string) string {
	norm := strings.ToLower(strings.TrimSpace(provider))
	if norm == "myanimelist" {
		return "mal"
	}
	return norm
}

func normalizeAction(action string) string {
	norm := strings.ToLower(strings.TrimSpace(action))
	if norm == "ignore" || norm == "skip" {
		return "skip"
	}
	return "map"
}

func encodeOverrideBlocks(blocks []model.OverrideBlock) string {
	if len(blocks) == 0 {
		return ""
	}
	raw, err := json.Marshal(blocks)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeOverrideBlocks(raw string) []model.OverrideBlock {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var blocks []model.OverrideBlock
	if err := json.Unmarshal([]byte(trimmed), &blocks); err != nil {
		return nil
	}
	return blocks
}

func effectiveBlocksForRule(rule *model.OverrideRule) []model.OverrideBlock {
	if rule == nil {
		return nil
	}
	if len(rule.Blocks) > 0 {
		return rule.Blocks
	}
	start := rule.SrcStart
	if start <= 0 {
		start = 1
	}
	end := rule.SrcEnd
	if end <= 0 {
		end = mappings.OverrideRangeLimit
	}
	srcExpr := mappings.FormatCanonicalRange(start, end)
	action := normalizeAction(rule.Action)
	targetExpr := strings.TrimSpace(rule.TargetRange)
	if targetExpr == "" {
		targetExpr = "1-"
	}
	return []model.OverrideBlock{{
		SrcExpr:    srcExpr,
		Action:     action,
		TargetID:   rule.TargetID,
		TargetExpr: targetExpr,
	}}
}

// ResolveOverrideEpisode evaluates a personal OverrideRule against a specific
// source episode or chapter, returning the matched block's target and episode.
func ResolveOverrideEpisode(rule *model.OverrideRule, episode int) (OverrideResolution, bool) {
	if rule == nil || episode < 1 {
		return OverrideResolution{}, false
	}
	if IsIdentityOnlyOverride(rule) {
		if episode >= rule.SrcStart && episode <= rule.SrcEnd {
			return OverrideResolution{
				Rule:          rule,
				Action:        "map",
				TargetID:      rule.TargetID,
				MappedEpisode: episode,
				Matched:       true,
			}, true
		}
		return OverrideResolution{}, false
	}

	var scope struct {
		TargetSeason *int `json:"target_season"`
	}
	_ = json.Unmarshal([]byte(rule.SourceScope), &scope)

	for _, block := range effectiveBlocksForRule(rule) {
		action := normalizeAction(block.Action)
		if action == "" {
			action = normalizeAction(rule.Action)
		}
		compiled, err := mappings.CompileEpisodeBlock(action, block.SrcExpr, block.TargetExpr)
		if err != nil {
			continue
		}
		mappedEp, matched := compiled.Match(episode)
		if !matched {
			continue
		}
		targetSeason := block.TargetSeason
		if targetSeason == nil {
			targetSeason = scope.TargetSeason
		}
		targetID := strings.TrimSpace(block.TargetID)
		if targetID == "" {
			targetID = rule.TargetID
		}
		return OverrideResolution{
			Rule:          rule,
			Action:        action,
			TargetID:      targetID,
			TargetSeason:  targetSeason,
			MappedEpisode: mappedEp,
			Matched:       true,
		}, true
	}
	return OverrideResolution{}, false
}

// GetOverrides retrieves manual personal override rules for a user (or all users when empty).
func (d *DB) GetOverrides(ctx context.Context, userID string) ([]model.OverrideRule, error) {
	var query string
	var args []any

	if userID != "" {
		query = `
			SELECT id, user_id, source_provider, source_id, source_scope,
			       target_provider, target_id, action, src_start, src_end, target_range, blocks_json, created_at
			FROM user_overrides
			WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY created_at DESC`
		args = []any{userID, userID}
	} else {
		query = `
			SELECT id, user_id, source_provider, source_id, source_scope,
			       target_provider, target_id, action, src_start, src_end, target_range, blocks_json, created_at
			FROM user_overrides
			ORDER BY created_at DESC`
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get overrides: %w", err)
	}
	defer rows.Close()

	var rules []model.OverrideRule
	for rows.Next() {
		var r model.OverrideRule
		var blocksJSON string
		if err := rows.Scan(
			&r.ID, &r.UserID, &r.SourceProvider, &r.SourceID, &r.SourceScope,
			&r.TargetProvider, &r.TargetID, &r.Action, &r.SrcStart, &r.SrcEnd, &r.TargetRange, &blocksJSON, &r.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan override: %w", err)
		}
		r.Action = normalizeAction(r.Action)
		r.Blocks = decodeOverrideBlocks(blocksJSON)
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

// GetOverrideSourceTitle finds a local library title for the source catalog ID.
func (d *DB) GetOverrideSourceTitle(ctx context.Context, rule model.OverrideRule) (string, error) {
	return d.lookupSourceTitle(ctx, rule.UserID, rule.SourceProvider, rule.SourceID)
}

func (d *DB) lookupSourceTitle(ctx context.Context, userID, sourceProvider, sourceID string) (string, error) {
	if sourceProvider == "title" {
		return sourceID, nil
	}
	column := ""
	switch strings.ToLower(sourceProvider) {
	case "tvdb", "tvdb_show":
		column = "tvdb_id"
	case "tmdb", "tmdb_show":
		column = "tmdb_id"
	case "imdb":
		column = "imdb_id"
	case "anilist":
		column = "anilist_id"
	case "mal", "myanimelist":
		column = "mal_id"
	default:
		return "", nil
	}
	var title string
	err := d.db.QueryRowContext(ctx, `SELECT title FROM library_entries WHERE user_id = ? AND `+column+` = ? ORDER BY updated_at DESC LIMIT 1`, userID, sourceID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return title, err
}

func prepareOverrideForStorage(o *model.OverrideRule) {
	o.SourceProvider = strings.ToLower(strings.TrimSpace(o.SourceProvider))
	o.SourceID = strings.TrimSpace(o.SourceID)
	o.TargetProvider = normalizeTargetProvider(o.TargetProvider)
	o.TargetID = strings.TrimSpace(o.TargetID)
	o.Action = normalizeAction(o.Action)

	if len(o.Blocks) > 0 {
		minStart := mappings.OverrideRangeLimit
		maxEnd := 0
		for i := range o.Blocks {
			o.Blocks[i].Action = normalizeAction(o.Blocks[i].Action)
			if o.Blocks[i].Action == "map" && strings.TrimSpace(o.Blocks[i].TargetExpr) == "" {
				o.Blocks[i].TargetExpr = "1-"
			}
			if s, e, err := mappings.SourceExprBounds(o.Blocks[i].SrcExpr); err == nil {
				if s < minStart {
					minStart = s
				}
				if e > maxEnd {
					maxEnd = e
				}
			}
		}
		if minStart <= maxEnd {
			o.SrcStart = minStart
			o.SrcEnd = maxEnd
		}
		if o.TargetRange == "" {
			if o.Blocks[0].Action == "skip" {
				o.TargetRange = "skip"
			} else if o.Blocks[0].TargetExpr != "" {
				o.TargetRange = o.Blocks[0].TargetExpr
			}
		}
	}
	if o.SrcStart <= 0 {
		o.SrcStart = 1
	}
	if o.SrcEnd <= 0 {
		o.SrcEnd = mappings.OverrideRangeLimit
	}
	if o.TargetRange == "" {
		if o.Action == "skip" {
			o.TargetRange = "skip"
		} else {
			o.TargetRange = "1-"
		}
	}
}

// CreateOverride persists a new manual personal override rule.
func (d *DB) CreateOverride(ctx context.Context, o *model.OverrideRule) error {
	if o.ID == "" {
		o.ID = uuid.NewString()
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = time.Now().UTC()
	}
	prepareOverrideForStorage(o)
	blocksJSON := encodeOverrideBlocks(o.Blocks)

	query := `
		INSERT INTO user_overrides (
			id, user_id, source_provider, source_id, source_scope,
			target_provider, target_id, action, src_start, src_end, target_range, blocks_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := d.db.ExecContext(ctx, query,
		o.ID, o.UserID, o.SourceProvider, o.SourceID, o.SourceScope,
		o.TargetProvider, o.TargetID, o.Action, o.SrcStart, o.SrcEnd, o.TargetRange, blocksJSON, o.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: create override: %w", err)
	}
	return nil
}

// ReplaceOverridesBatch atomically replaces or creates personal override rules for a user.
func (d *DB) UpsertOverridesBatch(ctx context.Context, userID string, rules []*model.OverrideRule) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	for _, o := range rules {
		o.UserID = userID
		prepareOverrideForStorage(o)
		blocksJSON := encodeOverrideBlocks(o.Blocks)
		if o.ID == "" {
			// Match existing rule for the same user, source reference, scope, and target tracker to avoid duplicates.
			var existingID string
			err := tx.QueryRowContext(ctx, `
				SELECT id FROM user_overrides
				WHERE user_id = ? AND source_provider = ? AND source_id = ? AND source_scope = ? AND target_provider = ?
				LIMIT 1`,
				userID, o.SourceProvider, o.SourceID, o.SourceScope, o.TargetProvider).Scan(&existingID)
			if err == nil && existingID != "" {
				o.ID = existingID
				if _, err := tx.ExecContext(ctx, `
					UPDATE user_overrides
					SET target_id = ?, action = ?, src_start = ?, src_end = ?, target_range = ?, blocks_json = ?
					WHERE id = ? AND user_id = ?`,
					o.TargetID, o.Action, o.SrcStart, o.SrcEnd, o.TargetRange, blocksJSON, o.ID, userID); err != nil {
					return fmt.Errorf("dango: update imported override: %w", err)
				}
				continue
			}
			o.ID = uuid.NewString()
		}
		if o.CreatedAt.IsZero() {
			o.CreatedAt = now
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO user_overrides (
				id, user_id, source_provider, source_id, source_scope,
				target_provider, target_id, action, src_start, src_end, target_range, blocks_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			o.ID, o.UserID, o.SourceProvider, o.SourceID, o.SourceScope,
			o.TargetProvider, o.TargetID, o.Action, o.SrcStart, o.SrcEnd, o.TargetRange, blocksJSON, o.CreatedAt); err != nil {
			return fmt.Errorf("dango: insert imported override: %w", err)
		}
	}
	return tx.Commit()
}

// UpdateOverride changes a rule in place, retaining its owner and creation time.
func (d *DB) UpdateOverride(ctx context.Context, o *model.OverrideRule, userID string) error {
	prepareOverrideForStorage(o)
	blocksJSON := encodeOverrideBlocks(o.Blocks)
	err := d.db.QueryRowContext(ctx, `
		UPDATE user_overrides SET source_provider = ?, source_id = ?, source_scope = ?,
			target_provider = ?, target_id = ?, action = ?, src_start = ?, src_end = ?, target_range = ?, blocks_json = ?
		WHERE id = ? AND (user_id = ? OR ? = '')
		RETURNING user_id, created_at`,
		o.SourceProvider, o.SourceID, o.SourceScope, o.TargetProvider, o.TargetID,
		o.Action, o.SrcStart, o.SrcEnd, o.TargetRange, blocksJSON, o.ID, userID, userID,
	).Scan(&o.UserID, &o.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	if err != nil {
		return fmt.Errorf("dango: update override: %w", err)
	}
	return nil
}

// DeleteOverrideByID removes exactly one accessible rule, never adjacent ranges.
func (d *DB) DeleteOverrideByID(ctx context.Context, id, userID string) error {
	result, err := d.db.ExecContext(ctx, `DELETE FROM user_overrides WHERE id = ? AND (user_id = ? OR ? = '')`, id, userID, userID)
	if err != nil {
		return fmt.Errorf("dango: delete override: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: count deleted overrides: %w", err)
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ClearOverridesForUser deletes all manual overrides belonging to userID (or all users when empty).
func (d *DB) ClearOverridesForUser(ctx context.Context, userID string) error {
	var err error
	if userID == "" {
		_, err = d.db.ExecContext(ctx, `DELETE FROM user_overrides`)
	} else {
		_, err = d.db.ExecContext(ctx, `DELETE FROM user_overrides WHERE user_id = ?`, userID)
	}
	return err
}

// DeleteOverride removes an existing override rule matching ID or source and target.
func (d *DB) DeleteOverride(ctx context.Context, o *model.OverrideRule) error {
	if o.ID != "" {
		query := `DELETE FROM user_overrides WHERE id = ? AND (user_id = ? OR ? = '')`
		_, err := d.db.ExecContext(ctx, query, o.ID, o.UserID, o.UserID)
		if err != nil {
			return fmt.Errorf("dango: delete override by id %s: %w", o.ID, err)
		}
		return nil
	}
	query := `
		DELETE FROM user_overrides
		WHERE (user_id = ? OR ? = '') AND source_provider = ? AND source_id = ? AND target_provider = ?`
	_, err := d.db.ExecContext(ctx, query, o.UserID, o.UserID, o.SourceProvider, o.SourceID, normalizeTargetProvider(o.TargetProvider))
	if err != nil {
		return fmt.Errorf("dango: delete override: %w", err)
	}
	return nil
}

// FindOverride searches for an active personal override rule matching the user, source, and target provider.
func (d *DB) FindOverride(ctx context.Context, userID, sourceProvider, sourceID, targetProvider string) (*model.OverrideRule, error) {
	target := normalizeTargetProvider(targetProvider)
	query := `
		SELECT id, user_id, source_provider, source_id, source_scope,
		       target_provider, target_id, action, src_start, src_end, target_range, blocks_json, created_at
		FROM user_overrides
		WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
		  AND source_provider = ?
		  AND source_id = ?
		  AND (target_provider = ? OR target_provider = '*')
		ORDER BY CASE WHEN target_provider = '*' THEN 1 ELSE 0 END, created_at DESC
		LIMIT 1`
	var r model.OverrideRule
	var blocksJSON string
	err := d.db.QueryRowContext(ctx, query, userID, userID, sourceProvider, sourceID, target).Scan(
		&r.ID, &r.UserID, &r.SourceProvider, &r.SourceID, &r.SourceScope,
		&r.TargetProvider, &r.TargetID, &r.Action, &r.SrcStart, &r.SrcEnd, &r.TargetRange, &blocksJSON, &r.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: find override: %w", err)
	}
	r.Action = normalizeAction(r.Action)
	r.Blocks = decodeOverrideBlocks(blocksJSON)
	return &r, nil
}

// FindOverrideForItem resolves a manual personal mapping for the source media or title,
// honoring episode ranges, multi-block expressions, skip rules, and season/media-type scope.
func (d *DB) FindOverrideForItem(ctx context.Context, userID, mediaItemID, title, targetProvider, mediaType string, season, episode int) (*model.OverrideRule, error) {
	if prefix, value, ok := strings.Cut(strings.TrimSpace(mediaItemID), ":"); ok && value != "" {
		if rule, err := d.findScopedOverride(ctx, userID, strings.ToLower(prefix), value, targetProvider, mediaType, season, episode); err != nil || rule != nil {
			return rule, err
		}
		if prefix == "plex" || prefix == "jellyfin" {
			if rule, err := d.findScopedOverride(ctx, userID, strings.ToLower(prefix), mediaItemID, targetProvider, mediaType, season, episode); err != nil || rule != nil {
				return rule, err
			}
		}
	}
	if model.IsReadingMediaType(mediaType) && (strings.HasPrefix(mediaItemID, "mal:") || strings.HasPrefix(mediaItemID, "anilist:") || strings.HasPrefix(mediaItemID, "reading-pair:")) {
		return nil, nil
	}
	if strings.TrimSpace(title) != "" {
		return d.findScopedOverride(ctx, userID, "title", title, targetProvider, mediaType, season, episode)
	}
	return nil, nil
}

// ResolveOverrideForItem resolves a matching personal override and returns its evaluated
// target ID, season, remapped episode, and action ("map" vs "skip").
func (d *DB) ResolveOverrideForItem(ctx context.Context, userID, mediaItemID, title, targetProvider, mediaType string, season, episode int) (OverrideResolution, error) {
	rule, err := d.FindOverrideForItem(ctx, userID, mediaItemID, title, targetProvider, mediaType, season, episode)
	if err != nil || rule == nil {
		return OverrideResolution{}, err
	}
	res, matched := ResolveOverrideEpisode(rule, episode)
	if !matched {
		return OverrideResolution{}, nil
	}
	return res, nil
}

func parseOverrideScopeFields(scopeStr string) (mediaType string, sourceSeason *int) {
	var scope struct {
		MediaType    string `json:"media_type"`
		SourceSeason *int   `json:"source_season"`
	}
	if json.Unmarshal([]byte(scopeStr), &scope) == nil {
		return scope.MediaType, scope.SourceSeason
	}
	legacy := strings.TrimSpace(scopeStr)
	if len(legacy) > 1 && (legacy[0] == 's' || legacy[0] == 'S') {
		seasonText := legacy[1:]
		if strings.IndexFunc(seasonText, func(char rune) bool { return char < '0' || char > '9' }) == -1 {
			if legacySeason, err := strconv.Atoi(seasonText); err == nil && legacySeason >= 0 {
				return "", &legacySeason
			}
		}
	}
	return "", nil
}

func (d *DB) findScopedOverride(ctx context.Context, userID, sourceProvider, sourceID, targetProvider, mediaType string, season, episode int) (*model.OverrideRule, error) {
	target := normalizeTargetProvider(targetProvider)
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, user_id, source_provider, source_id, source_scope,
		       target_provider, target_id, action, src_start, src_end, target_range, blocks_json, created_at
		FROM user_overrides
		WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
		  AND source_provider = ? AND source_id = ? AND (target_provider = ? OR target_provider = '*')
		ORDER BY CASE WHEN target_provider = '*' THEN 1 ELSE 0 END, created_at DESC`, userID, userID, sourceProvider, sourceID, target)
	if err != nil {
		return nil, fmt.Errorf("dango: find scoped override: %w", err)
	}
	defer rows.Close()
	var candidates []model.OverrideRule
	for rows.Next() {
		var rule model.OverrideRule
		var blocksJSON string
		if err := rows.Scan(&rule.ID, &rule.UserID, &rule.SourceProvider, &rule.SourceID, &rule.SourceScope,
			&rule.TargetProvider, &rule.TargetID, &rule.Action, &rule.SrcStart, &rule.SrcEnd, &rule.TargetRange, &blocksJSON, &rule.CreatedAt); err != nil {
			return nil, fmt.Errorf("dango: scan scoped override: %w", err)
		}
		rule.Action = normalizeAction(rule.Action)
		rule.Blocks = decodeOverrideBlocks(blocksJSON)
		candidates = append(candidates, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	var rejected map[string]bool
	rejectedLoaded := false
	for i := range candidates {
		rule := candidates[i]
		scopeMediaType, sourceSeason := parseOverrideScopeFields(rule.SourceScope)
		if IsIdentityOnlyOverride(&rule) {
			if !rejectedLoaded {
				rejected, err = d.RejectedReviewTargets(ctx, userID, sourceProvider, sourceID, target, season, episode, mediaType)
				if err != nil {
					return nil, err
				}
				rejectedLoaded = true
			}
			if rejected[rule.TargetID] || (strings.EqualFold(mediaType, "anime") && sourceSeason == nil) {
				continue
			}
		}
		if scopeMediaType != "" && !strings.EqualFold(scopeMediaType, mediaType) {
			continue
		}
		if sourceSeason != nil && *sourceSeason != season {
			continue
		}
		if episode > 0 {
			if _, matched := ResolveOverrideEpisode(&rule, episode); !matched {
				continue
			}
		} else if episode < rule.SrcStart || episode > rule.SrcEnd {
			continue
		}
		return &rule, nil
	}
	return nil, nil
}

// ============================================================================
// Automatic Identity Cache (completely separated from user_overrides)
// ============================================================================

// SaveAutomaticIdentity stores or extends a neighboring automatic title/catalog
// resolution in automatic_identity_cache. It never creates manual overrides.
func (d *DB) SaveAutomaticIdentity(ctx context.Context, o *model.AutomaticIdentity) error {
	if o == nil || strings.TrimSpace(o.TargetID) == "" {
		return nil
	}
	if o.ID == "" {
		o.ID = uuid.NewString()
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = time.Now().UTC()
	}
	if o.SrcStart <= 0 {
		o.SrcStart = 1
	}
	if o.SrcEnd <= 0 {
		o.SrcEnd = mappings.OverrideRangeLimit
	}
	target := normalizeTargetProvider(o.TargetProvider)
	srcProv := strings.ToLower(strings.TrimSpace(o.SourceProvider))

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM automatic_identity_cache
		WHERE user_id = ? AND source_provider = ? AND source_id = ? AND media_type = ? AND source_season = ?
		  AND target_provider = ? AND target_id = ?
		  AND src_start <= ? AND src_end >= ?
		ORDER BY created_at DESC, id DESC LIMIT 1`,
		o.UserID, srcProv, o.SourceID, o.MediaType, o.SourceSeason, target, o.TargetID,
		int64(o.SrcEnd)+1, int64(o.SrcStart)-1).Scan(&id)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE automatic_identity_cache SET src_start = MIN(src_start, ?), src_end = MAX(src_end, ?) WHERE id = ?`, o.SrcStart, o.SrcEnd, id)
	} else if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO automatic_identity_cache
			(id, user_id, source_provider, source_id, media_type, source_season, target_provider, target_id, src_start, src_end, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			o.ID, o.UserID, srcProv, o.SourceID, o.MediaType, o.SourceSeason, target, o.TargetID, o.SrcStart, o.SrcEnd, o.CreatedAt)
	}
	if err != nil {
		return fmt.Errorf("dango: save automatic identity: %w", err)
	}
	return tx.Commit()
}

// FindAutomaticIdentityForItem looks up a previously cached automatic resolution
// for the item, checking source coordinates and review rejections.
func (d *DB) FindAutomaticIdentityForItem(ctx context.Context, userID, mediaItemID, title, targetProvider, mediaType string, season, episode int) (*model.AutomaticIdentity, error) {
	if prefix, value, ok := strings.Cut(strings.TrimSpace(mediaItemID), ":"); ok && value != "" {
		if match, err := d.findAutomaticIdentityScoped(ctx, userID, strings.ToLower(prefix), value, targetProvider, mediaType, season, episode); err != nil || match != nil {
			return match, err
		}
		if prefix == "plex" || prefix == "jellyfin" {
			if match, err := d.findAutomaticIdentityScoped(ctx, userID, strings.ToLower(prefix), mediaItemID, targetProvider, mediaType, season, episode); err != nil || match != nil {
				return match, err
			}
		}
	}
	if model.IsReadingMediaType(mediaType) && (strings.HasPrefix(mediaItemID, "mal:") || strings.HasPrefix(mediaItemID, "anilist:") || strings.HasPrefix(mediaItemID, "reading-pair:")) {
		return nil, nil
	}
	if strings.TrimSpace(title) != "" {
		return d.findAutomaticIdentityScoped(ctx, userID, "title", title, targetProvider, mediaType, season, episode)
	}
	return nil, nil
}

func (d *DB) findAutomaticIdentityScoped(ctx context.Context, userID, sourceProvider, sourceID, targetProvider, mediaType string, season, episode int) (*model.AutomaticIdentity, error) {
	target := normalizeTargetProvider(targetProvider)
	rejected, err := d.RejectedReviewTargets(ctx, userID, sourceProvider, sourceID, target, season, episode, mediaType)
	if err != nil {
		return nil, err
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, user_id, source_provider, source_id, media_type, source_season, target_provider, target_id, src_start, src_end, created_at
		FROM automatic_identity_cache
		WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
		  AND source_provider = ? AND source_id = ? AND target_provider = ?
		ORDER BY created_at DESC`, userID, userID, sourceProvider, sourceID, target)
	if err != nil {
		return nil, fmt.Errorf("dango: find automatic identity: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var entry model.AutomaticIdentity
		if err := rows.Scan(&entry.ID, &entry.UserID, &entry.SourceProvider, &entry.SourceID,
			&entry.MediaType, &entry.SourceSeason, &entry.TargetProvider, &entry.TargetID,
			&entry.SrcStart, &entry.SrcEnd, &entry.CreatedAt); err != nil {
			return nil, fmt.Errorf("dango: scan automatic identity: %w", err)
		}
		if episode < entry.SrcStart || episode > entry.SrcEnd {
			continue
		}
		if rejected[entry.TargetID] || (strings.EqualFold(mediaType, "anime") && entry.SourceSeason < 0) {
			continue
		}
		if entry.MediaType != "" && !strings.EqualFold(entry.MediaType, mediaType) {
			continue
		}
		if entry.SourceSeason >= 0 && entry.SourceSeason != season {
			continue
		}
		return &entry, nil
	}
	return nil, rows.Err()
}

// GetAutomaticIdentities lists cached automatic match entries for display/diagnostics.
func (d *DB) GetAutomaticIdentities(ctx context.Context, userID string) ([]model.AutomaticIdentity, error) {
	var query string
	var args []any
	if userID != "" {
		query = `
			SELECT id, user_id, source_provider, source_id, media_type, source_season, target_provider, target_id, src_start, src_end, created_at
			FROM automatic_identity_cache
			WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY created_at DESC`
		args = []any{userID, userID}
	} else {
		query = `
			SELECT id, user_id, source_provider, source_id, media_type, source_season, target_provider, target_id, src_start, src_end, created_at
			FROM automatic_identity_cache
			ORDER BY created_at DESC`
	}
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get automatic identities: %w", err)
	}
	defer rows.Close()
	var entries []model.AutomaticIdentity
	for rows.Next() {
		var entry model.AutomaticIdentity
		if err := rows.Scan(&entry.ID, &entry.UserID, &entry.SourceProvider, &entry.SourceID,
			&entry.MediaType, &entry.SourceSeason, &entry.TargetProvider, &entry.TargetID,
			&entry.SrcStart, &entry.SrcEnd, &entry.CreatedAt); err != nil {
			return nil, fmt.Errorf("dango: scan automatic identity: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range entries {
		entries[i].SourceTitle, _ = d.lookupSourceTitle(ctx, entries[i].UserID, entries[i].SourceProvider, entries[i].SourceID)
	}
	return entries, nil
}

// DeleteAutomaticIdentityByID deletes a single cached automatic identity entry.
func (d *DB) DeleteAutomaticIdentityByID(ctx context.Context, id, userID string) error {
	res, err := d.db.ExecContext(ctx, `DELETE FROM automatic_identity_cache WHERE id = ? AND (user_id = ? OR ? = '')`, id, userID, userID)
	if err != nil {
		return fmt.Errorf("dango: delete automatic identity: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ClearAutomaticIdentities wipes cached automatic identity entries for a user (or all users when empty).
func (d *DB) ClearAutomaticIdentities(ctx context.Context, userID string) (int64, error) {
	var (
		res sql.Result
		err error
	)
	if userID == "" {
		res, err = d.db.ExecContext(ctx, `DELETE FROM automatic_identity_cache`)
	} else {
		res, err = d.db.ExecContext(ctx, `DELETE FROM automatic_identity_cache WHERE user_id = ?`, userID)
	}
	if err != nil {
		return 0, fmt.Errorf("dango: clear automatic identities: %w", err)
	}
	return res.RowsAffected()
}

// ApplyOverride remaps a source episode and, when specified, its destination season
// using the unified AniBridge-compatible expression engine.
func ApplyOverride(item *model.OutboxItem, rule *model.OverrideRule) {
	if item == nil || rule == nil {
		return
	}
	res, matched := ResolveOverrideEpisode(rule, item.EpisodeNumber)
	if !matched || res.Action == "skip" {
		return
	}
	if res.MappedEpisode > 0 {
		item.EpisodeNumber = res.MappedEpisode
	}
	if res.TargetSeason != nil {
		item.SeasonNumber = *res.TargetSeason
	}
}

// IsIdentityOnlyOverride reports whether an override rule carries the legacy
// identity-only flag instead of an episode remap.
func IsIdentityOnlyOverride(rule *model.OverrideRule) bool {
	if rule == nil {
		return false
	}
	var scope struct {
		IdentityOnly bool `json:"identity_only"`
	}
	return json.Unmarshal([]byte(rule.SourceScope), &scope) == nil && scope.IdentityOnly
}

// RemapEpisode applies a rule's episode expression remap to a single episode number.
func RemapEpisode(rule *model.OverrideRule, episode int) int {
	res, matched := ResolveOverrideEpisode(rule, episode)
	if !matched || res.Action == "skip" || res.MappedEpisode <= 0 {
		return episode
	}
	return res.MappedEpisode
}
