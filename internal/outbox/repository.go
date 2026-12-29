package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// Repository manages database persistence for the Outbox queue and DLQ.
type Repository struct {
	db             *sql.DB
	mu             sync.Mutex
	aliasesMu      sync.RWMutex
	trackerAliases map[string]string
	resolveTracker func(string) (string, bool)
}

// NewRepository creates an Outbox repository instance wrapping a SQL DB.
func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// SetTrackerResolver configures canonical tracker ID resolution and alias mappings
// for queue serialization, deduplication, and backoff checks.
func (r *Repository) SetTrackerResolver(resolve func(string) (string, bool), aliases map[string]string) {
	if r == nil {
		return
	}
	r.aliasesMu.Lock()
	defer r.aliasesMu.Unlock()
	r.resolveTracker = resolve
	if len(aliases) > 0 {
		copied := make(map[string]string, len(aliases))
		for k, v := range aliases {
			alias := strings.ToLower(strings.TrimSpace(k))
			canonical := strings.ToLower(strings.TrimSpace(v))
			if alias != "" && canonical != "" {
				copied[alias] = canonical
			}
		}
		r.trackerAliases = copied
	} else {
		r.trackerAliases = nil
	}
}

func (r *Repository) aliasesCopy() map[string]string {
	if r == nil {
		return nil
	}
	r.aliasesMu.RLock()
	defer r.aliasesMu.RUnlock()
	if len(r.trackerAliases) == 0 {
		return nil
	}
	copied := make(map[string]string, len(r.trackerAliases))
	for k, v := range r.trackerAliases {
		copied[k] = v
	}
	return copied
}

func (r *Repository) canonicalTracker(tracker string) string {
	norm := strings.ToLower(strings.TrimSpace(tracker))
	if norm == "" {
		return ""
	}
	if r != nil {
		r.aliasesMu.RLock()
		resolve := r.resolveTracker
		aliasTarget := r.trackerAliases[norm]
		r.aliasesMu.RUnlock()
		if resolve != nil {
			if canonical, ok := resolve(norm); ok && strings.TrimSpace(canonical) != "" {
				return strings.ToLower(strings.TrimSpace(canonical))
			}
		}
		if aliasTarget != "" {
			return aliasTarget
		}
	}
	if norm == "mal" {
		return "myanimelist"
	}
	return norm
}

func (r *Repository) trackerCanonicalExpr(col string) string {
	return canonicalTrackerExpr(col, r.aliasesCopy())
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(CanonicalTimestampLayout)
}

func formatNullableTimestamp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTimestamp(*t)
}

