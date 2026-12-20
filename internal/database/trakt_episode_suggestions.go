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

	"github.com/dango-service/dango/internal/model"
)

var ErrEpisodeSuggestionUnavailable = errors.New("episode suggestion is no longer pending or is incomplete")

func (d *DB) ReviewSourceOutboxItem(ctx context.Context, review *model.ReviewItem) (*model.OutboxItem, error) {
	if review == nil || review.TargetProvider != "trakt" {
		return nil, nil
	}
	var scope struct {
		IdempotencyKey string `json:"idempotency_key"`
		MediaType      string `json:"media_type"`
		MediaID        string `json:"source_media_item_id"`
	}
	if json.Unmarshal([]byte(review.SourceScope), &scope) != nil || scope.IdempotencyKey == "" || scope.MediaID == "" ||
		(scope.MediaType != "anime" && scope.MediaType != "show" && scope.MediaType != "series") {
		return nil, nil
	}
	var id string
	err := d.db.QueryRowContext(ctx, `SELECT id FROM sync_outbox WHERE user_id = ? AND tracker = 'trakt'
		AND idempotency_key = ? AND media_item_id = ? AND media_type = ? AND season_number = ? AND episode_number = ?
		AND status = 'review' LIMIT 1`, review.UserID, scope.IdempotencyKey, scope.MediaID, scope.MediaType, review.Season, review.Episode).Scan(&id)
	if err == nil {
		return d.GetOutboxItemByID(ctx, id)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("dango: find original episode suggestion event: %w", err)
	}

	// Check if this review corresponds to a member of a history batch event
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM sync_outbox WHERE user_id = ? AND tracker = 'trakt'
		AND idempotency_key = ? AND media_item_id = ? AND media_type = ?
		AND status = 'review'`, review.UserID, scope.IdempotencyKey, scope.MediaID, scope.MediaType)
	if err != nil {
		return nil, fmt.Errorf("dango: find original episode suggestion batch event: %w", err)
	}
	var candidateIDs []string
	for rows.Next() {
		var candidateID string
		if err := rows.Scan(&candidateID); err != nil {
			rows.Close()
			return nil, err
		}
		candidateIDs = append(candidateIDs, candidateID)
	}
	rows.Close()

	for _, candidateID := range candidateIDs {
		batch, err := d.GetHistoryBatch(ctx, candidateID)
		if err == nil && len(batch) > 0 {
			for _, ep := range batch {
				if ep.Season == review.Season && ep.Number == review.Episode {
					return d.GetOutboxItemByID(ctx, candidateID)
				}
			}
		}
	}
	return nil, nil
}

// ReviewEpisodeSuggestion only exposes finite, season-scoped Trakt proposals.
// Catalog identity alone is not evidence for an episode mapping.
func ReviewEpisodeSuggestion(review *model.ReviewItem) *model.EpisodeSuggestion {
	if review == nil || !strings.EqualFold(review.TargetProvider, "trakt") {
		return nil
	}
	var scope struct {
		MediaType    string                   `json:"media_type"`
		SourceSeason *int                     `json:"source_season"`
		Suggestion   *model.EpisodeSuggestion `json:"episode_suggestion"`
	}
	if json.Unmarshal([]byte(review.SourceScope), &scope) != nil || scope.Suggestion == nil || scope.SourceSeason == nil || *scope.SourceSeason != review.Season {
		return nil
	}
	if scope.MediaType != "anime" && scope.MediaType != "show" && scope.MediaType != "series" {
		return nil
	}
	value := scope.Suggestion
	if value.SourceSeason != review.Season || value.SourceSeason < 0 || value.TargetSeason < 0 ||
		value.SourceStart < 1 || value.SourceEnd < value.SourceStart || value.TargetStart < 1 || value.TargetEnd < value.TargetStart ||
		value.SourceEnd > 1000000 || value.TargetEnd > 1000000 ||
		value.SourceEnd-value.SourceStart != value.TargetEnd-value.TargetStart ||
		review.Episode < value.SourceStart || review.Episode > value.SourceEnd ||
		value.MatchedEpisodes < value.SourceEnd-value.SourceStart+1 || len(value.Evidence) == 0 {
		return nil
	}
	return value
}

func suggestionRange(first, last int) string {
	if first == last {
		return strconv.Itoa(first)
	}
	return fmt.Sprintf("%d-%d", first, last)
}

func suggestionTarget(review *model.ReviewItem) string {
	if review.CandidateTargetID != "" {
		return review.CandidateTargetID
	}
	return review.TargetID
}

func sameSuggestionBounds(left, right *model.EpisodeSuggestion) bool {
	return left.SourceSeason == right.SourceSeason && left.SourceStart == right.SourceStart && left.SourceEnd == right.SourceEnd &&
		left.TargetSeason == right.TargetSeason && left.TargetStart == right.TargetStart && left.TargetEnd == right.TargetEnd
}

const suggestionReviewColumns = `id, user_id, series_title, source_provider, source_id, source_scope,
	season, episode, target_provider, target_id, candidate_target_id, proposed_src_range,
	proposed_target_range, target_range, status`

func scanSuggestionReview(row interface{ Scan(...any) error }) (*model.ReviewItem, error) {
	var value model.ReviewItem
	err := row.Scan(&value.ID, &value.UserID, &value.SeriesTitle, &value.SourceProvider, &value.SourceID, &value.SourceScope,
		&value.Season, &value.Episode, &value.TargetProvider, &value.TargetID, &value.CandidateTargetID,
		&value.ProposedSrcRange, &value.ProposedTargetRange, &value.TargetRange, &value.Status)
	return &value, err
}

// ResolveTraktEpisodeSuggestion changes one approved block atomically and
// creates a single override. Other trackers, seasons and catalog IDs stay out
// of the user's decision, even when their reviews share a series title.
func (d *DB) ResolveTraktEpisodeSuggestion(ctx context.Context, userID, reviewID string, accept bool) ([]model.ReviewItem, error) {
	return d.resolveTraktEpisodeSuggestion(ctx, userID, reviewID, accept, nil, "")
}

// ApproveEditedTraktEpisodeSuggestion applies the finite block the user entered
// while editing a proposal, rather than silently accepting its original values.
func (d *DB) ApproveEditedTraktEpisodeSuggestion(ctx context.Context, userID, reviewID, targetID string, mapping model.EpisodeSuggestion) ([]model.ReviewItem, error) {
	if strings.TrimSpace(targetID) == "" || mapping.SourceSeason < 0 || mapping.TargetSeason < 0 || mapping.SourceStart < 1 ||
		mapping.SourceEnd < mapping.SourceStart || mapping.TargetStart < 1 || mapping.TargetEnd < mapping.TargetStart ||
		mapping.SourceEnd > 1000000 || mapping.TargetEnd > 1000000 || mapping.SourceEnd-mapping.SourceStart != mapping.TargetEnd-mapping.TargetStart {
		return nil, ErrEpisodeSuggestionUnavailable
	}
	return d.resolveTraktEpisodeSuggestion(ctx, userID, reviewID, true, &mapping, targetID)
}

func (d *DB) resolveTraktEpisodeSuggestion(ctx context.Context, userID, reviewID string, accept bool, edited *model.EpisodeSuggestion, editedTarget string) ([]model.ReviewItem, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("dango: begin episode suggestion decision: %w", err)
	}
	defer tx.Rollback()
	primary, err := scanSuggestionReview(tx.QueryRowContext(ctx, `SELECT `+suggestionReviewColumns+` FROM user_reviews WHERE id = ? AND user_id = ?`, reviewID, userID))
	if err != nil {
		return nil, fmt.Errorf("dango: find episode suggestion: %w", err)
	}
	proposal := ReviewEpisodeSuggestion(primary)
	if primary.Status != "pending" || proposal == nil || strings.TrimSpace(suggestionTarget(primary)) == "" {
		return nil, ErrEpisodeSuggestionUnavailable
	}
	original := proposal
	if edited != nil {
		if edited.SourceSeason != primary.Season || primary.Episode < edited.SourceStart || primary.Episode > edited.SourceEnd {
			return nil, ErrEpisodeSuggestionUnavailable
		}
		proposal = edited
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+suggestionReviewColumns+` FROM user_reviews
		WHERE user_id = ? AND target_provider = 'trakt' AND source_provider = ? AND source_id = ?
		AND series_title = ? AND season = ? AND episode BETWEEN ? AND ? AND status = 'pending'`,
		primary.UserID, primary.SourceProvider, primary.SourceID, primary.SeriesTitle, primary.Season, proposal.SourceStart, proposal.SourceEnd)
	if err != nil {
		return nil, fmt.Errorf("dango: find related Trakt episode reviews: %w", err)
	}
	target := suggestionTarget(primary)
	candidateTarget := target
	if edited != nil {
		target = editedTarget
	}
	var primaryScope struct {
		MediaType string `json:"media_type"`
	}
	_ = json.Unmarshal([]byte(primary.SourceScope), &primaryScope)
	var related []model.ReviewItem
	for rows.Next() {
		review, scanErr := scanSuggestionReview(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		var scope struct {
			MediaType string `json:"media_type"`
		}
		if json.Unmarshal([]byte(review.SourceScope), &scope) != nil || scope.MediaType != primaryScope.MediaType || suggestionTarget(review) != candidateTarget {
			continue
		}
		if other := ReviewEpisodeSuggestion(review); other != nil && !sameSuggestionBounds(original, other) {
			continue
		}
		related = append(related, *review)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(related) == 0 {
		return nil, ErrEpisodeSuggestionUnavailable
	}
	status := "rejected"
	if accept {
		status = "approved"
	}
	sourceRange := suggestionRange(proposal.SourceStart, proposal.SourceEnd)
	targetRange := suggestionRange(proposal.TargetStart, proposal.TargetEnd)
	var overrideScope string
	for i := range related {
		review := &related[i]
		var scope map[string]any
		if err := json.Unmarshal([]byte(review.SourceScope), &scope); err != nil || scope == nil {
			return nil, ErrEpisodeSuggestionUnavailable
		}
		scope["source_season"], scope["target_season"] = proposal.SourceSeason, proposal.TargetSeason
		delete(scope, "identity_only")
		if edited != nil {
			delete(scope, "episode_suggestion")
		} else {
			scope["episode_suggestion"] = proposal
		}
		encoded, err := json.Marshal(scope)
		if err != nil {
			return nil, err
		}
		review.SourceScope, review.Status = string(encoded), status
		review.TargetID, review.CandidateTargetID = target, target
		review.ProposedSrcRange, review.ProposedTargetRange, review.TargetRange = sourceRange, targetRange, targetRange
		if review.ID == primary.ID {
			overrideScope = review.SourceScope
		}
		if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET status = ?, source_scope = ?, target_id = ?, candidate_target_id = ?,
			proposed_src_range = ?, proposed_target_range = ?, target_range = ? WHERE id = ? AND status = 'pending'`,
			status, review.SourceScope, target, target, sourceRange, targetRange, targetRange, review.ID); err != nil {
			return nil, fmt.Errorf("dango: resolve episode suggestion review: %w", err)
		}
		if !accept {
			key, _ := scope["idempotency_key"].(string)
			if key != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status = 'review_rejected', last_error = 'Match rejected by user', updated_at = ?
					WHERE user_id = ? AND tracker = 'trakt' AND idempotency_key = ? AND status = 'review'`, time.Now().UTC(), review.UserID, key); err != nil {
					return nil, fmt.Errorf("dango: reject episode suggestion playback: %w", err)
				}
			}
		} else if mediaType, _ := scope["media_type"].(string); strings.TrimSpace(mediaType) != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sync_review_resumptions(review_id) VALUES (?) ON CONFLICT(review_id) DO NOTHING`, review.ID); err != nil {
				return nil, fmt.Errorf("dango: persist suggestion resumption: %w", err)
			}
		}
	}
	if overrideScope == "" {
		return nil, ErrEpisodeSuggestionUnavailable
	}
	if accept {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_overrides
			(id, user_id, source_provider, source_id, source_scope, target_provider, target_id, src_start, src_end, target_range, created_at)
			VALUES (?, ?, ?, ?, ?, 'trakt', ?, ?, ?, ?, ?)`, primary.ID, primary.UserID, primary.SourceProvider, primary.SourceID,
			overrideScope, target, proposal.SourceStart, proposal.SourceEnd, targetRange, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("dango: save accepted Trakt episode block: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("dango: commit episode suggestion decision: %w", err)
	}
	return related, nil
}
