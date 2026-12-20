package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func prepareReviewedMovie(ctx context.Context, tx *sql.Tx, id string) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT episodes FROM sync_history_batches WHERE event_id=?`, id).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var batch []model.HistoryEpisode
	if json.Unmarshal([]byte(raw), &batch) != nil || len(batch) != 1 || batch[0].Season != 1 || batch[0].Number != 1 || batch[0].SourceKey == "" || batch[0].WatchedAt == nil {
		return ErrVideoReviewConflict
	}
	ep := batch[0]
	stamp := ep.WatchedAt.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id,source_key,watched_at,historical) VALUES(?,?,?,1)
	ON CONFLICT(event_id) DO UPDATE SET historical=1 WHERE source_key=excluded.source_key AND watched_at=excluded.watched_at`, id, ep.SourceKey, stamp)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrVideoReviewConflict
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sync_history_batches WHERE event_id=?`, id)
	return err
}

// retireCoveredVideoReview blocks recovery of a cumulative video progress snapshot.
// History observations and batches retain independent occurrence identities.
func retireCoveredVideoReview(ctx context.Context, tx *sql.Tx, user, tracker, key, target string) (bool, error) {
	if tracker != "anilist" && tracker != "myanimelist" && tracker != "mal" {
		return false, nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE sync_outbox AS old SET status='superseded',last_error='replaced by newer video progress',next_retry_at=NULL,updated_at=CURRENT_TIMESTAMP
	WHERE old.user_id=? AND old.tracker IN (?,CASE ? WHEN 'mal' THEN 'myanimelist' WHEN 'myanimelist' THEN 'mal' ELSE ? END) AND old.idempotency_key=? AND old.status='review'
	AND old.media_type='anime' AND NOT EXISTS(SELECT 1 FROM sync_playback_observations WHERE event_id=old.id)
	AND NOT EXISTS(SELECT 1 FROM sync_history_batches WHERE event_id=old.id)
	AND EXISTS(SELECT 1 FROM (
		SELECT id,user_id,tracker,media_item_id,media_type,target_media_id,season_number,episode_number,status,created_at FROM sync_outbox
		UNION ALL SELECT id,user_id,tracker,media_item_id,media_type,target_media_id,season_number,episode_number,status,created_at FROM sync_timeline
	) newer WHERE newer.user_id=old.user_id AND newer.tracker=old.tracker AND newer.media_item_id=old.media_item_id AND newer.media_type=old.media_type
	AND newer.target_media_id=? AND newer.season_number=old.season_number AND newer.episode_number>=old.episode_number AND julianday(newer.created_at)>julianday(old.created_at)
	AND newer.status IN ('pending','processing','completed') AND NOT EXISTS(SELECT 1 FROM sync_playback_observations WHERE event_id=newer.id)
	AND NOT EXISTS(SELECT 1 FROM sync_history_batches WHERE event_id=newer.id)
	AND COALESCE((SELECT video_format FROM sync_video_formats WHERE event_id=old.id),'')=COALESCE((SELECT video_format FROM sync_video_formats WHERE event_id=newer.id),''))`, user, tracker, tracker, tracker, key, target)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// ResumeApprovedReview reuses the task that was waiting for the user's episode
