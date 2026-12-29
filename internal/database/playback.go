package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func migrateLibraryPlayback(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(library_entries)`)
	if err != nil {
		return fmt.Errorf("inspect library playback schema: %w", err)
	}
	exists := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, key int
		var name, kind string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &key); err != nil {
			rows.Close()
			return err
		}
		exists[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, field := range []struct{ name, definition string }{
		{"started_at", "TEXT"}, {"finished_at", "TEXT"},
		{"repeats", "INTEGER NOT NULL DEFAULT 0 CHECK (repeats >= 0)"},
		{"rewatching", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if !exists[field.name] {
			if _, err := db.Exec(`ALTER TABLE library_entries ADD COLUMN ` + field.name + ` ` + field.definition); err != nil {
				return fmt.Errorf("add library playback field %s: %w", field.name, err)
			}
		}
	}
	// AniList IDs are global, whereas MAL has separate anime/manga ID
	// spaces. Keep reading playback isolated consistently for both trackers.
	_, err = db.Exec(`UPDATE sync_playback_plans SET target_id = 'manga:' || target_id
		WHERE target_id NOT LIKE 'manga:%' AND event_id IN (
		SELECT id FROM sync_outbox WHERE media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')
		UNION SELECT id FROM sync_timeline WHERE media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter'))`)
	if err != nil {
		return fmt.Errorf("migrate reading playback targets: %w", err)
	}
	_, err = db.Exec(`INSERT INTO sync_playback_cursors(user_id, tracker, target_id, event_id, source_key, watched_at)
		SELECT c.user_id, c.tracker, p.target_id, c.event_id, c.source_key, c.watched_at FROM sync_playback_cursors c
		JOIN sync_playback_plans p ON p.event_id = c.event_id WHERE c.target_id <> p.target_id
		ON CONFLICT(user_id, tracker, target_id) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("migrate reading playback cursors: %w", err)
	}
	_, err = db.Exec(`DELETE FROM sync_playback_cursors WHERE EXISTS (
		SELECT 1 FROM sync_playback_plans p WHERE p.event_id = sync_playback_cursors.event_id AND p.target_id <> sync_playback_cursors.target_id)`)
	return err
}

func (d *DB) SavePlaybackObservation(ctx context.Context, eventID string, observation *model.PlaybackObservation) error {
	if observation == nil {
		return nil
	}
	if eventID == "" || strings.TrimSpace(observation.SourceKey) == "" || len(observation.SourceKey) > 4096 {
		return errors.New("playback observation needs an event and a stable source key")
	}
	var watched any
	if observation.WatchedAt != nil {
		if observation.WatchedAt.IsZero() || observation.WatchedAt.Year() < 1970 || observation.WatchedAt.Year() > 9999 {
			return errors.New("playback observation has an invalid watched timestamp")
		}
		watched = observation.WatchedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
		VALUES (?, ?, ?, ?) ON CONFLICT(event_id) DO UPDATE SET
			watched_at = CASE WHEN sync_playback_observations.watched_at IS NULL OR sync_playback_observations.watched_at = '' THEN excluded.watched_at ELSE sync_playback_observations.watched_at END,
			historical = CASE WHEN sync_playback_observations.watched_at IS NULL OR sync_playback_observations.watched_at = '' THEN excluded.historical ELSE sync_playback_observations.historical END`, eventID, observation.SourceKey, watched, observation.Historical)
	return err
}

func (d *DB) GetPlaybackObservation(ctx context.Context, eventID string) (*model.PlaybackObservation, error) {
	return readPlaybackObservation(ctx, d.db, eventID)
}

func (d *DB) GetVideoFormat(ctx context.Context, eventID string) (string, error) {
	var format string
	err := d.db.QueryRowContext(ctx, `SELECT video_format FROM sync_video_formats WHERE event_id=?`, eventID).Scan(&format)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return format, err
}

func (d *DB) GetEventRequestID(ctx context.Context, eventID string) (string, error) {
	var requestID string
	err := d.db.QueryRowContext(ctx, `SELECT request_id FROM sync_event_requests WHERE event_id=?`, eventID).Scan(&requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return requestID, err
}

func (d *DB) GetVideoOccurrenceReceivedAt(ctx context.Context, userID, key string) (*time.Time, error) {
	var raw string
	err := d.db.QueryRowContext(ctx, `SELECT received_at FROM sync_video_occurrences WHERE idempotency_key=? AND user_id=?`, key, userID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	value, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

type playbackQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readPlaybackObservation(ctx context.Context, query playbackQuery, eventID string) (*model.PlaybackObservation, error) {
	observation := &model.PlaybackObservation{}
	var watched sql.NullString
	err := query.QueryRowContext(ctx, `SELECT source_key, watched_at, historical FROM sync_playback_observations WHERE event_id = ?`, eventID).Scan(&observation.SourceKey, &watched, &observation.Historical)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if watched.Valid {
		parsed, err := time.Parse(time.RFC3339Nano, watched.String)
		if err != nil {
			return nil, fmt.Errorf("read playback timestamp: %w", err)
		}
		observation.WatchedAt = &parsed
	}
	return observation, nil
}

// The baseline lets retries distinguish an uncertain write from a later edit.
// It lives alongside the plan so older databases need no schema migration.
type storedPlaybackPlan struct {
	model.PlaybackPlan
	Version int           `json:"version,omitempty"`
	Before  *TrackerState `json:"before,omitempty"`
}

var ErrPlaybackPlanConflict = errors.New("a newer playback change prevents replaying this occurrence")

func playbackTarget(item *model.OutboxItem) string {
	if model.IsReadingMediaType(item.MediaType) {
		return "manga:" + item.TargetMediaID
	}
	return item.TargetMediaID
}

// PreparePlaybackPlan persists absolute desired fields before a tracker write.
// A newer occurrence absorbs an unapplied predecessor, including its dates and
// repeat count, rather than losing a rewatch when its episode 1 write failed.
func (d *DB) PreparePlaybackPlan(ctx context.Context, item *model.OutboxItem, before TrackerState, build func(*model.PlaybackObservation, *model.PlaybackCursor, TrackerState) (model.PlaybackPlan, error)) (*model.PlaybackPlan, error) {
	if item == nil || item.ID == "" || item.UserID == "" || item.Tracker == "" || item.TargetMediaID == "" || item.TargetMediaID == "unmapped" || build == nil {
		return nil, errors.New("playback plan needs an event, user, tracker, and resolved target")
	}
	targetKey := playbackTarget(item)
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var encoded string
	err = tx.QueryRowContext(ctx, `SELECT plan_json FROM sync_playback_plans WHERE event_id = ?`, item.ID).Scan(&encoded)
	if err == nil {
		var saved storedPlaybackPlan
		if err := json.Unmarshal([]byte(encoded), &saved); err != nil {
			return nil, err
		}
		if err := loadPlaybackBaseline(ctx, tx, item.ID, &saved); err != nil {
			return nil, err
		}
		if !saved.Skip && (saved.Before == nil || !playbackPlanCompatible(before, *saved.Before, saved.PlaybackPlan, item.Tracker)) {
			saved.Skip = true
			if _, err := tx.ExecContext(ctx, `UPDATE sync_playback_plans SET plan_json = json_set(plan_json, '$.skip', json('true')) WHERE event_id = ?`, item.ID); err != nil {
				return nil, err
			}
		}
		if !saved.Skip {
			if err := reserveSavedPlaybackCursor(ctx, tx, item); err != nil {
				return nil, err
			}
		}
		return &saved.PlaybackPlan, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	observation, err := readPlaybackObservation(ctx, tx, item.ID)
	if err != nil {
		return nil, err
	}
	var cursor *model.PlaybackCursor
	value := &model.PlaybackCursor{}
	var watched sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT event_id, source_key, watched_at FROM sync_playback_cursors WHERE user_id = ? AND tracker = ? AND target_id = ?`, item.UserID, item.Tracker, targetKey).Scan(&value.EventID, &value.SourceKey, &watched)
	if err == nil {
		if watched.Valid {
			parsed, err := time.Parse(time.RFC3339Nano, watched.String)
			if err != nil {
				return nil, err
			}
			value.WatchedAt = &parsed
		}
		cursor = value
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	effectiveBefore := before
	var pending *storedPlaybackPlan
	if cursor != nil {
		var pendingJSON string
		err := tx.QueryRowContext(ctx, `SELECT plan_json FROM sync_playback_plans WHERE event_id = ? AND applied = 0 AND json_extract(plan_json, '$.skip') = 0`, cursor.EventID).Scan(&pendingJSON)
		if err == nil {
			var saved storedPlaybackPlan
			if err := json.Unmarshal([]byte(pendingJSON), &saved); err != nil {
				return nil, err
			}
			if err := loadPlaybackBaseline(ctx, tx, cursor.EventID, &saved); err != nil {
				return nil, err
			}
			if saved.Before != nil && playbackPlanCompatible(before, *saved.Before, saved.PlaybackPlan, item.Tracker) {
				pending = &saved
				effectiveBefore = projectPlaybackPlan(before, saved.PlaybackPlan)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if pending == nil && before.Exists && (before.Progress > 1 || strings.EqualFold(before.Status, "COMPLETED")) && item.EpisodeNumber > 1 && item.EpisodeNumber <= before.Progress && observation != nil && !observation.Historical {
		var autoRewatch int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT auto_rewatch FROM user_sync_settings WHERE user_id = ?), 1)`, item.UserID).Scan(&autoRewatch); err != nil {
			return nil, err
		}
		if autoRewatch != 0 {
			var ep1Pending bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM sync_outbox o
				WHERE o.user_id = ? AND o.tracker = ? AND o.media_type = ? AND o.media_item_id = ?
				AND o.id <> ? AND o.episode_number = 1 AND o.status IN ('pending', 'processing', 'failed', 'dead')
				AND NOT EXISTS(SELECT 1 FROM sync_playback_plans p WHERE p.event_id = o.id AND p.applied = 1)
			)`, item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.ID).Scan(&ep1Pending)
			if err != nil {
				return nil, err
			}
			if ep1Pending {
				effectiveBefore.Status = "REPEATING"
				effectiveBefore.Progress = 1
				effectiveBefore.Rewatching = true
			}
		}
	}
	plan, err := build(observation, cursor, effectiveBefore)
	if err != nil {
		return nil, err
	}
	// A higher confirmed chapter from an unknown legacy cycle warrants a
	// remote check. Only an active reread authorizes reviving lower progress.
	if !plan.Skip && strings.HasPrefix(item.IdempotencyKey, "reading-v2:initial:") && !before.Rewatching && !strings.EqualFold(before.Status, "REPEATING") && !plan.NewCycle {
		var higher bool
		args := []any{item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.EpisodeNumber}
		where := ` WHERE user_id=? AND tracker=? AND media_type=? AND media_item_id=? AND status='completed' AND episode_number>?`
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_outbox`+where+` UNION ALL SELECT 1 FROM sync_timeline`+where+`)`, append(args, args...)...).Scan(&higher); err != nil {
			return nil, err
		}
		if higher {
			plan.SkipReason = "Historical progress is higher and the tracker has no active reread"
			plan.Skip = true
		}
	}
	if !plan.Skip && model.ReadingWorkKey(item.IdempotencyKey) != "" && !strings.HasPrefix(item.IdempotencyKey, "reading-v2:initial:") && observation == nil && item.EpisodeNumber-before.Progress > 1 {
		_, rest, _ := strings.Cut(item.IdempotencyKey, "reading-v2:")
		epoch, _, _ := strings.Cut(rest, ":")
		var earlier bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_timeline e JOIN sync_timeline boundary ON boundary.id=?
        WHERE e.user_id=? AND e.tracker=? AND e.media_type=? AND e.media_item_id=? AND e.status='completed' AND e.episode_number=?
        AND julianday(e.created_at)<=julianday(boundary.updated_at))`, epoch, item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.EpisodeNumber).Scan(&earlier)
		if err != nil {
			return nil, err
		}
		if earlier {
			plan.Skip = true
			plan.SkipReason = "Undated progress matches an earlier read before the manual correction; confirm the chapter in Library or send read_at"
		}
	}
	if !plan.Skip && pending != nil {
		inheritPlaybackFields(&plan, pending.PlaybackPlan)
	}
	if plan.Progress < 0 || plan.Repeats != nil && *plan.Repeats < 0 {
		return nil, errors.New("playback plan contains negative progress or repeats")
	}
	data, err := json.Marshal(storedPlaybackPlan{PlaybackPlan: plan, Version: 2, Before: &before})
	if err != nil {
		return nil, err
	}
	sourceKey := ""
	var occurred any
	if observation != nil {
		sourceKey = observation.SourceKey
		if observation.WatchedAt != nil {
			occurred = observation.WatchedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_playback_plans(event_id, user_id, tracker, target_id, source_key, watched_at, plan_json) VALUES (?, ?, ?, ?, ?, ?, ?)`, item.ID, item.UserID, item.Tracker, targetKey, sourceKey, occurred, string(data)); err != nil {
		return nil, err
	}
	if !plan.Skip && observation != nil && observation.SourceKey != "" && observation.WatchedAt != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_playback_cursors(user_id, tracker, target_id, event_id, source_key, watched_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(user_id, tracker, target_id) DO UPDATE SET event_id = excluded.event_id, source_key = excluded.source_key, watched_at = excluded.watched_at`,
			item.UserID, item.Tracker, targetKey, item.ID, sourceKey, occurred); err != nil {
			return nil, err
		}
	}
	return &plan, tx.Commit()
}

func reserveSavedPlaybackCursor(ctx context.Context, tx *sql.Tx, item *model.OutboxItem) error {
	observation, err := readPlaybackObservation(ctx, tx, item.ID)
	if err != nil || observation == nil || observation.WatchedAt == nil {
		return err
	}
	var watched sql.NullString
	targetKey := playbackTarget(item)
	err = tx.QueryRowContext(ctx, `SELECT watched_at FROM sync_playback_cursors WHERE user_id = ? AND tracker = ? AND target_id = ?`, item.UserID, item.Tracker, targetKey).Scan(&watched)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if watched.Valid {
		previous, err := time.Parse(time.RFC3339Nano, watched.String)
		if err != nil {
			return err
		}
		if !observation.WatchedAt.After(previous) {
			return nil
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_playback_cursors(user_id, tracker, target_id, event_id, source_key, watched_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, tracker, target_id) DO UPDATE SET event_id = excluded.event_id, source_key = excluded.source_key, watched_at = excluded.watched_at`,
		item.UserID, item.Tracker, targetKey, item.ID, observation.SourceKey, observation.WatchedAt.UTC().Format(time.RFC3339Nano))
	return err
}

// CopyPlaybackPlanForResync preserves the exact result of an explicit replay,
// including fields inherited from failed earlier episodes. Its cursor is only
// reserved when the queued task is actually prepared for dispatch.
func (d *DB) CopyPlaybackPlanForResync(ctx context.Context, originalID, newID string) error {
	if originalID == "" || newID == "" || originalID == newID {
		return errors.New("playback replay needs distinct event IDs")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var userID, tracker, targetID, sourceKey, encoded string
	var watched sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT user_id, tracker, target_id, source_key, watched_at, plan_json FROM sync_playback_plans WHERE event_id = ?`, originalID).Scan(&userID, &tracker, &targetID, &sourceKey, &watched, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var newer bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_playback_plans replacement
		JOIN sync_playback_plans original ON original.event_id = ?
		WHERE replacement.user_id = original.user_id AND replacement.tracker = original.tracker AND replacement.target_id = original.target_id
		AND replacement.rowid > original.rowid AND json_extract(replacement.plan_json, '$.skip') = 0)`, originalID).Scan(&newer)
	if err != nil {
		return err
	}
	if newer {
		return ErrPlaybackPlanConflict
	}
	var saved storedPlaybackPlan
	if err := json.Unmarshal([]byte(encoded), &saved); err != nil {
		return err
	}
	if err := loadPlaybackBaseline(ctx, tx, originalID, &saved); err != nil {
		return err
	}
	if saved.Before == nil {
		return ErrPlaybackPlanConflict
	}
	saved.Skip = false
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_playback_plans(event_id, user_id, tracker, target_id, source_key, watched_at, plan_json) VALUES (?, ?, ?, ?, ?, ?, ?)`, newID, userID, tracker, targetID, sourceKey, watched, string(data))
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) DiscardPlaybackPlan(ctx context.Context, eventID string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM sync_playback_plans WHERE event_id = ? AND applied = 0`, eventID)
	return err
}