// PruneByStatus removes terminal outbox entries older than the retention cutoff.
// Completed, superseded, and dead entries are eligible; active and review items are preserved.
func (r *Repository) PruneByStatus(ctx context.Context, userID, status string, before time.Time) (int64, error) {
	if status != "completed" && status != "dead" {
		return 0, fmt.Errorf("outbox: refusing to prune non-terminal status %q", status)
	}
	cutoff := formatTimestamp(before)
	var result sql.Result
	var err error
	if status == "completed" {
		result, err = r.db.ExecContext(ctx, `DELETE FROM sync_outbox WHERE user_id = ? AND status IN ('completed','superseded') AND `+sqlTimestampNanoUTC("updated_at")+` < ?`, userID, cutoff)
	} else {
		result, err = r.db.ExecContext(ctx, `DELETE FROM sync_outbox WHERE user_id = ? AND status = ? AND `+sqlTimestampNanoUTC("updated_at")+` < ?`, userID, status, cutoff)
	}
	if err != nil {
		return 0, fmt.Errorf("outbox: prune %s items: %w", status, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("outbox: count pruned %s items: %w", status, err)
	}
	return count, nil
}

// Enqueue inserts a new transactional outbox item with idempotency and coalescing.
func (r *Repository) Enqueue(ctx context.Context, item *model.OutboxItem) error {
	_, err := r.EnqueueWithResult(ctx, item)
	return err
}

// EnqueueWithResult reports whether durable work was inserted or updated.
// An idempotent duplicate is successful but must not be reported as queued.
func (r *Repository) EnqueueWithResult(ctx context.Context, item *model.OutboxItem) (queued bool, enqueueErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if item.ID == "" {
		item.ID = uuid.NewString()
	}
	requestID := item.ID
	defer func() {
		if queued {
			return
		}
		_, _ = r.db.ExecContext(ctx, `DELETE FROM sync_playback_observations WHERE event_id = ?
			AND NOT EXISTS(SELECT 1 FROM sync_outbox WHERE id = ?)
			AND NOT EXISTS(SELECT 1 FROM sync_timeline WHERE id = ?)`, requestID, requestID, requestID)
	}()
	if item.MaxRetries <= 0 {
		item.MaxRetries = 5
	}
	if item.Status == "" {
		item.Status = "pending"
	}
	item.Tracker = r.canonicalTracker(item.Tracker)
	now := time.Now().UTC()
	nowStr := formatTimestamp(now)
	item.CreatedAt = now
	item.UpdatedAt = now
	if strings.HasPrefix(item.IdempotencyKey, model.DirectVideoOccurrencePrefix) {
		var priorWork, priorReceivedAt string
		var priorYear int
		identityErr := r.db.QueryRowContext(ctx, `SELECT source_work_id,source_year,received_at FROM sync_video_occurrences WHERE idempotency_key=? AND user_id=?`, item.IdempotencyKey, item.UserID).Scan(&priorWork, &priorYear, &priorReceivedAt)
		if identityErr != nil && !errors.Is(identityErr, sql.ErrNoRows) {
			return false, identityErr
		}
		if identityErr == nil && item.OccurrenceWorkID != "" && (priorWork != item.OccurrenceWorkID || priorYear != item.Year) {
			return false, ErrOccurrenceConflict
		}
		if identityErr == nil && item.OccurrenceWorkID != "" {
			// Concurrent requests can both see no prior occurrence before enqueue;
			// the first committed receipt is authoritative for every destination.
			if _, err := r.db.ExecContext(ctx, `UPDATE sync_playback_observations SET watched_at=? WHERE event_id=?`, priorReceivedAt, item.ID); err != nil {
				return false, err
			}
		}
		var priorID, priorType, priorTitle string
		var priorSeason, priorEpisode int
		err := r.db.QueryRowContext(ctx, `SELECT id,media_type,series_title,season_number,episode_number FROM sync_outbox WHERE user_id=? AND idempotency_key=?
			UNION ALL SELECT id,media_type,series_title,season_number,episode_number FROM sync_timeline WHERE user_id=? AND idempotency_key=? LIMIT 1`, item.UserID, item.IdempotencyKey, item.UserID, item.IdempotencyKey).Scan(&priorID, &priorType, &priorTitle, &priorSeason, &priorEpisode)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil {
			var priorFormat string
			formatErr := r.db.QueryRowContext(ctx, `SELECT video_format FROM sync_video_formats WHERE event_id=?`, priorID).Scan(&priorFormat)
			if formatErr != nil && !errors.Is(formatErr, sql.ErrNoRows) {
				return false, formatErr
			}
			if !strings.EqualFold(priorType, item.MediaType) || !strings.EqualFold(strings.TrimSpace(priorTitle), strings.TrimSpace(item.SeriesTitle)) || priorSeason != item.SeasonNumber || priorEpisode != item.EpisodeNumber || (item.VideoFormat != "" && priorFormat != "" && priorFormat != item.VideoFormat) {
				return false, ErrOccurrenceConflict
			}
		}
	}
	trackerExpr := r.trackerCanonicalExpr("tracker")
	originalKey := item.IdempotencyKey
	if key, err := r.legacyReadingKey(ctx, item); err != nil {
		return false, err
	} else if key != "" {
		item.IdempotencyKey = key
	}
	if strings.HasPrefix(item.IdempotencyKey, model.DirectVideoKeyPrefix) && !strings.HasPrefix(item.IdempotencyKey, model.DirectVideoOccurrencePrefix) {
		// Older direct requests used the display title as their key. Reuse
		// their receipt only when the saved source identifies the same work.
		legacy := GenerateIdempotencyKey(item.UserID, item.MediaType, item.SeriesTitle, item.SeasonNumber, item.EpisodeNumber)
		where := " WHERE idempotency_key=? AND user_id=? AND " + trackerExpr + "=? AND media_item_id=?"
		args := []any{legacy, item.UserID, item.Tracker, item.MediaItemID}
		var found bool
		if err := r.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sync_outbox"+where+" UNION ALL SELECT 1 FROM sync_timeline"+where+")", append(args, args...)...).Scan(&found); err != nil {
			return false, err
		}
		if found {
			item.IdempotencyKey = legacy
		}
	}
	var suppressed int
	if err := r.db.QueryRowContext(ctx, `SELECT 1 FROM sync_undo_suppressions WHERE user_id = ? AND `+trackerExpr+` = ? AND idempotency_key = ?`,
		item.UserID, item.Tracker, item.IdempotencyKey).Scan(&suppressed); err == nil {
		return false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("outbox: check undone event: %w", err)
	}

	// A failed task remains the same playback event until the user explicitly
	// retries or dismisses it. Repeated poll scans must not create another DLQ row.
	checkQuery := `
		SELECT id, status, episode_number
		FROM sync_outbox
		WHERE idempotency_key = ? AND ` + trackerExpr + ` = ?
		ORDER BY CASE WHEN status = 'dead' THEN 1 ELSE 0 END, ` + sqlTimestampNanoUTC("updated_at") + ` DESC
		LIMIT 1
	`
	var existingID, existingStatus string
	var existingEp int
	err := r.db.QueryRowContext(ctx, checkQuery, item.IdempotencyKey, item.Tracker).Scan(&existingID, &existingStatus, &existingEp)
	if err == nil {
		// Existing active task found
		if existingStatus == "superseded" && item.Status == "pending" && model.ReadingFormatClass(item.MediaType) != "" {
			item.IdempotencyKey = originalKey
			return r.recheckSupersededReading(ctx, existingID, item, nowStr)
		}
		if existingStatus == "simulated" {
			// A dry-run must not permanently consume this idempotency key. A later
			// webhook or scan after dry-run is disabled can enqueue the real write.
			tx, err := r.db.BeginTx(ctx, nil)
			if err != nil {
				return false, err
			}
			defer tx.Rollback()
			_, err = tx.ExecContext(ctx, `
				UPDATE sync_outbox
				SET tracker = ?, media_type = ?, media_item_id = ?, target_media_id = ?, series_title = ?, year = ?,
				    season_number = ?, episode_number = ?, completion_check_required = ?, season_fully_watched = ?, volume_number = ?, status = 'pending',
				    retry_count = 0, max_retries = ?, last_error = NULL, next_retry_at = NULL, updated_at = ?
				WHERE id = ?`,
				item.Tracker, item.MediaType, item.MediaItemID, item.TargetMediaID, item.SeriesTitle, item.Year,
				item.SeasonNumber, item.EpisodeNumber, boolToInt(item.CompletionCheckRequired), boolToInt(item.SeasonFullyWatched), item.VolumeNumber, item.MaxRetries, nowStr, existingID)
			if err != nil {
				return false, err
			}
			if item.VideoFormat != "" {
				if item.VideoFormat != "movie" && item.VideoFormat != "series" {
					return false, fmt.Errorf("outbox: invalid video format %q", item.VideoFormat)
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO sync_video_formats(event_id, video_format) VALUES (?, ?) ON CONFLICT(event_id) DO UPDATE SET video_format=excluded.video_format`, existingID, item.VideoFormat); err != nil {
					return false, err
				}
			}
			if err := migratePlaybackObservationTx(ctx, tx, requestID, existingID); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			item.ID = existingID
			return true, nil
		}
		if existingStatus == "pending" && item.EpisodeNumber > existingEp {
			// Coalesce: advance progress in-place without adding duplicate tasks
			tx, err := r.db.BeginTx(ctx, nil)
			if err != nil {
				return false, err
			}
			defer tx.Rollback()
			updateQuery := `UPDATE sync_outbox
				SET episode_number = MAX(episode_number, ?),
				    completion_check_required = MAX(completion_check_required, ?),
				    season_fully_watched = CASE WHEN ? = 1 THEN ? ELSE season_fully_watched END,
				    updated_at = ? WHERE id = ?`
			if _, err := tx.ExecContext(ctx, updateQuery, item.EpisodeNumber, boolToInt(item.CompletionCheckRequired), boolToInt(item.CompletionCheckRequired), boolToInt(item.SeasonFullyWatched), nowStr, existingID); err != nil {
				return false, err
			}
			if err := migratePlaybackObservationTx(ctx, tx, requestID, existingID); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			item.ID = existingID
			return true, nil
		}
		// Already queued, processing, or completed - idempotent ignore
		return false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("outbox: check idempotency: %w", err)
	}
	var archived int
	err = r.db.QueryRowContext(ctx, `SELECT 1 FROM sync_timeline WHERE user_id = ? AND `+trackerExpr+` = ? AND idempotency_key = ? AND status <> 'undone' LIMIT 1`, item.UserID, item.Tracker, item.IdempotencyKey).Scan(&archived)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("outbox: check archived idempotency: %w", err)
	}
	observation, err := r.hasPlaybackObservation(ctx, item.ID)
	if err != nil {
		return false, err
	}
	if item.Status == "pending" && model.ReadingWorkKey(item.IdempotencyKey) == "" {
		covered, err := r.HasHigherProgress(ctx, item)
		if err != nil {
			return false, fmt.Errorf("outbox: check destination progress: %w", err)
		}
		if covered {
			return false, nil
		}
	}
	if groupSQL, groupArgs, ok := progressGroup(item); !observation && ok && item.Status == "pending" && !strings.HasPrefix(item.IdempotencyKey, "reading-v2:") {
		var pendingID string
		query := `SELECT id FROM sync_outbox WHERE user_id = ? AND ` + trackerExpr + ` = ? AND status = 'pending' AND retry_count = 0 AND ` + groupSQL + `
			AND (idempotency_key LIKE ?) = ? AND NOT EXISTS(SELECT 1 FROM sync_playback_observations observation WHERE observation.event_id = sync_outbox.id AND observation.source_key != '') ORDER BY ` + sqlTimestampNanoUTC("updated_at") + ` DESC LIMIT 1`
		args := append([]any{item.UserID, item.Tracker}, groupArgs...)
		args = append(args, model.DirectVideoKeyPrefix+"%", strings.HasPrefix(item.IdempotencyKey, model.DirectVideoKeyPrefix))
		err := r.db.QueryRowContext(ctx, query, args...).Scan(&pendingID)
		if err == nil {
			tx, err := r.db.BeginTx(ctx, nil)
			if err != nil {
				return false, err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET episode_number = MAX(episode_number, ?),
				volume_number = CASE WHEN ? >= episode_number THEN COALESCE(?, volume_number) ELSE volume_number END,
				completion_check_required = MAX(completion_check_required, ?),
				season_fully_watched = MAX(season_fully_watched, ?), updated_at = ? WHERE id = ?`,
				item.EpisodeNumber, item.EpisodeNumber, item.VolumeNumber, boolToInt(item.CompletionCheckRequired), boolToInt(item.SeasonFullyWatched), nowStr, pendingID); err != nil {
				return false, err
			}
			if err := migratePlaybackObservationTx(ctx, tx, requestID, pendingID); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			item.ID = pendingID
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("outbox: find pending work: %w", err)
		}
	}

	insertQuery := `
		INSERT INTO sync_outbox (
			id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
			status, retry_count, max_retries, last_error, next_retry_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, insertQuery,
		item.ID, item.IdempotencyKey, item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.TargetMediaID,
		item.SeriesTitle, item.Year, item.SeasonNumber, item.EpisodeNumber, boolToInt(item.CompletionCheckRequired), boolToInt(item.SeasonFullyWatched), item.VolumeNumber,
		item.Status, item.RetryCount, item.MaxRetries, item.LastError, formatNullableTimestamp(item.NextRetryAt),
		nowStr, nowStr,
	)
	if err != nil {
		return false, fmt.Errorf("outbox: insert item: %w", err)
	}
	if err := recordReadingInput(ctx, tx, item.ID, item); err != nil {
		return false, err
	}
	if work := model.ReadingWorkKey(item.IdempotencyKey); work != "" && item.Status == "pending" {
		parts := strings.SplitN(item.IdempotencyKey, ":", 4)
		prefix := "reading-v2:" + parts[1] + ":" + work + ":%"
		// A later snapshot replaces only older unresolved snapshots of this exact
		// work, tracker and reading cycle. Preserve the receipts for deduplication.
		_, err = tx.ExecContext(ctx, `UPDATE sync_outbox SET status='superseded', last_error='replaced by newer reading snapshot', next_retry_at=NULL, updated_at=?
			WHERE user_id=? AND `+trackerExpr+`=? AND status='review' AND episode_number<? AND idempotency_key LIKE ?`,
			nowStr, item.UserID, item.Tracker, item.EpisodeNumber, prefix)
		if err != nil {
			return false, fmt.Errorf("outbox: retire older reading reviews: %w", err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE user_reviews SET status='resolved' WHERE user_id=? AND `+r.trackerCanonicalExpr("target_provider")+`=?
			AND status='pending' AND episode<? AND json_valid(source_scope) AND json_extract(source_scope,'$.idempotency_key') LIKE ?`,
			item.UserID, item.Tracker, item.EpisodeNumber, prefix)
		if err != nil {
			return false, fmt.Errorf("outbox: resolve older reading reviews: %w", err)
		}
	}
	if strings.HasPrefix(item.IdempotencyKey, model.DirectVideoOccurrencePrefix) && item.OccurrenceWorkID != "" {
		if item.OccurrenceReceivedAt.IsZero() {
			return false, errors.New("outbox: occurrence reception time is missing")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_video_occurrences(idempotency_key,user_id,source_work_id,source_year,received_at) VALUES (?,?,?,?,?) ON CONFLICT(idempotency_key) DO NOTHING`, item.IdempotencyKey, item.UserID, item.OccurrenceWorkID, item.Year, item.OccurrenceReceivedAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return false, err
		}
	}
	if item.VideoFormat != "" {
		if item.VideoFormat != "movie" && item.VideoFormat != "series" {
			return false, fmt.Errorf("outbox: invalid video format %q", item.VideoFormat)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_video_formats(event_id, video_format) VALUES (?, ?)`, item.ID, item.VideoFormat); err != nil {
			return false, fmt.Errorf("outbox: save video format: %w", err)
		}
	}
	if syncReqID := model.SyncRequestIDFromContext(ctx); syncReqID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_event_requests(event_id, request_id) VALUES (?, ?) ON CONFLICT(event_id) DO NOTHING`, item.ID, syncReqID); err != nil {
			return false, fmt.Errorf("outbox: save request id: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func migratePlaybackObservationTx(ctx context.Context, tx *sql.Tx, fromID, toID string) error {
	if fromID == "" || toID == "" || fromID == toID {
		return nil
	}
	var sourceKey string
	var watchedAt sql.NullString
	var historical int
	err := tx.QueryRowContext(ctx, `SELECT source_key, watched_at, historical FROM sync_playback_observations WHERE event_id = ?`, fromID).Scan(&sourceKey, &watchedAt, &historical)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(event_id) DO UPDATE SET
			source_key = excluded.source_key,
			watched_at = COALESCE(excluded.watched_at, sync_playback_observations.watched_at),
			historical = excluded.historical`, toID, sourceKey, watchedAt, historical); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sync_playback_observations WHERE event_id = ?`, fromID)
	return err
}

func (r *Repository) hasPlaybackObservation(ctx context.Context, eventID string) (bool, error) {
	var observed bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_playback_observations WHERE event_id = ? AND source_key != '')`, eventID).Scan(&observed)
	if err != nil {
		return false, fmt.Errorf("outbox: inspect playback observation: %w", err)
	}
	return observed, nil
}

