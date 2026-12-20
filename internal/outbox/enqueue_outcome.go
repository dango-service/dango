package outbox

import (
	"context"
	"database/sql"
	"errors"

	"github.com/dango-service/dango/internal/model"
)

var ErrOccurrenceConflict = errors.New("occurrence ID was already used for a different playback")

type EnqueueOutcome struct {
	Queued   bool   `json:"queued"`
	State    string `json:"state"`
	EventID  string `json:"event_id,omitempty"`
	Progress int    `json:"progress,omitempty"`
}

// EnqueueDetailed explains idempotent and newer-progress no-ops to producers.
func (r *Repository) EnqueueDetailed(ctx context.Context, item *model.OutboxItem) (EnqueueOutcome, error) {
	queued, err := r.EnqueueWithResult(ctx, item)
	if err != nil || queued {
		return EnqueueOutcome{Queued: queued, State: "queued"}, err
	}
	result := EnqueueOutcome{State: "unchanged"}
	tracker := r.canonicalTracker(item.Tracker)
	expr := r.trackerCanonicalExpr("tracker")
	var suppressed int
	if err := r.db.QueryRowContext(ctx, `SELECT 1 FROM sync_undo_suppressions WHERE user_id=? AND `+expr+`=? AND idempotency_key=?`, item.UserID, tracker, item.IdempotencyKey).Scan(&suppressed); err == nil {
		result.State = "suppressed_after_undo"
		return result, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var state string
	query := `SELECT id,status,episode_number FROM sync_outbox WHERE user_id=? AND ` + expr + `=? AND idempotency_key=?
	 UNION ALL SELECT id,status,episode_number FROM sync_timeline WHERE user_id=? AND ` + expr + `=? AND idempotency_key=? LIMIT 1`
	err = r.db.QueryRowContext(ctx, query, item.UserID, tracker, item.IdempotencyKey, item.UserID, tracker, item.IdempotencyKey).Scan(&result.EventID, &state, &result.Progress)
	if err == nil {
		result.State = "already_" + state
		return result, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if group, groupArgs, ok := progressGroup(item); ok {
		args := append([]any{item.UserID, tracker}, groupArgs...)
		args = append(args, item.EpisodeNumber)
		args = append(args, args...)
		query = `SELECT id,status,episode_number FROM sync_outbox WHERE user_id=? AND ` + expr + `=? AND ` + group + ` AND episode_number>=? AND status IN ('pending','processing','completed')
		 UNION ALL SELECT id,status,episode_number FROM sync_timeline WHERE user_id=? AND ` + expr + `=? AND ` + group + ` AND episode_number>=? AND status='completed' ORDER BY episode_number DESC LIMIT 1`
		err = r.db.QueryRowContext(ctx, query, args...).Scan(&result.EventID, &state, &result.Progress)
		if err == nil {
			result.State = "covered_by_" + state
			return result, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
	}
	return result, nil
}