// mapping. A new task is only needed for reviews created before an outbox row.
func (d *DB) ResumeApprovedReview(ctx context.Context, userID, tracker, idempotencyKey, targetMediaID string) (bool, error) {
	if userID == "" || tracker == "" || idempotencyKey == "" || targetMediaID == "" {
		return false, nil
	}
	trackerAlias := tracker
	if strings.EqualFold(tracker, "mal") {
		trackerAlias = "myanimelist"
	} else if strings.EqualFold(tracker, "myanimelist") {
		trackerAlias = "mal"
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	covered, err := retireCoveredVideoReview(ctx, tx, userID, tracker, idempotencyKey, targetMediaID)
	if err != nil {
		return false, err
	}
	if covered {
		return true, tx.Commit()
	}
	result, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status = 'pending', target_media_id = ?,
		retry_count = 0, last_error = NULL, next_retry_at = NULL, updated_at = ?
		WHERE user_id = ? AND tracker IN (?, ?) AND idempotency_key = ? AND status = 'review'`,
		targetMediaID, time.Now().UTC(), userID, tracker, trackerAlias, idempotencyKey)
	if err != nil {
		return false, fmt.Errorf("dango: resume approved review task: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, tx.Commit()
}

// readingReviewCycle identifies a work within one explicitly recorded reading cycle.
// Legacy keys have no cycle and must never be merged with a versioned key.
func readingReviewCycle(key string) string {
	work := model.ReadingWorkKey(key)
	if work == "" {
		return ""
	}
	parts := strings.SplitN(key, ":", 4)
	return parts[1] + ":" + work
}

func readingScopeCycle(scope string) string {
	var metadata struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	_ = json.Unmarshal([]byte(scope), &metadata)
	return readingReviewCycle(metadata.IdempotencyKey)
}

// ResumeReadingReviews advances only the highest reviewed chapter of one work
// and cycle. A newer active or completed snapshot makes older reviews obsolete.
func (d *DB) ResumeReadingReviews(ctx context.Context, review *model.ReviewItem, sourceMediaID, targetMediaID string) (bool, error) {
	if review == nil || sourceMediaID == "" || targetMediaID == "" {
		return false, nil
	}
	trackerAlias := review.TargetProvider
	if strings.EqualFold(trackerAlias, "mal") {
		trackerAlias = "myanimelist"
	} else if strings.EqualFold(trackerAlias, "myanimelist") {
		trackerAlias = "mal"
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	kinds := []string{"manga", "manhwa", "manhua", "oneshot"}
	switch readingReviewClass(review.SourceScope) {
	case "novel":
		kinds = []string{"novel"}
	case "reading", "chapter":
		kinds = []string{"reading", "chapter"}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	args := []any{review.UserID, review.TargetProvider, trackerAlias}
	for _, kind := range kinds {
		args = append(args, kind)
	}
	args = append(args, sourceMediaID, review.SeriesTitle)
	cycle := readingScopeCycle(review.SourceScope)
	rows, err := tx.QueryContext(ctx, `SELECT id, idempotency_key, episode_number, status FROM sync_outbox WHERE user_id = ? AND tracker IN (?, ?)
		AND media_type IN (`+placeholders+`)
		AND media_item_id = ? AND series_title = ? AND status IN ('review','pending','processing','completed')
		ORDER BY episode_number DESC, created_at DESC`, args...)
	if err != nil {
		return false, err
	}
	var ids []string
	highestReview, highestOther := -1, -1
	for rows.Next() {
		var id, key, status string
		var episode int
		if err := rows.Scan(&id, &key, &episode, &status); err != nil {
			rows.Close()
			return false, err
		}
		if readingReviewCycle(key) != cycle {
			continue
		}
		if status == "review" {
			ids = append(ids, id)
			if episode > highestReview {
				highestReview = episode
			}
		} else if episode > highestOther {
			highestOther = episode
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	if len(ids) == 0 {
		return false, nil
	}
	archived, err := tx.QueryContext(ctx, `SELECT idempotency_key, episode_number FROM sync_timeline WHERE user_id = ? AND tracker IN (?, ?)
		AND media_type IN (`+placeholders+`) AND media_item_id = ? AND series_title = ? AND status = 'completed'`, args...)
	if err != nil {
		return false, err
	}
	for archived.Next() {
		var key string
		var episode int
		if err := archived.Scan(&key, &episode); err != nil {
			archived.Close()
			return false, err
		}
		if readingReviewCycle(key) == cycle && episode > highestOther {
			highestOther = episode
		}
	}
	if err := archived.Err(); err != nil {
		archived.Close()
		return false, err
	}
	archived.Close()
	start := 0
	if highestOther < highestReview {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status = 'pending', target_media_id = ?,
		retry_count = 0, last_error = NULL, next_retry_at = NULL, updated_at = ? WHERE id = ?`,
			targetMediaID, time.Now().UTC(), ids[0]); err != nil {
			return false, err
		}
		start = 1
	}
	for _, id := range ids[start:] {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status = 'superseded', last_error = 'replaced by newer reading snapshot', updated_at = ? WHERE id = ?`, time.Now().UTC(), id); err != nil {
			return false, err
		}
	}
	reviewRows, err := tx.QueryContext(ctx, `SELECT id, source_scope FROM user_reviews WHERE user_id = ?
		AND target_provider = ? AND source_provider = ? AND source_id = ? AND series_title = ? AND status = 'pending'`,
		review.UserID, review.TargetProvider, review.SourceProvider, review.SourceID, review.SeriesTitle)
	if err != nil {
		return false, err
	}
	var reviewIDs []string
	for reviewRows.Next() {
		var id, scope string
		if err := reviewRows.Scan(&id, &scope); err != nil {
			reviewRows.Close()
			return false, err
		}
		if isReadingReviewScope(scope) && readingReviewClass(scope) == readingReviewClass(review.SourceScope) && readingScopeCycle(scope) == cycle {
			reviewIDs = append(reviewIDs, id)
		}
	}
	if err := reviewRows.Err(); err != nil {
		reviewRows.Close()
		return false, err
	}
	reviewRows.Close()
	for _, id := range reviewIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET status = 'resolved' WHERE id = ?`, id); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// RepairApprovedReviewEvents fixes older approvals that created a second task