// progressGroup identifies one tracker destination. Different media servers
// can use different source IDs for the same anime; the tracker target is the
// shared identity. Unknown targets remain separate because seasons may split.
func progressGroup(item *model.OutboxItem) (string, []any, bool) {
	if item == nil || strings.TrimSpace(item.MediaItemID) == "" {
		return "", nil, false
	}
	switch strings.ToLower(item.MediaType) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		if model.ReadingFormatClass(item.MediaType) == "novel" {
			return `media_type = 'novel' AND media_item_id = ?`, []any{item.MediaItemID}, true
		}
		if model.ReadingFormatClass(item.MediaType) == "comic" {
			return `media_type IN ('manga','manhwa','manhua','oneshot') AND media_item_id = ?`, []any{item.MediaItemID}, true
		}
		return `media_type = ? AND media_item_id = ?`, []any{item.MediaType, item.MediaItemID}, true
	case "anime":
		if item.VideoFormat == "movie" {
			return "", nil, false
		}
		if item.TargetMediaID == "" || item.TargetMediaID == "unmapped" {
			return "", nil, false
		}
		return `media_type = 'anime' AND target_media_id = ? AND season_number = ? AND NOT EXISTS (SELECT 1 FROM sync_video_formats vf WHERE vf.event_id = id AND vf.video_format = 'movie')`, []any{item.TargetMediaID, item.SeasonNumber}, true
	}
	return "", nil, false
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// MarkSimulated records that dry-run deliberately skipped tracker dispatch.
func (r *Repository) MarkSimulated(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE sync_outbox
		SET status = 'simulated', last_error = NULL, next_retry_at = NULL, updated_at = ?
		WHERE id = ?`, formatTimestamp(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("outbox: mark item simulated: %w", err)
	}
	return nil
}

// FetchPending retrieves a batch of tasks that are ready for immediate dispatch.
func (r *Repository) FetchPending(ctx context.Context, batchSize int) ([]model.OutboxItem, error) {
	return r.fetchPending(ctx, batchSize, nil)
}

// FetchReady waits briefly for another chapter or episode of the same work.
func (r *Repository) FetchReady(ctx context.Context, batchSize int, quietFor time.Duration) ([]model.OutboxItem, error) {
	cutoff := time.Now().UTC().Add(-quietFor)
	return r.fetchPending(ctx, batchSize, &cutoff)
}

// FetchReadyEligible scans ready items while skipping tasks reported as ineligible
// (such as disabled or unconfigured tracker routes), preventing batch starvation.
func (r *Repository) FetchReadyEligible(
	ctx context.Context,
	batchSize int,
	quietFor time.Duration,
	isEligible func(context.Context, *model.OutboxItem) (bool, error),
) ([]model.OutboxItem, error) {
	if batchSize <= 0 {
		return nil, nil
	}
	if isEligible == nil {
		return r.FetchReady(ctx, batchSize, quietFor)
	}
	cutoff := time.Now().UTC().Add(-quietFor)
	windowSize := batchSize * 4
	if windowSize < 100 {
		windowSize = 100
	}
	const maxScan = 10000
	var selected []model.OutboxItem
	for offset := 0; offset < maxScan && len(selected) < batchSize; offset += windowSize {
		page, err := r.fetchPendingPage(ctx, windowSize, offset, &cutoff)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for i := range page {
			ok, checkErr := isEligible(ctx, &page[i])
			if checkErr != nil || ok {
				selected = append(selected, page[i])
				if len(selected) >= batchSize {
					break
				}
			}
		}
		if len(page) < windowSize {
			break
		}
	}
	return selected, nil
}

func (r *Repository) fetchPending(ctx context.Context, batchSize int, cutoff *time.Time) ([]model.OutboxItem, error) {
	return r.fetchPendingPage(ctx, batchSize, 0, cutoff)
}

func (r *Repository) fetchPendingPage(ctx context.Context, batchSize, offset int, cutoff *time.Time) ([]model.OutboxItem, error) {
	cte := buildDispatchQueueCTE(r.aliasesCopy())
	nextRetryExpr := sqlTimestampNanoUTC("next_retry_at")
	priorNextRetryExpr := sqlTimestampNanoUTC("prior.next_retry_at")
	query := cte + `
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
		       status, retry_count, max_retries, last_error, next_retry_at,
		       created_at, updated_at
		FROM dispatch_queue current
		WHERE status = 'pending' AND (next_retry_at IS NULL OR ` + nextRetryExpr + ` <= ?)`
	nowStr := formatTimestamp(time.Now().UTC())
	args := []any{nowStr}
	if cutoff != nil {
		query += ` AND ` + settledDispatchSQL("current")
		args = append(args, formatTimestamp(*cutoff))
	}
	// A predecessor waiting in backoff still owns its place. Ready predecessors
	// can share this batch; MarkProcessing rechecks after every dispatch outcome.
	query += ` AND NOT EXISTS(SELECT 1 FROM dispatch_queue prior WHERE ` + sameDispatchDestinationSQL + ` AND
		(prior.status = 'processing' OR (` + earlierDispatchSQL + ` AND
		 (prior.dispatch_priority < current.dispatch_priority OR (prior.next_retry_at IS NOT NULL AND ` + priorNextRetryExpr + ` > ?)`
	args = append(args, nowStr)
	if cutoff != nil {
		query += ` OR NOT ` + settledDispatchSQL("prior")
		args = append(args, formatTimestamp(*cutoff))
	}
	query += `)))) ORDER BY dispatch_order ASC LIMIT ? OFFSET ?`
	args = append(args, batchSize, offset)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("outbox: fetch pending: %w", err)
	}
	defer rows.Close()

	var items []model.OutboxItem
	for rows.Next() {
		var it model.OutboxItem
		var vol sql.NullInt64
		var completionCheckRequired, seasonFullyWatched int
		var lastErr sql.NullString
		var nextRetry sql.NullTime

		if err := rows.Scan(
			&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
			&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
			&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("outbox: scan item: %w", err)
		}

		if vol.Valid {
			v := int(vol.Int64)
			it.VolumeNumber = &v
		}
		it.CompletionCheckRequired = completionCheckRequired == 1
		it.SeasonFullyWatched = seasonFullyWatched == 1
		if lastErr.Valid {
			it.LastError = &lastErr.String
		}
		if nextRetry.Valid {
			it.NextRetryAt = &nextRetry.Time
		}
		items = append(items, it)
	}

	return items, rows.Err()
}

// HasHigherProgress guards against older queued work, duplicate completed work, and out-of-order retries.
func (r *Repository) HasHigherProgress(ctx context.Context, item *model.OutboxItem) (bool, error) {
	if item.VideoFormat == "" && item.ID != "" {
		err := r.db.QueryRowContext(ctx, `SELECT video_format FROM sync_video_formats WHERE event_id=?`, item.ID).Scan(&item.VideoFormat)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if strings.HasPrefix(item.IdempotencyKey, "reading-v2:") {
		// Old completed chapters may belong to another read. The adapter checks
		// the authenticated remote state before deciding whether progress can advance.
		return r.snapshotObsolete(ctx, item)
	}
	observed, err := r.hasPlaybackObservation(ctx, item.ID)
	if err != nil {
		return false, err
	}
	if observed {
		return false, nil
	}
	groupSQL, groupArgs, ok := progressGroup(item)
	if !ok {
		return false, nil
	}
	canonicalTracker := r.canonicalTracker(item.Tracker)
	trackerExpr := r.trackerCanonicalExpr("tracker")
	args := append([]any{item.UserID, canonicalTracker}, groupArgs...)
	args = append(args, item.EpisodeNumber, item.EpisodeNumber, item.ID)
	var count int
	err = r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND `+trackerExpr+` = ? AND `+groupSQL+`
		AND (episode_number > ? OR (episode_number = ? AND status = 'completed'))
		AND id <> ? AND status IN ('pending','processing','completed')`, args...).Scan(&count)
	if err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	args = append([]any{item.UserID, canonicalTracker}, groupArgs...)
	args = append(args, item.EpisodeNumber)
	err = r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_timeline WHERE user_id = ? AND `+trackerExpr+` = ? AND `+groupSQL+`
		AND episode_number >= ? AND status = 'completed'`, args...).Scan(&count)
	return count > 0, err
}

func (r *Repository) MarkSuperseded(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE sync_outbox SET status = 'superseded', next_retry_at = NULL, updated_at = ? WHERE id = ?`, formatTimestamp(time.Now().UTC()), id)
	return err
}

