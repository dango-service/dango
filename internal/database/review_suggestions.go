package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dango-service/dango/internal/model"
)

// SetReviewEpisodeSuggestion enriches an existing pending Trakt review without
// replacing its event identity or applying the proposed mapping.
func (d *DB) SetReviewEpisodeSuggestion(ctx context.Context, review *model.ReviewItem, suggestion *model.EpisodeSuggestion, sourceServer string) error {
	if review == nil || suggestion == nil || review.TargetProvider != "trakt" {
		return errors.New("a Trakt review and episode suggestion are required")
	}
	var id, raw string
	targetID := review.CandidateTargetID
	if targetID == "" {
		targetID = review.TargetID
	}
	err := d.db.QueryRowContext(ctx, `SELECT id, source_scope FROM user_reviews
		WHERE user_id = ? AND target_provider = 'trakt' AND series_title = ?
		AND source_provider = ? AND source_id = ? AND season = ? AND episode = ?
		AND status = 'pending' AND COALESCE(NULLIF(candidate_target_id, ''), target_id, '') = ? LIMIT 1`,
		review.UserID, review.SeriesTitle, review.SourceProvider, review.SourceID,
		review.Season, review.Episode, targetID).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find Trakt suggestion review: %w", err)
	}
	var scope map[string]any
	if err := json.Unmarshal([]byte(raw), &scope); err != nil {
		return fmt.Errorf("read Trakt suggestion scope: %w", err)
	}
	if scope == nil {
		scope = make(map[string]any)
	}
	scope["episode_suggestion"] = suggestion
	scope["source_season"] = review.Season
	scope["target_season"] = suggestion.TargetSeason
	scope["source_server"] = sourceServer
	encoded, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("encode Trakt episode suggestion: %w", err)
	}
	_, err = d.db.ExecContext(ctx, `UPDATE user_reviews SET source_scope = ?, proposed_src_range = ?, proposed_target_range = ?, target_range = ? WHERE id = ? AND status = 'pending'`,
		string(encoded), fmt.Sprintf("%d-%d", suggestion.SourceStart, suggestion.SourceEnd),
		fmt.Sprintf("%d-%d", suggestion.TargetStart, suggestion.TargetEnd), fmt.Sprintf("%d-%d", suggestion.TargetStart, suggestion.TargetEnd), id)
	return err
}
