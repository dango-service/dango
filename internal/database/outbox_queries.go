package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// GetOutboxMetrics calculates current task counters for the status dashboard.
func (d *DB) GetOutboxMetrics(ctx context.Context, userID string) (map[string]int, error) {
	metrics := map[string]int{
		"total_scrobbles": 0,
		"pending":         0,
		"processing":      0,
		"completed":       0,
		"failed":          0,
		"dead":            0,
	}

	query := `SELECT status, COUNT(*) FROM sync_outbox WHERE user_id = ? AND status <> 'superseded' GROUP BY status`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: outbox metrics: %w", err)
	}
	defer rows.Close()

	total := 0
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("dango: scan metric: %w", err)
		}
		metrics[status] = count
		total += count
	}
	metrics["total_scrobbles"] = total
	return metrics, nil
}

// GetOutboxEvents retrieves recent outbox synchronization events for the timeline.
func (d *DB) GetOutboxEvents(ctx context.Context, userID string, limit, offset int) ([]model.OutboxItem, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	var query string
	var args []any
	const eventColumns = `id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required, season_fully_watched,
		volume_number, status, retry_count, max_retries, last_error, next_retry_at, created_at, updated_at`
	const combinedEvents = `(
		SELECT ` + eventColumns + ` FROM sync_outbox WHERE status NOT IN ('completed', 'dead', 'superseded') AND tracker <> 'kitsu'
		UNION ALL
		SELECT ` + eventColumns + ` FROM sync_timeline WHERE tracker <> 'kitsu'
	)`

	if userID != "" {
		query = `
			SELECT ` + eventColumns + ` FROM ` + combinedEvents + ` AS events
			WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY julianday(created_at) DESC, id DESC
			LIMIT ?`
		query += ` OFFSET ?`
		args = []any{userID, userID, limit, offset}
	} else {
		query = `
			SELECT ` + eventColumns + ` FROM ` + combinedEvents + ` AS events
			ORDER BY julianday(created_at) DESC, id DESC LIMIT ? OFFSET ?`
		args = []any{limit, offset}
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get outbox events: %w", err)
	}
	defer rows.Close()

	var items []model.OutboxItem
	for rows.Next() {
		var it model.OutboxItem
		var vol *int
		var completionCheckRequired, seasonFullyWatched int
		var lastErr *string
		var nextRetry *time.Time
		if err := rows.Scan(
			&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
			&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
			&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan outbox event: %w", err)
		}
		it.VolumeNumber = vol
		it.CompletionCheckRequired = completionCheckRequired == 1
		it.SeasonFullyWatched = seasonFullyWatched == 1
		it.LastError = lastErr
		it.NextRetryAt = nextRetry
		items = append(items, it)
	}
	return items, rows.Err()
}

// GetOutboxItemByID retrieves a single outbox event by ID.
func (d *DB) GetOutboxItemByID(ctx context.Context, id string) (*model.OutboxItem, error) {
	query := `
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
		       status, retry_count, max_retries, last_error, next_retry_at,
		       created_at, updated_at
		FROM sync_outbox WHERE id = ?
		UNION ALL
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
		       status, retry_count, max_retries, last_error, next_retry_at,
		       created_at, updated_at
		FROM sync_timeline WHERE id = ? AND NOT EXISTS (SELECT 1 FROM sync_outbox WHERE id = ?)`
	var it model.OutboxItem
	var vol *int
	var completionCheckRequired, seasonFullyWatched int
	var lastErr *string
	var nextRetry *time.Time
	err := d.db.QueryRowContext(ctx, query, id, id, id).Scan(
		&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
		&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
		&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
		&it.CreatedAt, &it.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("dango: get outbox item %s: %w", id, err)
	}
	it.VolumeNumber = vol
	it.CompletionCheckRequired = completionCheckRequired == 1
	it.SeasonFullyWatched = seasonFullyWatched == 1
	it.LastError = lastErr
	it.NextRetryAt = nextRetry
	return &it, nil
}