// Keep a dispatched no-op and its explanation visible after queue pruning.
func (r *Repository) MarkSupersededWithReason(ctx context.Context, id string, reason error) error {
	if reason == nil {
		return errors.New("outbox: skipped dispatch needs a reason")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status='superseded',last_error=?,next_retry_at=NULL,updated_at=? WHERE id=?`, reason.Error(), formatTimestamp(time.Now().UTC()), id); err != nil {
		return err
	}
	if err := archiveTerminalEvent(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkProcessing claims the exact version fetched by the worker. A new chapter
// may have advanced a pending row after FetchReady returned it.
func (r *Repository) MarkProcessing(ctx context.Context, item *model.OutboxItem) (bool, error) {
	// Accept canonical RFC 3339, SQLite CURRENT_TIMESTAMP, and Go time.Time
	// encodings for existing/legacy rows while still rejecting an item changed
	// after FetchReady.
	cte := buildDispatchQueueCTE(r.aliasesCopy())
	canonicalUpdatedAt := formatTimestamp(item.UpdatedAt)
	query := cte + `UPDATE sync_outbox SET status = 'processing', updated_at = ?
		WHERE id = ? AND status = 'pending' AND episode_number = ?
		  AND (updated_at IN (?, ?, ?, ?) OR ` + sqlTimestampNanoUTC("updated_at") + ` = ?)
		  AND id IN (SELECT current.id FROM dispatch_queue current WHERE current.id = ?
		    AND NOT EXISTS(SELECT 1 FROM dispatch_queue prior WHERE ` + sameDispatchDestinationSQL + `
		      AND (prior.status = 'processing' OR ` + earlierDispatchSQL + `)))`
	result, err := r.db.ExecContext(ctx, query, formatTimestamp(time.Now().UTC()), item.ID, item.EpisodeNumber,
		canonicalUpdatedAt, item.UpdatedAt.UTC().Format(time.RFC3339Nano), item.UpdatedAt.UTC(),
		item.UpdatedAt.UTC().Format("2006-01-02 15:04:05"), canonicalUpdatedAt, item.ID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r *Repository) ReleaseProcessing(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE sync_outbox SET status = 'pending', updated_at = ? WHERE id = ? AND status = 'processing'`, formatTimestamp(time.Now().UTC()), id)
	return err
}