func loadPlaybackBaseline(ctx context.Context, tx *sql.Tx, eventID string, plan *storedPlaybackPlan) error {
	if plan.Version == 0 && !plan.SkipProgress {
		// Older reading adapters sent the queued volume alongside the chapter.
		var volume sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT volume_number FROM (
			SELECT volume_number, media_type FROM sync_outbox WHERE id=?
			UNION ALL SELECT volume_number, media_type FROM sync_timeline WHERE id=?)
			WHERE media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter') LIMIT 1`, eventID, eventID).Scan(&volume)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if volume.Valid && volume.Int64 > 0 {
			value := int(volume.Int64)
			plan.Volume = &value
		}
		plan.Version = 2
	}
	if plan.Before != nil {
		return nil
	}
	// Compatibility with plans written before their baseline was embedded.
	var encoded string
	err := tx.QueryRowContext(ctx, `SELECT before_state FROM sync_undo_snapshots WHERE event_id = ?`, eventID).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(encoded), &plan.Before)
}

func projectPlaybackPlan(before TrackerState, plan model.PlaybackPlan) TrackerState {
	after := before
	after.Exists, after.Status, after.Progress = true, plan.Status, plan.Progress
	if plan.Volume != nil {
		after.Volumes = *plan.Volume
	}
	if plan.StartedAt != nil {
		after.StartedAt = plan.StartedAt
	}
	if plan.FinishedAt != nil {
		after.FinishedAt = plan.FinishedAt
	}
	if plan.Repeats != nil {
		after.Repeats = *plan.Repeats
	}
	if plan.Rewatching != nil {
		after.Rewatching = *plan.Rewatching
	}
	return after
}

