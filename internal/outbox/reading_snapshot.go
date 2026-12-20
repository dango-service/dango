package outbox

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

// The last confirmed manual correction establishes a new local ordering boundary.
// A tracker-confirmed mid-book restart also establishes a boundary for later snapshots.
func (r *Repository) readingBoundary(ctx context.Context, item *model.OutboxItem) (string, string, error) {
	var id, at string
	tracker := r.canonicalTracker(item.Tracker)
	err := r.db.QueryRowContext(ctx, `SELECT event_id,confirmed_at FROM reading_sync_boundaries WHERE user_id=? AND tracker=?
    AND (target_media_id=? OR target_media_id IN (
        SELECT target_media_id FROM sync_timeline WHERE user_id=? AND tracker=? AND media_type IN (?, 'edit_manga') AND media_item_id=? AND status='completed' AND target_media_id<>''))
    ORDER BY confirmed_at DESC LIMIT 1`, item.UserID, tracker, item.MediaItemID, item.UserID, tracker, item.MediaType, item.MediaItemID).Scan(&id, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "initial", "", nil
	}
	return id, at, err
}

func (r *Repository) PrepareReadingSnapshot(ctx context.Context, item *model.OutboxItem) error {
	boundary, _, err := r.readingBoundary(ctx, item)
	if err != nil {
		return err
	}
	volume := "unknown"
	if item.VolumeNumber != nil {
		volume = strconv.Itoa(*item.VolumeNumber)
	}
	key := GenerateObservedIdempotencyKey(item.UserID, item.MediaType, item.MediaItemID, item.SeasonNumber, item.EpisodeNumber, volume)
	work := GenerateIdempotencyKey(item.UserID, item.MediaType, item.ReadingInput.Source, 0, 0)
	item.IdempotencyKey = "reading-v2:" + boundary + ":" + work + ":" + key
	if readAt := item.ReadingInput.ReadAt; readAt != nil {
		// Redelivery of a dated occurrence is always the same intent within its cycle.
		item.IdempotencyKey += ":" + readAt.UTC().Format(time.RFC3339Nano)
		return nil
	}
	if boundary != "initial" {
		return nil
	}
	var later string
	where := ` WHERE user_id=? AND tracker=? AND media_type=? AND media_item_id=? AND status='completed' AND episode_number>?`
	tracker := r.canonicalTracker(item.Tracker)
	args := []any{item.UserID, tracker, item.MediaType, item.MediaItemID, item.EpisodeNumber}
	err = r.db.QueryRowContext(ctx, `SELECT id FROM (SELECT id,updated_at FROM sync_outbox`+where+` UNION ALL SELECT id,updated_at FROM sync_timeline`+where+`) ORDER BY updated_at DESC,id DESC LIMIT 1`, append(args, args...)...).Scan(&later)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Reconciliation can revisit confirmed progress. Preserve a protected receipt
	// even when it came from an earlier reconciliation of this same snapshot.
	var protectedKey string
	match := ` WHERE user_id=? AND tracker=? AND (idempotency_key=? OR idempotency_key GLOB ?)`
	base := item.IdempotencyKey
	args = []any{item.UserID, tracker, base, base + ":recheck:*"}
	query := `SELECT idempotency_key FROM sync_undo_suppressions` + match +
		` UNION ALL SELECT idempotency_key FROM sync_timeline` + match + ` AND status IN ('deleted','undone','review_rejected')` +
		` UNION ALL SELECT idempotency_key FROM sync_outbox` + match + ` AND status IN ('review','review_rejected','dead') LIMIT 1`
	err = r.db.QueryRowContext(ctx, query, append(append(args, args...), args...)...).Scan(&protectedKey)
	switch {
	case err == nil:
		item.IdempotencyKey = protectedKey
	case errors.Is(err, sql.ErrNoRows):
		item.IdempotencyKey += ":recheck:" + later
	default:
		return err
	}
	return nil
}