// RecoverStaleProcessing requeues tasks abandoned by a previous process.
func (r *Repository) RecoverStaleProcessing(ctx context.Context, olderThan time.Time) (int64, error) {
	nowStr := formatTimestamp(time.Now().UTC())
	result, err := r.db.ExecContext(ctx, `
		UPDATE sync_outbox
		SET status = 'pending', next_retry_at = NULL,
		    last_error = CASE WHEN COALESCE(last_error, '') = '' THEN 'Recovered after an interrupted worker run' ELSE last_error END,
		    updated_at = ?
		WHERE status = 'processing' AND `+sqlTimestampNanoUTC("updated_at")+` <= ?`, nowStr, formatTimestamp(olderThan))
	if err != nil {
		return 0, fmt.Errorf("outbox: recover stale processing items: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("outbox: count recovered processing items: %w", err)
	}
	return count, nil
}

// MarkForReview removes an item from automatic retries and marks it for user review.
func (r *Repository) MarkForReview(ctx context.Context, id string, reason error) error {
	message := "Media match requires user review"
	if reason != nil {
		message = reason.Error()
	}
	_, err := r.db.ExecContext(ctx, `UPDATE sync_outbox SET status = 'review', last_error = ?, next_retry_at = NULL, updated_at = ? WHERE id = ?`,
		message, formatTimestamp(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("outbox: mark item for review: %w", err)
	}
	return nil
}

// MarkCompleted transitions an item to 'completed'.
func (r *Repository) MarkCompleted(ctx context.Context, id string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: begin completion transaction: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status = 'completed', updated_at = ? WHERE id = ?`, formatTimestamp(time.Now().UTC()), id)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("outbox: check rows affected on completion: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("outbox: task %s not found for completion", id)
	}
	if err := archiveTerminalEvent(ctx, tx, id); err != nil {
		return err
	}
	// A confirmed manual edit or a tracker-observed reread establishes the
	// ordering fence atomically with the successful event. Archiving it later
	// cannot change the timestamp used to reject older deliveries.
	_, err = tx.ExecContext(ctx, `INSERT INTO reading_sync_boundaries(user_id,tracker,target_media_id,event_id,confirmed_at)
        SELECT t.user_id,t.tracker,t.target_media_id,t.id,t.updated_at FROM sync_timeline t
        LEFT JOIN sync_undo_snapshots s ON s.event_id=t.id
        WHERE t.id=? AND t.target_media_id<>'' AND (t.media_type='edit_manga' OR
        (t.idempotency_key LIKE 'reading-v2:%' AND json_extract(s.after_state,'$.rewatching')=1 AND
        ((t.idempotency_key LIKE 'reading-v2:initial:%' AND NOT EXISTS (SELECT 1 FROM reading_sync_boundaries b WHERE b.user_id=t.user_id AND b.tracker=t.tracker AND b.target_media_id=t.target_media_id)) OR json_extract(s.before_state,'$.progress')>json_extract(s.after_state,'$.progress'))))
        ON CONFLICT(user_id,tracker,target_media_id) DO UPDATE SET event_id=excluded.event_id,confirmed_at=excluded.confirmed_at`, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func archiveTerminalEvent(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO sync_timeline (
			id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
			series_title, year, season_number, episode_number, completion_check_required,
			season_fully_watched, volume_number, status, retry_count, max_retries,
			last_error, next_retry_at, created_at, updated_at
		)
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required,
		       season_fully_watched, volume_number, status, retry_count, max_retries,
		       last_error, next_retry_at, created_at, updated_at
		FROM sync_outbox WHERE id = ? AND (status IN ('completed', 'dead') OR status='superseded' AND COALESCE(last_error,'')<>'')
	`, id)
	if err != nil {
		return fmt.Errorf("outbox: archive terminal event %s: %w", id, err)
	}
	return nil
}

// MarkFailed records an error and calculates exponential retry or transitions to 'dead' (DLQ).
func (r *Repository) MarkFailed(ctx context.Context, id string, execErr error, backoff time.Duration) error {
	now := time.Now().UTC()
	errStr := execErr.Error()

	// Read current retry count and max retries
	var retryCount, maxRetries int
	err := r.db.QueryRowContext(ctx, "SELECT retry_count, max_retries FROM sync_outbox WHERE id = ?", id).Scan(&retryCount, &maxRetries)
	if err != nil {
		return fmt.Errorf("outbox: read retries for %s: %w", id, err)
	}

	retryCount++
	newStatus := "pending"
	var nextRetry *time.Time

	if retryCount >= maxRetries {
		newStatus = "dead" // Move to DLQ
	} else {
		t := now.Add(backoff)
		nextRetry = &t
	}

	query := `
		UPDATE sync_outbox
		SET status = ?, retry_count = ?, last_error = ?, next_retry_at = ?, updated_at = ?
		WHERE id = ?
	`
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: begin failed-dispatch transaction: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query, newStatus, retryCount, errStr, formatNullableTimestamp(nextRetry), formatTimestamp(now), id); err != nil {
		return err
	}
	if newStatus == "dead" {
		if err := archiveTerminalEvent(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MarkDead records a non-retryable dispatch failure without consuming retry attempts.
func (r *Repository) MarkDead(ctx context.Context, id string, execErr error) error {
	if execErr == nil {
		return errors.New("outbox: cannot mark item dead without an error")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: begin permanent-failure transaction: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_outbox
		SET status = 'dead', last_error = ?, next_retry_at = NULL, updated_at = ?
		WHERE id = ?`, execErr.Error(), formatTimestamp(time.Now().UTC()), id); err != nil {
		return fmt.Errorf("outbox: mark permanent failure dead for %s: %w", id, err)
	}
	if err := archiveTerminalEvent(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// GetDLQ retrieves dead-letter items for a specific user.
func (r *Repository) GetDLQ(ctx context.Context, userID string) ([]model.OutboxItem, error) {
	query := `
		SELECT id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id,
		       series_title, year, season_number, episode_number, completion_check_required, season_fully_watched, volume_number,
		       status, retry_count, max_retries, last_error, next_retry_at,
		       created_at, updated_at
		FROM sync_outbox
		WHERE status = 'dead' AND user_id = ?
		ORDER BY updated_at DESC
	`
	rows, err := r.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("outbox: get dlq: %w", err)
	}
	defer rows.Close()

	var items []model.OutboxItem
	for rows.Next() {
		var it model.OutboxItem
		var vol sql.NullInt64
		var completionCheckRequired, seasonFullyWatched int
		var lastErr sql.NullString
		var nextRetry sql.NullTime

		if err := rows.Scan(
			&it.ID, &it.IdempotencyKey, &it.UserID, &it.Tracker, &it.MediaType, &it.MediaItemID, &it.TargetMediaID,
			&it.SeriesTitle, &it.Year, &it.SeasonNumber, &it.EpisodeNumber, &completionCheckRequired, &seasonFullyWatched, &vol,
			&it.Status, &it.RetryCount, &it.MaxRetries, &lastErr, &nextRetry,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("outbox: scan dlq item: %w", err)
		}
		if vol.Valid {
			v := int(vol.Int64)
			it.VolumeNumber = &v
		}
		it.CompletionCheckRequired = completionCheckRequired == 1
		it.SeasonFullyWatched = seasonFullyWatched == 1
		if lastErr.Valid {
			it.LastError = &lastErr.String
		}
		if nextRetry.Valid {
			it.NextRetryAt = &nextRetry.Time
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// RetryDLQ resurrects a single DLQ item back to 'pending'.
func (r *Repository) RetryDLQ(ctx context.Context, id string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tracker string
	if err := tx.QueryRowContext(ctx, `SELECT tracker
		FROM sync_outbox WHERE id = ? AND status = 'dead'`, id).Scan(&tracker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	// A retry changes only the selected event. Matching titles and coordinates
	// do not prove duplicate identity: other tasks may be rewatches or other works.
	canonical := r.canonicalTracker(tracker)
	query := `
		UPDATE sync_outbox
		SET status = 'pending', tracker = ?, retry_count = 0, last_error = NULL, next_retry_at = NULL, updated_at = ?
		WHERE id = ? AND status = 'dead'
	`
	if _, err := tx.ExecContext(ctx, query, canonical, formatTimestamp(time.Now().UTC()), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_timeline WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RetryAllDLQ resurrects all DLQ items for a user.
func (r *Repository) RetryAllDLQ(ctx context.Context, userID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_timeline WHERE id IN (SELECT id FROM sync_outbox WHERE user_id = ? AND status = 'dead')`, userID); err != nil {
		return err
	}
	query := `
		UPDATE sync_outbox
		SET status = 'pending', retry_count = 0, last_error = NULL, next_retry_at = NULL, updated_at = ?
		WHERE user_id = ? AND status = 'dead'
	`
	if _, err := tx.ExecContext(ctx, query, formatTimestamp(time.Now().UTC()), userID); err != nil {
		return err
	}
	return tx.Commit()
}