// RecordSupersededExclusion records an excluded watched playback directly into
// sync_timeline as superseded without queueing an outbox write or consuming the
// canonical idempotency key for future un-excluded syncs.
func (d *DB) RecordSupersededExclusion(ctx context.Context, item *model.OutboxItem, obs *model.PlaybackObservation) error {
	if item == nil || strings.TrimSpace(item.UserID) == "" || strings.TrimSpace(item.Tracker) == "" || strings.TrimSpace(item.IdempotencyKey) == "" {
		return nil
	}
	key := strings.TrimSpace(item.IdempotencyKey)
	if !strings.HasPrefix(key, "excluded:") {
		key = "excluded:" + key
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int
	trackerExpr := `LOWER(CASE WHEN tracker = 'mal' THEN 'myanimelist' ELSE tracker END)`
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sync_timeline WHERE user_id = ? AND `+trackerExpr+` = LOWER(CASE WHEN ? = 'mal' THEN 'myanimelist' ELSE ? END) AND idempotency_key = ? LIMIT 1`,
		item.UserID, item.Tracker, item.Tracker, key).Scan(&exists)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	id := strings.TrimSpace(item.ID)
	if id == "" {
		id = uuid.NewString()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	btoi := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	var reason string
	if item.LastError != nil {
		reason = strings.TrimSpace(*item.LastError)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'superseded', 0, ?, ?, NULL, ?, ?)`,
		id, key, item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.TargetMediaID,
		item.SeriesTitle, item.Year, item.SeasonNumber, item.EpisodeNumber,
		btoi(item.CompletionCheckRequired), btoi(item.SeasonFullyWatched),
		item.VolumeNumber, item.MaxRetries, reason, now, now); err != nil {
		return err
	}
	if item.VideoFormat == "movie" || item.VideoFormat == "series" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_video_formats(event_id, video_format) VALUES (?, ?) ON CONFLICT(event_id) DO UPDATE SET video_format=excluded.video_format`,
			id, item.VideoFormat); err != nil {
			return err
		}
	}
	if obs != nil && strings.TrimSpace(obs.SourceKey) != "" {
		var watched any
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
			watched = obs.WatchedAt.UTC().Format(time.RFC3339Nano)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical) VALUES (?, ?, ?, ?) ON CONFLICT(event_id) DO NOTHING`,
			id, obs.SourceKey, watched, btoi(obs.Historical)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpdateOutboxTargetMediaID persists a resolved tracker-native identifier separately from the source ID.
func (d *DB) UpdateOutboxTargetMediaID(ctx context.Context, id, mediaItemID string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE sync_outbox SET target_media_id = ?, updated_at = ? WHERE id = ?`, mediaItemID, time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("dango: update outbox target media ID: %w", err)
	}
	return nil
}

func (d *DB) MarkOutboxReviewRejected(ctx context.Context, userID, tracker, idempotencyKey string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE sync_outbox SET status = 'review_rejected', last_error = ?, updated_at = ? WHERE user_id = ? AND tracker = ? AND idempotency_key = ? AND status = 'review'`,
		"Match rejected by user", time.Now().UTC(), userID, tracker, idempotencyKey)
	if err != nil {
		return fmt.Errorf("dango: mark rejected review event: %w", err)
	}
	return nil
}

// RetryOutboxItem resets an outbox event to pending state with immediate retry.
var ErrEventNotRetryable = errors.New("only a failed or pending retry can be restarted")