// while leaving the original event in Review. The follow-up task remains the
// source of truth when it exists; otherwise the original task is resumed.
func (d *DB) RepairApprovedReviewEvents(ctx context.Context) error {
	rows, err := d.db.QueryContext(ctx, `SELECT id, user_id, target_provider, target_id, source_scope
		FROM user_reviews WHERE status = 'approved' AND target_id <> ''`)
	if err != nil {
		return fmt.Errorf("dango: list approved reviews for repair: %w", err)
	}
	type approved struct{ id, userID, tracker, targetID, scope string }
	var reviews []approved
	for rows.Next() {
		var review approved
		if err := rows.Scan(&review.id, &review.userID, &review.tracker, &review.targetID, &review.scope); err != nil {
			rows.Close()
			return err
		}
		reviews = append(reviews, review)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, review := range reviews {
		var scope struct {
			IdempotencyKey string `json:"idempotency_key"`
		}
		if json.Unmarshal([]byte(review.scope), &scope) != nil || scope.IdempotencyKey == "" {
			continue
		}
		trackerAlias := review.tracker
		if strings.EqualFold(review.tracker, "mal") {
			trackerAlias = "myanimelist"
		} else if strings.EqualFold(review.tracker, "myanimelist") {
			trackerAlias = "mal"
		}
		followupKey := scope.IdempotencyKey + ":review:" + review.id
		var followupID string
		err := d.db.QueryRowContext(ctx, `SELECT id FROM sync_outbox WHERE user_id = ? AND tracker IN (?, ?) AND idempotency_key = ?
			UNION ALL SELECT id FROM sync_timeline WHERE user_id = ? AND tracker IN (?, ?) AND idempotency_key = ? LIMIT 1`,
			review.userID, review.tracker, trackerAlias, followupKey,
			review.userID, review.tracker, trackerAlias, followupKey).Scan(&followupID)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("dango: find approved review follow-up: %w", err)
		}
		if followupID != "" {
			if _, err := d.db.ExecContext(ctx, `UPDATE sync_outbox SET status = 'superseded', next_retry_at = NULL, updated_at = ?
				WHERE user_id = ? AND tracker IN (?, ?) AND idempotency_key = ? AND status = 'review'`,
				time.Now().UTC(), review.userID, review.tracker, trackerAlias, scope.IdempotencyKey); err != nil {
				return fmt.Errorf("dango: retire original approved review task: %w", err)
			}
			continue
		}
		targetMediaID := trackerIDPrefixForReview(review.tracker) + ":" + review.targetID
		if _, err := d.ResumeApprovedReview(ctx, review.userID, review.tracker, scope.IdempotencyKey, targetMediaID); err != nil {
			return err
		}
	}
	return nil
}

func trackerIDPrefixForReview(tracker string) string {
	if strings.EqualFold(tracker, "myanimelist") {
		return "mal"
	}
	return strings.ToLower(strings.TrimSpace(tracker))
}
