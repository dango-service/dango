package database

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// Reject the visible reading group and its waiting events in one transaction.
// Older reviews may lack an idempotency key or use the MAL tracker alias.
func (d *DB) rejectReviewAndEvents(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var selected model.ReviewItem
	err = tx.QueryRowContext(ctx, `SELECT id,user_id,series_title,source_provider,source_id,source_scope,target_provider,status,episode FROM user_reviews WHERE id=?`, id).
		Scan(&selected.ID, &selected.UserID, &selected.SeriesTitle, &selected.SourceProvider, &selected.SourceID, &selected.SourceScope, &selected.TargetProvider, &selected.Status, &selected.Episode)
	if err != nil {
		return err
	}
	if selected.Status != "pending" && selected.Status != "rejected" {
		return nil
	}
	tracker := strings.ToLower(strings.TrimSpace(selected.TargetProvider))
	alias := tracker
	if tracker == "mal" {
		alias = "myanimelist"
	} else if tracker == "myanimelist" {
		alias = "mal"
	}
	reviews := []model.ReviewItem{selected}
	maxChapter := selected.Episode
	if selected.Status == "pending" && isReadingReviewScope(selected.SourceScope) {
		rows, err := tx.QueryContext(ctx, `SELECT id,source_scope,episode FROM user_reviews WHERE user_id=? AND lower(target_provider) IN (?,?)
		 AND source_provider=? AND source_id=? AND series_title=? AND status='pending' AND id<>?`, selected.UserID, tracker, alias, selected.SourceProvider, selected.SourceID, selected.SeriesTitle, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			candidate := selected
			if err := rows.Scan(&candidate.ID, &candidate.SourceScope, &candidate.Episode); err != nil {
				rows.Close()
				return err
			}
			if isReadingReviewScope(candidate.SourceScope) && readingReviewClass(candidate.SourceScope) == readingReviewClass(selected.SourceScope) {
				reviews = append(reviews, candidate)
				if candidate.Episode > maxChapter {
					maxChapter = candidate.Episode
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	now := time.Now().UTC()
	for _, review := range reviews {
		if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET status='rejected' WHERE id=? AND status IN ('pending','rejected')`, review.ID); err != nil {
			return err
		}
		var scope struct {
			IdempotencyKey string `json:"idempotency_key"`
			SourceMediaID  string `json:"source_media_item_id"`
		}
		_ = json.Unmarshal([]byte(review.SourceScope), &scope)
		for _, table := range []string{"sync_outbox", "sync_timeline"} {
			if scope.IdempotencyKey != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET status='review_rejected',last_error=?,updated_at=? WHERE user_id=? AND lower(tracker) IN (?,?) AND idempotency_key=? AND status='review'`, "Match rejected by user", now, review.UserID, tracker, alias, scope.IdempotencyKey); err != nil {
					return err
				}
			}
			if !isReadingReviewScope(review.SourceScope) {
				continue
			}
			sourceID := scope.SourceMediaID
			if sourceID == "" {
				sourceID = review.SourceID
				if review.SourceProvider != "title" {
					sourceID = trackerIDPrefixForReview(review.SourceProvider) + ":" + sourceID
				}
			}
			rows, err := tx.QueryContext(ctx, `SELECT id,media_type FROM `+table+` WHERE user_id=? AND lower(tracker) IN (?,?) AND media_item_id=? AND series_title=? AND episode_number<=? AND status='review'`, review.UserID, tracker, alias, sourceID, review.SeriesTitle, maxChapter)
			if err != nil {
				return err
			}
			var ids []string
			for rows.Next() {
				var eventID, kind string
				if err := rows.Scan(&eventID, &kind); err != nil {
					rows.Close()
					return err
				}
				class := model.ReadingFormatClass(kind)
				if class == "" {
					class = strings.ToLower(kind)
				}
				if model.IsReadingMediaType(kind) && class == readingReviewClass(review.SourceScope) {
					ids = append(ids, eventID)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, eventID := range ids {
				if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET status='review_rejected',last_error=?,updated_at=? WHERE id=? AND status='review'`, "Match rejected by user", now, eventID); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}