func (d *DB) RetryOutboxItem(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin retry transaction: %w", err)
	}
	defer tx.Rollback()
	var key, tracker, status string
	if err := tx.QueryRowContext(ctx, `SELECT idempotency_key, tracker, status FROM sync_outbox WHERE id = ?`, id).Scan(&key, &tracker, &status); err != nil {
		return fmt.Errorf("dango: find retry item %s: %w", id, err)
	}
	if status != "dead" && status != "pending" {
		return ErrEventNotRetryable
	}
	if status == "dead" {
		var activeID, activeStatus string
		err := tx.QueryRowContext(ctx, `SELECT id, status FROM sync_outbox WHERE id <> ? AND idempotency_key = ? AND tracker = ?
			AND user_id = (SELECT user_id FROM sync_outbox WHERE id = ?) AND status <> 'dead' LIMIT 1`, id, key, tracker, id).Scan(&activeID, &activeStatus)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("dango: check active retry duplicate %s: %w", id, err)
		}
		if activeID != "" {
			// Preserve the old failure in timeline history, then remove the
			// dead duplicate that cannot be reactivated under the unique key.
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
				id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
				series_title, year, season_number, episode_number, completion_check_required,
				season_fully_watched, volume_number, status, retry_count, max_retries,
				last_error, next_retry_at, created_at, updated_at
			) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
				series_title, year, season_number, episode_number, completion_check_required,
				season_fully_watched, volume_number, status, retry_count, max_retries,
				last_error, next_retry_at, created_at, updated_at
			FROM sync_outbox WHERE id = ?`, id); err != nil {
				return fmt.Errorf("dango: archive retry duplicate %s: %w", id, err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sync_timeline SET status = 'superseded', updated_at = ? WHERE id = ?`, time.Now().UTC(), id); err != nil {
				return fmt.Errorf("dango: mark retry duplicate %s: %w", id, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE id = ?`, id); err != nil {
				return fmt.Errorf("dango: remove retry duplicate %s: %w", id, err)
			}
			if activeStatus == "completed" || activeStatus == "processing" || activeStatus == "superseded" || activeStatus == "review_rejected" {
				return tx.Commit()
			}
			id = activeID
		}
	}
	// Retrying must preserve catalog identity. The ordinary resolver applies
	// accepted mappings; matching historical titles cannot prove identity.
	query := `
		UPDATE sync_outbox
		SET status = 'pending',
		    retry_count = 0,
		    last_error = NULL,
		    next_retry_at = NULL,
		    updated_at = ?
		WHERE id = ?`
	res, err := tx.ExecContext(ctx, query, time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("dango: retry outbox item %s: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("dango: outbox item %s not found", id)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_timeline WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: clear retry timeline snapshot: %w", err)
	}
	return tx.Commit()
}

// GetDLQItems returns all failed items stuck in dead-letter state.
func (d *DB) GetDLQItems(ctx context.Context, userID string) ([]model.OutboxItem, error) {
	var query string
	var args []any

	if userID != "" {
		query = `
			SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
			       status, retry_count, max_retries, last_error, next_retry_at,
			       created_at, updated_at
			FROM sync_outbox
			WHERE status = 'dead' AND (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY updated_at DESC`
		args = []any{userID, userID}
	} else {
		query = `
			SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
			       status, retry_count, max_retries, last_error, next_retry_at,
			       created_at, updated_at
			FROM sync_outbox
			WHERE status = 'dead'
			ORDER BY updated_at DESC`
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get dlq items: %w", err)
	}
	defer rows.Close()

	var items []model.OutboxItem
	for rows.Next() {
		var it model.OutboxItem
		var vol *int
		var completionCheckRequired, seasonFullyWatched int
		var lastErr *string
		var nextRetry *time.Time
		if err := rows.Scan(
			&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
			&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
			&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan dlq item: %w", err)
		}
		it.VolumeNumber = vol
		it.CompletionCheckRequired = completionCheckRequired == 1
		it.SeasonFullyWatched = seasonFullyWatched == 1
		it.LastError = lastErr
		it.NextRetryAt = nextRetry
		items = append(items, it)
	}
	return items, rows.Err()
}

// RetryDLQItem resets a dead item to pending state with immediate retry schedule.
func (d *DB) RetryDLQItem(ctx context.Context, id string) error {
	return d.RetryOutboxItem(ctx, id)
}

// RetryAllDLQItems resets all dead items to pending state for a user (or globally).
func (d *DB) RetryAllDLQItems(ctx context.Context, userID string) (int64, error) {
	query := `SELECT id FROM sync_outbox WHERE status = 'dead'`
	var args []any
	if userID != "" {
		query += ` AND (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))`
		args = []any{userID, userID}
	}
	query += ` ORDER BY created_at, id`
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("dango: list dlq for retry: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("dango: read dlq retry ID: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("dango: read dlq retry IDs: %w", err)
	}
	rows.Close()
	var retried int64
	for _, id := range ids {
		if err := d.RetryOutboxItem(ctx, id); err != nil {
			return retried, fmt.Errorf("dango: retry dlq item %s: %w", id, err)
		}
		retried++
	}
	return retried, nil
}

var ErrEventProcessing = errors.New("synchronization is in progress; wait for its result before archiving")

// DeleteOutboxItem removes a task from the worker queue and retains a Deleted
// timeline record. It does not modify progress already written to a tracker.
func (d *DB) DeleteOutboxItem(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin event deletion: %w", err)
	}
	defer tx.Rollback()
	var processing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_outbox WHERE id=? AND status='processing')`, id).Scan(&processing); err != nil {
		return err
	}
	if processing {
		return ErrEventProcessing
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, 'deleted', retry_count, max_retries,
		last_error, NULL, created_at, CURRENT_TIMESTAMP
		FROM sync_outbox WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: archive deleted event %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_timeline SET status = 'deleted', next_retry_at = NULL,
		updated_at = CURRENT_TIMESTAMP WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: mark timeline event %s deleted: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE id = ?`, id); err != nil {
		return fmt.Errorf("dango: delete outbox item %s: %w", id, err)
	}
	return tx.Commit()
}

// DismissDLQ removes a user's dead tasks and retains their timeline history.
func (d *DB) DismissDLQ(ctx context.Context, userID string) (int64, error) {
	if strings.TrimSpace(userID) == "" {
		return 0, errors.New("dango: user is required to dismiss DLQ items")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("dango: begin DLQ dismissal: %w", err)
	}
	defer tx.Rollback()
	scope := `status = 'dead' AND (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))`
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sync_timeline (
		id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, status, retry_count, max_retries,
		last_error, next_retry_at, created_at, updated_at
	) SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		series_title, year, season_number, episode_number, completion_check_required,
		season_fully_watched, volume_number, 'deleted', retry_count, max_retries,
		last_error, NULL, created_at, CURRENT_TIMESTAMP FROM sync_outbox WHERE `+scope, userID, userID)
	if err != nil {
		return 0, fmt.Errorf("dango: archive DLQ items: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM sync_outbox WHERE `+scope, userID, userID)
	if err != nil {
		return 0, fmt.Errorf("dango: dismiss DLQ items: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("dango: count dismissed DLQ items: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("dango: commit DLQ dismissal: %w", err)
	}
	return count, nil
}