func inheritPlaybackFields(plan *model.PlaybackPlan, previous model.PlaybackPlan) {
	if plan.StartedAt == nil {
		plan.StartedAt = previous.StartedAt
	}
	if plan.FinishedAt == nil {
		plan.FinishedAt = previous.FinishedAt
	}
	if plan.Repeats == nil {
		plan.Repeats = previous.Repeats
	}
	if plan.Rewatching == nil {
		plan.Rewatching = previous.Rewatching
	}
}

func playbackStatus(state TrackerState) string {
	switch strings.ToUpper(state.Status) {
	case "WATCHING", "READING", "CURRENT":
		if state.Rewatching {
			return "REPEATING"
		}
		return "CURRENT"
	case "ON_HOLD", "HOLD", "PAUSED":
		return "PAUSED"
	case "PLAN_TO_WATCH", "PLAN_TO_READ", "PLANTOWATCH", "PLANNING":
		return "PLANNING"
	default:
		return strings.ToUpper(state.Status)
	}
}

// A timed-out mutation may have applied all or some fields. Retrying the same
// absolute values is safe only while every field still matches its old or new
// value. A subsequent manual change must not be overwritten by an old retry.
func playbackPlanCompatible(current, before TrackerState, plan model.PlaybackPlan, tracker string) bool {
	if !current.Exists {
		return !before.Exists
	}
	after := projectPlaybackPlan(before, plan)
	statusOf := playbackStatus
	if tracker == "mal" || tracker == "myanimelist" {
		// MAL stores status and is_rewatching separately; either field may
		// still have its old value after an uncertain/partial response.
		statusOf = func(state TrackerState) string {
			state.Rewatching = false
			if strings.EqualFold(state.Status, "REPEATING") {
				state.Status = "CURRENT"
			}
			return playbackStatus(state)
		}
	}
	status := statusOf(current)
	if status != statusOf(before) && status != statusOf(after) {
		return false
	}
	if plan.Volume != nil && current.Volumes != before.Volumes && current.Volumes != *plan.Volume {
		return false
	}
	if current.Progress != before.Progress && current.Progress != after.Progress {
		return false
	}
	date := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	if plan.StartedAt != nil && date(current.StartedAt) != date(before.StartedAt) && date(current.StartedAt) != date(after.StartedAt) {
		return false
	}
	if plan.FinishedAt != nil && date(current.FinishedAt) != date(before.FinishedAt) && date(current.FinishedAt) != date(after.FinishedAt) {
		return false
	}
	if plan.Repeats != nil && current.Repeats != before.Repeats && current.Repeats != after.Repeats {
		return false
	}
	if plan.Rewatching != nil && current.Rewatching != before.Rewatching && current.Rewatching != after.Rewatching {
		return false
	}
	return true
}

