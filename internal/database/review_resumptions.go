package database

import (
	"context"
	"fmt"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// PendingReviewResumptions survives process restarts. Manual retries can bypass
// the short delay used by the background worker after a persistence failure.
func (d *DB) PendingReviewResumptions(ctx context.Context, userID string, force bool) ([]model.ReviewItem, error) {
	query := `SELECT j.review_id FROM sync_review_resumptions j
		JOIN user_reviews r ON r.id=j.review_id JOIN users u ON u.id=r.user_id
		WHERE r.status='approved' AND u.enabled=1`
	var args []any
	if userID != "" {
		query += ` AND r.user_id=?`
		args = append(args, userID)
	}
	if !force {
		query += ` AND (j.next_attempt_at='' OR j.next_attempt_at<=?)`
		args = append(args, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"))
	}
	query += ` ORDER BY j.created_at,j.review_id LIMIT 100`
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load review resumptions: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	items := make([]model.ReviewItem, 0, len(ids))
	for _, id := range ids {
		review, err := d.GetReviewByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if review != nil && review.Status == "approved" {
			items = append(items, *review)
		}
	}
	return items, nil
}

func (d *DB) CompleteReviewResumption(ctx context.Context, reviewID string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM sync_review_resumptions WHERE review_id=?`, reviewID)
	return err
}

func (d *DB) DelayReviewResumption(ctx context.Context, reviewID string, cause error) error {
	_, err := d.db.ExecContext(ctx, `UPDATE sync_review_resumptions SET next_attempt_at=?,last_error=? WHERE review_id=?`,
		time.Now().UTC().Add(30*time.Second).Format("2006-01-02T15:04:05.000000000Z"), cause.Error(), reviewID)
	return err
}

// ReviewTaskExists also checks archived tasks: a crash after enqueue and before
// acknowledging the resumption must not replay a completed, deleted or undone task.
func (d *DB) ReviewTaskExists(ctx context.Context, userID, tracker string, keys ...string) (bool, error) {
	for _, key := range keys {
		var exists bool
		err := d.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM sync_outbox WHERE user_id=? AND tracker IN (?,?) AND idempotency_key=? AND status<>'review'
			UNION ALL SELECT 1 FROM sync_timeline WHERE user_id=? AND tracker IN (?,?) AND idempotency_key=? AND status<>'review'
		)`, userID, tracker, canonicalReviewTrackerAlias(tracker), key, userID, tracker, canonicalReviewTrackerAlias(tracker), key).Scan(&exists)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

func canonicalReviewTrackerAlias(tracker string) string {
	if tracker == "mal" {
		return "myanimelist"
	}
	if tracker == "myanimelist" {
		return "mal"
	}
	return tracker
}