// Read legacy receipts by content and coordinates, so a title collision cannot
// consume a different edition. Preserve Undo and archived receipts after upgrades.
func (r *Repository) legacyReadingKey(ctx context.Context, item *model.OutboxItem) (string, error) {
	if !strings.HasPrefix(item.IdempotencyKey, "reading-v2:initial:") {
		return "", nil
	}
	tracker := r.canonicalTracker(item.Tracker)
	args := []any{item.UserID, tracker, item.MediaType, item.MediaItemID, item.SeasonNumber, item.EpisodeNumber, item.VolumeNumber}
	where := ` WHERE user_id=? AND ` + r.trackerCanonicalExpr("tracker") + `=? AND media_type=? AND media_item_id=? AND season_number=? AND episode_number=?
    AND length(idempotency_key)=64 AND (volume_number IS ? OR status IN ('undone','deleted','review','review_rejected','superseded','dead'))`
	if strings.Contains(item.IdempotencyKey, ":recheck:") {
		where += " AND status <> 'completed'"
	}
	var key string
	err := r.db.QueryRowContext(ctx, `SELECT idempotency_key FROM (SELECT idempotency_key,updated_at FROM sync_outbox`+where+` UNION ALL SELECT idempotency_key,updated_at FROM sync_timeline`+where+`) ORDER BY updated_at DESC LIMIT 1`, append(args, args...)...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

func (r *Repository) snapshotObsolete(ctx context.Context, item *model.OutboxItem) (bool, error) {
	if item.ID != "" {
		if work := model.ReadingWorkKey(item.IdempotencyKey); work != "" {
			parts := strings.SplitN(item.IdempotencyKey, ":", 4)
			prefix := "reading-v2:" + parts[1] + ":" + work + ":%"
			cte := buildDispatchQueueCTE(r.aliasesCopy())
			var supersededByPending bool
			err := r.db.QueryRowContext(ctx, cte+`
				SELECT EXISTS(
					SELECT 1
					FROM dispatch_queue current
					JOIN dispatch_queue later
					  ON later.user_id = current.user_id
					 AND later.canonical_tracker = current.canonical_tracker
					 AND later.id <> current.id
					 AND later.idempotency_key LIKE ?
					 AND later.dispatch_order > current.dispatch_order
					WHERE current.id = ?
				)`, prefix, item.ID).Scan(&supersededByPending)
			if err != nil {
				return false, err
			}
			if supersededByPending {
				return true, nil
			}
		}
	}
	epoch, after, err := r.readingBoundary(ctx, item)
	if err != nil {
		return false, err
	}
	if !strings.HasPrefix(item.IdempotencyKey, "reading-v2:"+epoch+":") {
		var prior string
		var opened time.Time
		err := r.db.QueryRowContext(ctx, `SELECT idempotency_key,created_at FROM sync_timeline WHERE id=? AND media_type IN (?, 'edit_manga')`, epoch, item.MediaType).Scan(&prior, &opened)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		_, parent, ok := strings.Cut(prior, "reading-v2:")
		parent, _, _ = strings.Cut(parent, ":")
		if !ok || !strings.HasPrefix(item.IdempotencyKey, "reading-v2:"+parent+":") || item.CreatedAt.Before(opened) {
			return true, nil
		}
		after = opened.UTC().Format(time.RFC3339Nano)
	}
	if after == "" {
		return false, nil
	}
	var observed time.Time
	if item.ReadingInput != nil && item.ReadingInput.ReadAt != nil {
		observed = *item.ReadingInput.ReadAt
	} else {
		var stamp string
		err = r.db.QueryRowContext(ctx, "SELECT watched_at FROM sync_playback_observations WHERE event_id=?", item.ID).Scan(&stamp)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		observed, err = time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return false, err
		}
	}
	cutoff, err := time.Parse(time.RFC3339Nano, after)
	if err != nil {
		return false, fmt.Errorf("read correction timestamp: %w", err)
	}
	return !observed.After(cutoff), nil
}

func recordReadingInput(ctx context.Context, tx *sql.Tx, id string, item *model.OutboxItem) error {
	input := item.ReadingInput
	if input == nil {
		return nil
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO reading_snapshot_inputs(event_id,input_json) VALUES(?,?)", id, string(encoded))
	if err != nil || input.ReadAt == nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sync_playback_observations(event_id,source_key,watched_at,historical) VALUES(?,?,?,0)", id, item.IdempotencyKey, input.ReadAt.UTC().Format(time.RFC3339Nano))
	return err
}