// SupersedePlaybackPlans records a later explicit library edit, including an
// edit that intentionally restores the exact baseline of a failed write.
func (d *DB) SupersedePlaybackPlans(ctx context.Context, userID, tracker, targetID string, reading ...bool) error {
	if tracker == "mal" {
		tracker = "myanimelist"
	}
	if len(reading) > 0 && reading[0] {
		targetID = "manga:" + targetID
	}
	_, err := d.db.ExecContext(ctx, `UPDATE sync_playback_plans SET plan_json = json_set(plan_json, '$.skip', json('true'))
		WHERE user_id = ? AND (tracker = ? OR (? = 'myanimelist' AND tracker = 'mal')) AND target_id = ?`, userID, tracker, tracker, targetID)
	return err
}

// RewindPlaybackCursorTx releases an undone occurrence within the undo
// transaction. A subsequent explicit resync can reuse its original timestamp.
func (d *DB) RewindPlaybackCursorTx(ctx context.Context, tx *sql.Tx, eventID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sync_playback_plans SET plan_json = json_set(plan_json, '$.skip', json('true')) WHERE event_id = ?`, eventID); err != nil {
		return err
	}
	var userID, tracker, targetID string
	err := tx.QueryRowContext(ctx, `SELECT user_id, tracker, target_id FROM sync_playback_cursors WHERE event_id = ?`, eventID).Scan(&userID, &tracker, &targetID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var previousID, sourceKey string
	var watched sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT p.event_id, p.source_key, p.watched_at FROM sync_playback_plans p
		LEFT JOIN sync_undo_snapshots u ON u.event_id = p.event_id
		WHERE p.user_id = ? AND p.tracker = ? AND p.target_id = ? AND p.applied = 1
		AND json_extract(p.plan_json, '$.skip') = 0 AND p.source_key <> '' AND p.watched_at IS NOT NULL
		AND u.undone_at IS NULL ORDER BY p.rowid DESC LIMIT 1`, userID, tracker, targetID).Scan(&previousID, &sourceKey, &watched)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `DELETE FROM sync_playback_cursors WHERE event_id = ?`, eventID)
		return err
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sync_playback_cursors SET event_id = ?, source_key = ?, watched_at = ? WHERE event_id = ?`, previousID, sourceKey, watched, eventID)
	return err
}

// RestoreLibraryPlaybackFields restores only fields touched by the undone
// playback, and only while the local entry still reflects that playback.
func (d *DB) RestoreLibraryPlaybackFields(ctx context.Context, userID, eventID string, restoredFrom ...TrackerState) error {
	snapshot, err := d.GetUndoSnapshot(ctx, eventID)
	if err != nil || snapshot == nil {
		return err
	}
	provider, rawID, ok := strings.Cut(snapshot.TargetMediaID, ":")
	column := ""
	switch provider {
	case "anilist":
		column = "anilist_id"
	case "mal":
		column = "mal_id"
	default:
		return nil
	}
	if !ok || rawID == "" {
		return nil
	}
	item, err := d.GetOutboxItemByID(ctx, eventID)
	if err != nil || item == nil {
		return err
	}
	mediaScope := "media_type = 'anime'"
	if model.IsReadingMediaType(item.MediaType) {
		mediaScope = readingLibraryClassSQL(item.MediaType)
	} else if item.MediaType == "plan_manga" {
		mediaScope = "media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')"
	}
	before, after := snapshot.Before, snapshot.After
	if len(restoredFrom) > 0 {
		after = restoredFrom[0]
		after.PlaybackFields = snapshot.After.PlaybackFields
	}
	if !before.Exists {
		before.Status = "PLANNING"
	}
	fields := make(map[string]bool)
	for _, name := range after.PlaybackFields {
		fields[name] = true
	}
	date := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	_, err = d.db.ExecContext(ctx, `UPDATE library_entries SET status = ?, progress = ?,
		started_at = CASE WHEN ? AND COALESCE(started_at, '') = ? THEN NULLIF(?, '') ELSE started_at END,
		finished_at = CASE WHEN ? AND COALESCE(finished_at, '') = ? THEN NULLIF(?, '') ELSE finished_at END,
		repeats = CASE WHEN ? AND repeats = ? THEN ? ELSE repeats END,
		rewatching = CASE WHEN ? AND rewatching = ? THEN ? ELSE rewatching END, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ? AND `+column+` = ? AND `+mediaScope+` AND status = ? AND progress = ?`,
		playbackStatus(before), before.Progress,
		fields["started_at"] && date(before.StartedAt) != date(after.StartedAt), date(after.StartedAt), before.StartedAt,
		fields["finished_at"] && date(before.FinishedAt) != date(after.FinishedAt), date(after.FinishedAt), before.FinishedAt,
		fields["repeats"] && before.Repeats != after.Repeats, after.Repeats, before.Repeats,
		fields["rewatching"] && before.Rewatching != after.Rewatching, after.Rewatching, before.Rewatching,
		userID, rawID, playbackStatus(after), after.Progress)
	return err
}

func (d *DB) GetPlaybackPlan(ctx context.Context, eventID string) (*model.PlaybackPlan, error) {
	var encoded string
	err := d.db.QueryRowContext(ctx, `SELECT plan_json FROM sync_playback_plans WHERE event_id = ?`, eventID).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var plan model.PlaybackPlan
	if err := json.Unmarshal([]byte(encoded), &plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

// A delayed older task cannot replace a newer cycle or playback occurrence.
func (d *DB) IsPlaybackPlanCurrent(ctx context.Context, eventID string) (bool, error) {
	var newer bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_playback_plans replacement
		JOIN sync_playback_plans current ON current.event_id = ?
		WHERE replacement.user_id = current.user_id AND replacement.tracker = current.tracker AND replacement.target_id = current.target_id
		AND replacement.rowid > current.rowid AND json_extract(replacement.plan_json, '$.skip') = 0)`, eventID).Scan(&newer)
	if err != nil {
		return false, err
	}
	var exists bool
	err = d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_playback_plans WHERE event_id = ? AND json_extract(plan_json, '$.skip') = 0)`, eventID).Scan(&exists)
	return exists && !newer, err
}

func (d *DB) ConfirmPlaybackPlan(ctx context.Context, eventID string) error {
	result, err := d.db.ExecContext(ctx, `UPDATE sync_playback_plans SET applied = 1 WHERE event_id = ?`, eventID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("playback plan not found")
	}
	return nil
}

// ApplyLibraryPlaybackPlan bypasses normal ingestion's monotonic upsert only
// for the exact, current playback plan confirmed by its dispatcher.
func (d *DB) ApplyLibraryPlaybackPlan(ctx context.Context, userID, libraryID, eventID string) error {
	current, err := d.IsPlaybackPlanCurrent(ctx, eventID)
	if err != nil || !current {
		return err
	}
	plan, err := d.GetPlaybackPlan(ctx, eventID)
	if err != nil {
		return err
	}
	if plan == nil || plan.Skip {
		return nil
	}
	_, err = d.db.ExecContext(ctx, `UPDATE library_entries SET status = ?, progress = ?,
		started_at = CASE WHEN ? THEN NULLIF(?, '') ELSE started_at END,
		finished_at = CASE WHEN ? THEN NULLIF(?, '') ELSE finished_at END,
		repeats = CASE WHEN ? THEN ? ELSE repeats END,
		rewatching = CASE WHEN ? THEN ? ELSE rewatching END,
		updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ? AND id = ? AND EXISTS(SELECT 1 FROM sync_playback_plans WHERE event_id = ? AND user_id = ? AND applied = 1)`,
		plan.Status, plan.Progress, plan.StartedAt != nil, plan.StartedAt, plan.FinishedAt != nil, plan.FinishedAt,
		plan.Repeats != nil, plan.Repeats, plan.Rewatching != nil, plan.Rewatching, userID, libraryID, eventID, userID)
	return err
}
