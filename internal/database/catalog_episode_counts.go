package database

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

type CatalogEpisodeCount struct {
	Provider      string    `json:"provider"`
	MediaID       string    `json:"media_id"`
	TotalEpisodes int       `json:"total_episodes"`
	ReleaseStatus string    `json:"release_status"`
	CheckedAt     time.Time `json:"checked_at"`
}

func (d *DB) GetCatalogEpisodeCount(ctx context.Context, provider, mediaID string) (*CatalogEpisodeCount, error) {
	var count CatalogEpisodeCount
	err := d.db.QueryRowContext(ctx, `SELECT provider, media_id, total_episodes, release_status, checked_at FROM catalog_episode_counts WHERE provider = ? AND media_id = ?`, provider, mediaID).Scan(&count.Provider, &count.MediaID, &count.TotalEpisodes, &count.ReleaseStatus, &count.CheckedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &count, nil
}

func (d *DB) UpsertCatalogEpisodeCount(ctx context.Context, provider, mediaID string, total int, status string) error {
	if total < 0 {
		total = 0
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO catalog_episode_counts(provider, media_id, total_episodes, release_status, checked_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(provider, media_id) DO UPDATE SET
		total_episodes = excluded.total_episodes, release_status = excluded.release_status, checked_at = excluded.checked_at`, provider, mediaID, total, status, time.Now().UTC())
	return err
}

func (d *DB) SetReviewCandidateID(ctx context.Context, reviewID, userID, mediaID string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET candidate_target_id = ? WHERE id = ? AND user_id = ? AND status = 'pending'`, mediaID, reviewID, userID)
	return err
}

// RetryEpisodeReview resumes the original task after catalog validation.
func (d *DB) RetryEpisodeReview(ctx context.Context, reviewID, userID, tracker, idempotencyKey string) error {
	if idempotencyKey == "" {
		return sql.ErrNoRows
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	reviewResult, err := tx.ExecContext(ctx, `UPDATE user_reviews SET status = 'resolved' WHERE id = ? AND user_id = ? AND status = 'pending'`, reviewID, userID)
	if err != nil {
		return err
	}
	if affected, _ := reviewResult.RowsAffected(); affected != 1 {
		return sql.ErrNoRows
	}
	outboxTracker := tracker
	if strings.EqualFold(tracker, "mal") {
		outboxTracker = "myanimelist"
	}
	result, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status = 'pending', retry_count = 0, last_error = NULL, next_retry_at = NULL, updated_at = ? WHERE user_id = ? AND tracker IN (?, ?) AND idempotency_key = ? AND status = 'review'`, time.Now().UTC(), userID, tracker, outboxTracker, idempotencyKey)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}
