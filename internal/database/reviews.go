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
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// RejectedReviewTargets excludes decisions for this user's exact source episode
// from subsequent automatic matching. Other users and seasons are independent.
func (d *DB) RejectedReviewTargets(ctx context.Context, userID, sourceProvider, sourceID, targetProvider string, season, episode int, mediaTypes ...string) (map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT target_id, candidate_target_id,source_scope FROM user_reviews
		WHERE (user_id = ? OR user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
		AND source_provider = ? AND source_id = ? AND target_provider = ?
		AND season = ? AND episode = ? AND status = 'rejected'`,
		userID, userID, sourceProvider, sourceID, targetProvider, season, episode)
	if err != nil {
		return nil, fmt.Errorf("dango: load rejected candidates: %w", err)
	}
	defer rows.Close()
	rejected := make(map[string]bool)
	for rows.Next() {
		var target, candidate, scope string
		if err := rows.Scan(&target, &candidate, &scope); err != nil {
			return nil, fmt.Errorf("dango: scan rejected candidate: %w", err)
		}
		if len(mediaTypes) > 0 && isReadingReviewScope(scope) && readingReviewClass(scope) != model.ReadingFormatClass(mediaTypes[0]) {
			continue
		}
		if target != "" {
			rejected[target] = true
		}
		if candidate != "" {
			rejected[candidate] = true
		}
	}
	return rejected, rows.Err()
}

func migrateAutomaticIdentitiesFromOverrides(sqlDB *sql.DB) error {
	// Legacy auto-matches without explicit identity_only flag on unscoped range: mark them first.
	if _, err := sqlDB.Exec(`
		UPDATE user_overrides
		SET source_scope = substr(source_scope, 1, length(source_scope) - 1) || ',"identity_only":true}'
		WHERE source_scope IN ('{"media_type":"anime"}', '{"media_type":"show"}', '{"media_type":"movie"}')
		  AND src_start = 1 AND src_end = 2147483647 AND target_range = '1-'
	`); err != nil {
		return fmt.Errorf("dango: tag legacy automatic identities: %w", err)
	}
	rows, err := sqlDB.Query(`
		SELECT id, user_id, source_provider, source_id, source_scope, target_provider, target_id, src_start, src_end, created_at
		FROM user_overrides
		WHERE source_scope LIKE '%"identity_only":true%'`)
	if err != nil {
		return fmt.Errorf("dango: query legacy automatic identities: %w", err)
	}
	type legacyRow struct {
		id, userID, srcProv, srcID, scope, tgtProv, tgtID string
		srcStart, srcEnd                                  int
		createdAt                                         time.Time
	}
	var toMigrate []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.id, &r.userID, &r.srcProv, &r.srcID, &r.scope, &r.tgtProv, &r.tgtID, &r.srcStart, &r.srcEnd, &r.createdAt); err != nil {
			rows.Close()
			return fmt.Errorf("dango: scan legacy automatic identity: %w", err)
		}
		toMigrate = append(toMigrate, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(toMigrate) == 0 {
		return nil
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range toMigrate {
		var scope struct {
			IdentityOnly bool   `json:"identity_only"`
			MediaType    string `json:"media_type"`
			SourceSeason *int   `json:"source_season"`
		}
		if json.Unmarshal([]byte(r.scope), &scope) != nil || !scope.IdentityOnly {
			continue
		}
		season := -1
		if scope.SourceSeason != nil {
			season = *scope.SourceSeason
		}
		if !(strings.EqualFold(scope.MediaType, "anime") && season < 0) && r.tgtID != "" {
			tgtProv := strings.ToLower(strings.TrimSpace(r.tgtProv))
			if tgtProv == "myanimelist" {
				tgtProv = "mal"
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO automatic_identity_cache
				(id, user_id, source_provider, source_id, media_type, source_season, target_provider, target_id, src_start, src_end, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.id, r.userID, strings.ToLower(strings.TrimSpace(r.srcProv)), r.srcID,
				scope.MediaType, season, tgtProv, r.tgtID, r.srcStart, r.srcEnd, r.createdAt); err != nil {
				return fmt.Errorf("dango: migrate automatic identity row: %w", err)
			}
		}
		if _, err := tx.Exec(`DELETE FROM user_overrides WHERE id = ?`, r.id); err != nil {
			return fmt.Errorf("dango: remove migrated automatic identity row: %w", err)
		}
	}
	return tx.Commit()
}

// CreateReview persists a new candidate review item.
func isReadingReviewScope(scope string) bool {
	var metadata struct {
		MediaType string `json:"media_type"`
	}
	return json.Unmarshal([]byte(scope), &metadata) == nil && model.IsReadingMediaType(metadata.MediaType)
}

func readingReviewClass(scope string) string {
	var metadata struct {
		MediaType string `json:"media_type"`
	}
	_ = json.Unmarshal([]byte(scope), &metadata)
	if class := model.ReadingFormatClass(metadata.MediaType); class != "" {
		return class
	}
	return strings.ToLower(metadata.MediaType)
}

func datesMatch(d1, d2 string) bool {
	d1 = strings.TrimSpace(d1)
	d2 = strings.TrimSpace(d2)
	if d1 == d2 {
		return true
	}
	if d1 == "" || d2 == "" {
		return false
	}
	t1, err1 := time.Parse(time.RFC3339Nano, d1)
	if err1 != nil {
		t1, err1 = time.Parse(time.RFC3339, d1)
	}
	t2, err2 := time.Parse(time.RFC3339Nano, d2)
	if err2 != nil {
		t2, err2 = time.Parse(time.RFC3339, d2)
	}
	if err1 == nil && err2 == nil {
		return t1.Equal(t2)
	}
	return false
}

type reviewCandidate struct {
	id             string
	status         string
	scope          string
	obsWatchedAt   string
	scopeWatchedAt string
	obsHistorical  int
}

func (d *DB) reconcileReviewCandidate(
	ctx context.Context,
	candidate *reviewCandidate,
	rev *model.ReviewItem,
	sourceKey, idempotencyKey, incomingDate string,
	incomingHistorical bool,
) error {
	if candidate == nil {
		return nil
	}

	var scopeMap map[string]any
	if strings.TrimSpace(candidate.scope) != "" {
		if err := json.Unmarshal([]byte(candidate.scope), &scopeMap); err != nil {
			return fmt.Errorf("dango: unmarshal review scope: %w", err)
		}
	}
	if scopeMap == nil {
		scopeMap = make(map[string]any)
	}

	if sourceKey == "" {
		if existingKey, ok := scopeMap["source_key"].(string); ok {
			sourceKey = strings.TrimSpace(existingKey)
		}
	}

	isHistorical := 0
	if candidate.obsHistorical == 1 || incomingHistorical {
		isHistorical = 1
	} else if h, ok := scopeMap["historical"].(bool); ok && h {
		isHistorical = 1
	}

	effectiveDate := incomingDate
	if effectiveDate == "" {
		effectiveDate = strings.TrimSpace(candidate.obsWatchedAt)
		if effectiveDate == "" {
			effectiveDate = strings.TrimSpace(candidate.scopeWatchedAt)
		}
	}
	var watchedArg any
	if effectiveDate != "" {
		watchedArg = effectiveDate
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin tx for review reconciliation: %w", err)
	}
	defer tx.Rollback()

	if incomingDate != "" && !datesMatch(candidate.scopeWatchedAt, incomingDate) {
		scopeMap["watched_at"] = incomingDate
		if idempotencyKey != "" {
			scopeMap["idempotency_key"] = idempotencyKey
		}
		updatedBytes, err := json.Marshal(scopeMap)
		if err != nil {
			return fmt.Errorf("dango: marshal review scope: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET source_scope = ? WHERE id = ?`, string(updatedBytes), candidate.id); err != nil {
			return fmt.Errorf("dango: update user review scope: %w", err)
		}
	}

	if candidate.obsHistorical == -1 || (incomingDate != "" && !datesMatch(candidate.obsWatchedAt, incomingDate)) {
		if candidate.obsHistorical == -1 && sourceKey != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(event_id) DO UPDATE SET
					watched_at = COALESCE(excluded.watched_at, sync_playback_observations.watched_at),
					historical = CASE WHEN sync_playback_observations.historical = 0 AND excluded.historical = 1 THEN 1 ELSE sync_playback_observations.historical END`,
				candidate.id, sourceKey, watchedArg, isHistorical); err != nil {
				return fmt.Errorf("dango: reconstruct playback observation: %w", err)
			}
		} else if incomingDate != "" {
			res, err := tx.ExecContext(ctx, `
				UPDATE sync_playback_observations
				SET watched_at = ?,
				    historical = CASE WHEN historical = 0 AND ? = 1 THEN 1 ELSE historical END
				WHERE event_id = ?`,
				watchedArg, isHistorical, candidate.id)
			if err != nil {
				return fmt.Errorf("dango: update playback observation date: %w", err)
			}
			if rows, _ := res.RowsAffected(); rows == 0 && sourceKey != "" {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
					VALUES (?, ?, ?, ?)
					ON CONFLICT(event_id) DO UPDATE SET
						watched_at = excluded.watched_at,
						historical = CASE WHEN sync_playback_observations.historical = 0 AND excluded.historical = 1 THEN 1 ELSE sync_playback_observations.historical END`,
					candidate.id, sourceKey, watchedArg, isHistorical); err != nil {
					return fmt.Errorf("dango: insert playback observation: %w", err)
				}
			}
		}
	}

	const pendingLinkedTaskSubquery = `
		SELECT so.id FROM sync_outbox so
		WHERE so.user_id = ?
		  AND so.tracker = ?
		  AND (so.idempotency_key = ? OR substr(so.idempotency_key, -length(':review:' || ?)) = ':review:' || ?)
		  AND so.status = 'pending'
		  AND NOT EXISTS (SELECT 1 FROM sync_undo_snapshots WHERE event_id = so.id)`

	if watchedArg != nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_playback_observations
			SET watched_at = ?,
			    historical = CASE WHEN historical = 0 AND ? = 1 THEN 1 ELSE historical END
			WHERE event_id IN (`+pendingLinkedTaskSubquery+`)
			  AND (watched_at IS NULL OR watched_at = '')`,
			watchedArg, isHistorical, rev.UserID, rev.TargetProvider, candidate.id, candidate.id, candidate.id); err != nil {
			return fmt.Errorf("dango: propagate date to pending outbox tasks: %w", err)
		}
	}

	if sourceKey != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical)
			SELECT so.id, ?, ?, ?
			FROM sync_outbox so
			WHERE so.user_id = ?
			  AND so.tracker = ?
			  AND (so.idempotency_key = ? OR substr(so.idempotency_key, -length(':review:' || ?)) = ':review:' || ?)
			  AND so.status = 'pending'
			  AND NOT EXISTS (SELECT 1 FROM sync_undo_snapshots WHERE event_id = so.id)
			  AND NOT EXISTS (SELECT 1 FROM sync_playback_observations spo WHERE spo.event_id = so.id)`,
			sourceKey, watchedArg, isHistorical, rev.UserID, rev.TargetProvider, candidate.id, candidate.id, candidate.id); err != nil {
			return fmt.Errorf("dango: reconstruct missing observation for pending outbox tasks: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit review reconciliation: %w", err)
	}
	return nil
}

// CreateReviewRecord persists a new candidate review item or returns the existing pending item ID.
// It returns (storedID, created, error).
func (d *DB) CreateReviewRecord(ctx context.Context, rev *model.ReviewItem) (string, bool, error) {
	if rev == nil {
		return "", false, errors.New("dango: cannot create nil review")
	}
	if rev.Season < 0 {
		rev.Season = 0
	}
	if rev.Episode < 0 {
		rev.Episode = 0
	}
	var scopeMeta struct {
		SourceKey       string `json:"source_key"`
		ConnectionID    string `json:"connection_id"`
		IdempotencyKey  string `json:"idempotency_key"`
		WatchedAt       string `json:"watched_at"`
		Historical      bool   `json:"historical"`
		UntypedScrobble bool   `json:"untyped_scrobble"`
	}
	_ = json.Unmarshal([]byte(rev.SourceScope), &scopeMeta)

	var existingID, existingStatus string
	var lookupErr error
	if isReadingReviewScope(rev.SourceScope) {
		rows, err := d.db.QueryContext(ctx, `SELECT id, source_scope FROM user_reviews WHERE user_id = ? AND target_provider = ? AND series_title = ? AND source_provider = ? AND source_id = ? AND status = 'pending' ORDER BY created_at`,
			rev.UserID, rev.TargetProvider, rev.SeriesTitle, rev.SourceProvider, rev.SourceID)
		if err != nil {
			return "", false, fmt.Errorf("dango: check duplicate reading review: %w", err)
		}
		lookupErr = sql.ErrNoRows
		for rows.Next() {
			var id, scope string
			if err := rows.Scan(&id, &scope); err != nil {
				rows.Close()
				return "", false, fmt.Errorf("dango: scan duplicate reading review: %w", err)
			}
			if isReadingReviewScope(scope) && readingReviewClass(scope) == readingReviewClass(rev.SourceScope) && readingScopeCycle(scope) == readingScopeCycle(rev.SourceScope) {
				existingID, existingStatus, lookupErr = id, "pending", nil
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false, fmt.Errorf("dango: scan duplicate reading review: %w", err)
		}
		rows.Close()
	} else if scopeMeta.SourceKey != "" {
		query := `
			SELECT ur.id, ur.status, ur.source_scope,
			       COALESCE(spo.watched_at, ''),
			       COALESCE(json_extract(ur.source_scope, '$.watched_at'), ''),
			       COALESCE(spo.historical, -1)
			FROM user_reviews ur
			LEFT JOIN sync_playback_observations spo ON spo.event_id = ur.id
			WHERE ur.user_id = ?
			  AND ur.target_provider = ?
			  AND ur.source_provider = ?
			  AND ur.source_id = ?
			  AND ur.season = ?
			  AND ur.episode = ?
			  AND (
			    json_extract(ur.source_scope, '$.source_key') = ?
			    OR spo.source_key = ?
			  )`
		args := []any{
			rev.UserID, rev.TargetProvider, rev.SourceProvider, rev.SourceID,
			rev.Season, rev.Episode, scopeMeta.SourceKey, scopeMeta.SourceKey,
		}
		if scopeMeta.ConnectionID != "" {
			query += `
			  AND (
			    json_extract(ur.source_scope, '$.connection_id') = ?
			    OR json_extract(ur.source_scope, '$.connection_id') IS NULL
			    OR json_extract(ur.source_scope, '$.connection_id') = ''
			  )`
			args = append(args, scopeMeta.ConnectionID)
		}
		query += `
			ORDER BY ur.created_at DESC`

		rows, err := d.db.QueryContext(ctx, query, args...)
		if err != nil {
			return "", false, fmt.Errorf("dango: query candidate reviews: %w", err)
		}
		var candidates []reviewCandidate
		for rows.Next() {
			var c reviewCandidate
			if err := rows.Scan(&c.id, &c.status, &c.scope, &c.obsWatchedAt, &c.scopeWatchedAt, &c.obsHistorical); err != nil {
				rows.Close()
				return "", false, fmt.Errorf("dango: scan candidate review: %w", err)
			}
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false, fmt.Errorf("dango: iterate candidate reviews: %w", err)
		}
		rows.Close()

		incomingDate := strings.TrimSpace(scopeMeta.WatchedAt)
		var exactMatch *reviewCandidate
		var repairCandidate *reviewCandidate
		var enrichCandidate *reviewCandidate

		for i := range candidates {
			c := &candidates[i]
			obsDate := strings.TrimSpace(c.obsWatchedAt)
			scopeDate := strings.TrimSpace(c.scopeWatchedAt)

			if datesMatch(obsDate, incomingDate) && datesMatch(scopeDate, incomingDate) {
				exactMatch = c
				break
			}
			if incomingDate != "" && (datesMatch(obsDate, incomingDate) || datesMatch(scopeDate, incomingDate)) && repairCandidate == nil {
				repairCandidate = c
				break
			}
			if incomingDate != "" && obsDate == "" && scopeDate == "" && enrichCandidate == nil {
				enrichCandidate = c
			}
		}

		selected := exactMatch
		if selected == nil {
			selected = repairCandidate
		}
		if selected == nil {
			selected = enrichCandidate
		}
		if selected == nil && incomingDate == "" && len(candidates) > 0 {
			selected = &candidates[0]
		}

		if selected != nil {
			if err := d.reconcileReviewCandidate(ctx, selected, rev, scopeMeta.SourceKey, scopeMeta.IdempotencyKey, incomingDate, scopeMeta.Historical); err != nil {
				return "", false, err
			}
			existingID = selected.id
			existingStatus = selected.status
			lookupErr = nil
		} else {
			lookupErr = sql.ErrNoRows
		}
	} else {
		lookupErr = d.db.QueryRowContext(ctx, `
			SELECT id, status FROM user_reviews
			WHERE user_id = ?
			  AND target_provider = ?
			  AND series_title = ?
			  AND source_provider = ?
			  AND source_id = ?
			  AND season = ?
			  AND episode = ?
			  AND status = 'pending'
			LIMIT 1`,
			rev.UserID, rev.TargetProvider, rev.SeriesTitle, rev.SourceProvider, rev.SourceID,
			rev.Season, rev.Episode,
		).Scan(&existingID, &existingStatus)
	}
	if lookupErr == nil {
		if scopeMeta.UntypedScrobble {
			if _, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET source_scope=?, proposed_src_range=?, target_range=?, proposed_target_range=?
				WHERE id=? AND episode<=? AND json_extract(source_scope, '$.untyped_scrobble')=1`,
				rev.SourceScope, rev.ProposedSrcRange, rev.TargetRange, rev.ProposedTargetRange, existingID, rev.Episode); err != nil {
				return "", false, fmt.Errorf("dango: retain untyped review progress: %w", err)
			}
		}
		if isReadingReviewScope(rev.SourceScope) {
			if _, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET source_scope = CASE WHEN ? > episode THEN ? ELSE source_scope END, episode = MAX(episode, ?) WHERE id = ?`, rev.Episode, rev.SourceScope, rev.Episode, existingID); err != nil {
				return "", false, fmt.Errorf("dango: update novel review chapter: %w", err)
			}
		}
		if existingStatus == "pending" && (rev.TargetID != "" || rev.CandidateTargetID != "") {
			if _, updateErr := d.db.ExecContext(ctx, `
				UPDATE user_reviews SET
					target_id = CASE WHEN target_id = '' THEN ? ELSE target_id END,
					candidate_target_id = CASE WHEN candidate_target_id = '' THEN ? ELSE candidate_target_id END,
					target_title = CASE WHEN target_title = '' THEN ? ELSE target_title END,
					candidate_title = CASE WHEN candidate_title = '' THEN ? ELSE candidate_title END,
					candidate_year = CASE WHEN candidate_year = 0 THEN ? ELSE candidate_year END,
					confidence = CASE WHEN confidence < ? THEN ? ELSE confidence END
				WHERE id = ? AND status = 'pending'`,
				rev.TargetID, rev.CandidateTargetID, rev.TargetTitle, rev.CandidateTitle,
				rev.CandidateYear, rev.Confidence, rev.Confidence, existingID); updateErr != nil {
				return "", false, fmt.Errorf("dango: update existing review candidate: %w", updateErr)
			}
		}
		return existingID, false, nil
	} else if !errors.Is(lookupErr, sql.ErrNoRows) {
		return "", false, fmt.Errorf("dango: check duplicate review: %w", lookupErr)
	}
	if rev.ID == "" {
		rev.ID = uuid.NewString()
	}
	if rev.Status == "" {
		rev.Status = "pending"
	}
	if rev.CreatedAt.IsZero() {
		rev.CreatedAt = time.Now().UTC()
	}
	if rev.CandidateTargetID == "" {
		rev.CandidateTargetID = rev.TargetID
	}
	if rev.CandidateTitle == "" {
		rev.CandidateTitle = rev.TargetTitle
	}
	if rev.ProposedTargetRange == "" && (rev.TargetID != "" || rev.CandidateTargetID != "") {
		rev.ProposedTargetRange = rev.TargetRange
	}
	if rev.ProposedSrcRange == "" {
		rev.ProposedSrcRange = "1-"
	}
	if rev.TargetRange == "" && (rev.TargetID != "" || rev.CandidateTargetID != "") {
		rev.TargetRange = rev.ProposedTargetRange
	}

	query := `
		INSERT INTO user_reviews (
			id, user_id, series_title, source_provider, source_id, source_scope,
			season, episode, target_provider, target_id, candidate_target_id,
			target_title, candidate_title, candidate_year, proposed_src_range,
			proposed_target_range, target_range, confidence, status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := d.db.ExecContext(ctx, query,
		rev.ID, rev.UserID, rev.SeriesTitle, rev.SourceProvider, rev.SourceID, rev.SourceScope,
		rev.Season, rev.Episode, rev.TargetProvider, rev.TargetID, rev.CandidateTargetID,
		rev.TargetTitle, rev.CandidateTitle, rev.CandidateYear, rev.ProposedSrcRange,
		rev.ProposedTargetRange, rev.TargetRange, rev.Confidence, rev.Status, rev.CreatedAt,
	)
	if err != nil {
		return "", false, fmt.Errorf("dango: create review: %w", err)
	}
	return rev.ID, true, nil
}

func (d *DB) CreateReview(ctx context.Context, rev *model.ReviewItem) error {
	id, _, err := d.CreateReviewRecord(ctx, rev)
	if err == nil && id != "" && rev != nil {
		rev.ID = id
	}
	return err
}

// ResolvePendingEpisodeReview marks a pending mapping review as resolved when
// the same user/tracker/event is later queued with a valid catalog mapping.
func (d *DB) ResolvePendingEpisodeReview(ctx context.Context, userID, tracker, idempotencyKey string) error {
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	if userID == "" || tracker == "" || idempotencyKey == "" {
		return nil
	}
	pattern := `%"idempotency_key":"` + idempotencyKey + `"%`
	_, err := d.db.ExecContext(ctx, `UPDATE user_reviews SET status = 'resolved'
		WHERE user_id = ? AND target_provider = ? AND status = 'pending' AND source_scope LIKE ?`, userID, tracker, pattern)
	if err != nil {
		return fmt.Errorf("dango: resolve stale episode review: %w", err)
	}
	return nil
}

// GetReviews retrieves ambiguous candidate matches awaiting approval.
func (d *DB) GetReviews(ctx context.Context, userID string) ([]model.ReviewItem, error) {
	var query string
	var args []any

	if userID != "" {
		query = `
			SELECT r.id, r.user_id, COALESCE(u.username, ''), r.series_title, r.source_provider, r.source_id, r.source_scope,
			       r.season, r.episode, r.target_provider, r.target_id, r.candidate_target_id,
			       r.target_title, r.candidate_title, r.candidate_year, r.proposed_src_range,
			       r.proposed_target_range, r.target_range, r.confidence, r.status, r.created_at
			FROM user_reviews r LEFT JOIN users u ON u.id = r.user_id
			WHERE r.status = 'pending' AND (r.user_id = ? OR r.user_id = (SELECT id FROM users WHERE username = ? LIMIT 1))
			ORDER BY r.created_at DESC`
		args = []any{userID, userID}
	} else {
		query = `
			SELECT r.id, r.user_id, COALESCE(u.username, ''), r.series_title, r.source_provider, r.source_id, r.source_scope,
			       r.season, r.episode, r.target_provider, r.target_id, r.candidate_target_id,
			       r.target_title, r.candidate_title, r.candidate_year, r.proposed_src_range,
			       r.proposed_target_range, r.target_range, r.confidence, r.status, r.created_at
			FROM user_reviews r LEFT JOIN users u ON u.id = r.user_id
			WHERE r.status = 'pending'
			ORDER BY r.created_at DESC`
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dango: get reviews: %w", err)
	}
	defer rows.Close()

	var items []model.ReviewItem
	for rows.Next() {
		var rev model.ReviewItem
		if err := rows.Scan(
			&rev.ID, &rev.UserID, &rev.Username, &rev.SeriesTitle, &rev.SourceProvider, &rev.SourceID, &rev.SourceScope,
			&rev.Season, &rev.Episode, &rev.TargetProvider, &rev.TargetID, &rev.CandidateTargetID,
			&rev.TargetTitle, &rev.CandidateTitle, &rev.CandidateYear, &rev.ProposedSrcRange,
			&rev.ProposedTargetRange, &rev.TargetRange, &rev.Confidence, &rev.Status, &rev.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan review: %w", err)
		}
		if rev.CandidateTargetID == "" {
			rev.CandidateTargetID = rev.TargetID
		}
		if rev.CandidateTitle == "" {
			rev.CandidateTitle = rev.TargetTitle
		}
		if rev.ProposedTargetRange == "" {
			rev.ProposedTargetRange = rev.TargetRange
		}
		if rev.TargetRange == "" {
			rev.TargetRange = rev.ProposedTargetRange
		}
		items = append(items, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	preferred := make(map[string]int)
	maxChapter := make(map[string]int)
	for i, rev := range items {
		if !isReadingReviewScope(rev.SourceScope) {
			continue
		}
		key := rev.UserID + "|" + rev.TargetProvider + "|" + rev.SourceProvider + "|" + rev.SourceID + "|" + rev.SeriesTitle + "|" + readingReviewClass(rev.SourceScope) + "|" + readingScopeCycle(rev.SourceScope)
		if rev.Episode > maxChapter[key] {
			maxChapter[key] = rev.Episode
		}
		if prior, exists := preferred[key]; !exists ||
			(rev.CandidateTargetID != "" && items[prior].CandidateTargetID == "") ||
			(rev.CandidateTargetID == items[prior].CandidateTargetID && rev.Episode > items[prior].Episode) {
			preferred[key] = i
		}
	}
	visible := items[:0]
	for i, rev := range items {
		if isReadingReviewScope(rev.SourceScope) {
			key := rev.UserID + "|" + rev.TargetProvider + "|" + rev.SourceProvider + "|" + rev.SourceID + "|" + rev.SeriesTitle + "|" + readingReviewClass(rev.SourceScope) + "|" + readingScopeCycle(rev.SourceScope)
			if preferred[key] != i {
				continue
			}
			rev.Episode = maxChapter[key]
		}
		visible = append(visible, rev)
	}
	return visible, nil
}

// GetReviewByID returns one review record, including resolved records used by approval flows.
func (d *DB) GetReviewByID(ctx context.Context, id string) (*model.ReviewItem, error) {
	var rev model.ReviewItem
	err := d.db.QueryRowContext(ctx, `
		SELECT id, user_id, series_title, source_provider, source_id, source_scope,
		       season, episode, target_provider, target_id, candidate_target_id,
		       target_title, candidate_title, candidate_year, proposed_src_range,
		       proposed_target_range, target_range, confidence, status, created_at
		FROM user_reviews WHERE id = ?`, id).Scan(
		&rev.ID, &rev.UserID, &rev.SeriesTitle, &rev.SourceProvider, &rev.SourceID, &rev.SourceScope,
		&rev.Season, &rev.Episode, &rev.TargetProvider, &rev.TargetID, &rev.CandidateTargetID,
		&rev.TargetTitle, &rev.CandidateTitle, &rev.CandidateYear, &rev.ProposedSrcRange,
		&rev.ProposedTargetRange, &rev.TargetRange, &rev.Confidence, &rev.Status, &rev.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get review %s: %w", id, err)
	}
	return &rev, nil
}

// ApproveReview marks a candidate match as approved, registers an override rule,
// and optionally approves sibling candidates for the same series and season.
func (d *DB) ApproveReview(ctx context.Context, id, targetRange string, approveSiblings bool) error {
	return d.ApproveReviewWithMapping(ctx, id, "", "", targetRange, nil, approveSiblings)
}

// ApproveReviewWithMapping applies the user's selected target ID and episode
// mapping, then stores it as a scoped override for future matching events.
func (d *DB) ApproveReviewWithMapping(ctx context.Context, id, targetID, sourceRange, targetRange string, targetSeason *int, approveSiblings bool) error {
	return d.ApproveReviewWithMediaType(ctx, id, targetID, sourceRange, targetRange, targetSeason, approveSiblings, "")
}

var ErrVideoReviewConflict = errors.New("video format cannot be applied to this review or episode history batch")

// ApproveReviewWithMediaType records a missing source type in the same transaction as approval.
func (d *DB) ApproveReviewWithMediaType(ctx context.Context, id, targetID, sourceRange, targetRange string, targetSeason *int, approveSiblings bool, selectedType string) error {
	return d.ApproveReviewWithFormat(ctx, id, targetID, sourceRange, targetRange, targetSeason, approveSiblings, selectedType, "")
}

func (d *DB) ApproveReviewWithFormat(ctx context.Context, id, targetID, sourceRange, targetRange string, targetSeason *int, approveSiblings bool, selectedType, videoFormat string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin review approval: %w", err)
	}
	defer tx.Rollback()

	var rev model.ReviewItem
	query := `
		SELECT id, user_id, series_title, source_provider, source_id, source_scope,
		       season, episode, target_provider, target_id, candidate_target_id,
		       target_title, candidate_title, candidate_year, proposed_src_range,
		       proposed_target_range, target_range, confidence, status, created_at
		FROM user_reviews
		WHERE id = ?`
	err = tx.QueryRowContext(ctx, query, id).Scan(
		&rev.ID, &rev.UserID, &rev.SeriesTitle, &rev.SourceProvider, &rev.SourceID, &rev.SourceScope,
		&rev.Season, &rev.Episode, &rev.TargetProvider, &rev.TargetID, &rev.CandidateTargetID,
		&rev.TargetTitle, &rev.CandidateTitle, &rev.CandidateYear, &rev.ProposedSrcRange,
		&rev.ProposedTargetRange, &rev.TargetRange, &rev.Confidence, &rev.Status, &rev.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: find review candidate %s: %w", id, err)
	}
	if rev.Status != "pending" {
		return errors.New("review is no longer pending")
	}
	if strings.TrimSpace(targetID) != "" {
		rev.TargetID = strings.TrimSpace(targetID)
	}
	if rev.TargetID == "" || rev.TargetID == "0" {
		return errors.New("dango: a target ID is required before approving this review")
	}
	if isNumericTracker(rev.TargetProvider) {
		val, err := strconv.Atoi(rev.TargetID)
		if err != nil || val <= 0 {
			return errors.New("dango: a valid positive target ID is required before approving this review")
		}
	}
	if strings.TrimSpace(sourceRange) != "" {
		rev.ProposedSrcRange = strings.TrimSpace(sourceRange)
	}

	if targetRange != "" {
		rev.TargetRange = targetRange
	}
	if videoFormat == "movie" && rev.TargetRange == "" {
		rev.TargetRange = "1"
	}
	if rev.TargetRange == "" {
		return errors.New("dango: a target episode range is required before approving this review")
	}
	var scope map[string]any
	if json.Unmarshal([]byte(rev.SourceScope), &scope) != nil || scope == nil {
		scope = make(map[string]any)
	}
	if missing, _ := scope["missing_media_type"].(bool); missing {
		if !model.IsConcreteMediaType(selectedType) {
			return errors.New("dango: select a media type before approving this review")
		}
		if scope["media_type"] == "reading" && !model.IsReadingMediaType(selectedType) {
			return errors.New("dango: reading reviews require an explicit reading format")
		}
		scope["media_type"] = selectedType
		scope["missing_media_type"] = false
	}
	key, _ := scope["idempotency_key"].(string)
	if rev.TargetProvider == "trakt" && scope["media_type"] == "anime" && strings.HasPrefix(key, model.DirectVideoKeyPrefix) && scope["video_format"] == "" && videoFormat == "" {
		return ErrVideoReviewConflict
	}
	if videoFormat != "" {
		if rev.Status != "pending" || scope["media_type"] != "anime" || rev.TargetProvider != "trakt" || (videoFormat != "series" && videoFormat != "movie") {
			return ErrVideoReviewConflict
		}
		if known, _ := scope["video_format"].(string); known != "" && known != videoFormat {
			return ErrVideoReviewConflict
		}
		key, _ := scope["idempotency_key"].(string)
		var eventID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM sync_outbox WHERE user_id=? AND tracker=? AND idempotency_key=? AND status='review'`, rev.UserID, rev.TargetProvider, key).Scan(&eventID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrVideoReviewConflict
			}
			return err
		}
		if videoFormat == "movie" {
			if err := prepareReviewedMovie(ctx, tx, eventID); err != nil {
				return err
			}
			if rev.Episode != 1 || rev.Season != 1 {
				return ErrVideoReviewConflict
			}
			rev.ProposedSrcRange, rev.TargetRange = "1", "1"
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO sync_video_formats(event_id,video_format) VALUES(?,?) ON CONFLICT(event_id) DO UPDATE SET video_format=excluded.video_format WHERE video_format=excluded.video_format`, eventID, videoFormat)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrVideoReviewConflict
		}
		scope["video_format"] = videoFormat
	}
	if _, ok := scope["source_season"]; !ok && rev.Season > 0 {
		scope["source_season"] = rev.Season
	}
	if targetSeason != nil {
		scope["target_season"] = *targetSeason
	}
	reviewScope, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("dango: encode target season for review: %w", err)
	}
	rev.SourceScope = string(reviewScope)
	srcStart, srcEnd, err := parseEpisodeRange(rev.ProposedSrcRange)
	if err != nil {
		return fmt.Errorf("dango: invalid source episode range: %w", err)
	}
	if _, _, err := parseEpisodeRange(rev.TargetRange); err != nil {
		return fmt.Errorf("dango: invalid target episode range: %w", err)
	}

	// 1. Mark review approved
	if _, err := tx.ExecContext(ctx, `UPDATE user_reviews SET status = 'approved', target_id = ?, candidate_target_id = ?, source_scope = ?, proposed_src_range = ?, target_range = ?, proposed_target_range = ? WHERE id = ?`,
		rev.TargetID, rev.TargetID, rev.SourceScope, rev.ProposedSrcRange, rev.TargetRange, rev.TargetRange, id); err != nil {
		return fmt.Errorf("dango: mark review approved: %w", err)
	}

	// 2. Insert into user_overrides
	sourceProvider := rev.SourceProvider
	sourceID := rev.SourceID
	if prefix, val, ok := strings.Cut(strings.TrimSpace(sourceID), ":"); ok && val != "" && sourceProvider != "reading-pair" {
		sourceProvider = strings.ToLower(prefix)
		sourceID = val
	}
	ov := &model.OverrideRule{
		ID:             rev.ID,
		UserID:         rev.UserID,
		SourceProvider: sourceProvider,
		SourceID:       sourceID,
		SourceScope:    rev.SourceScope,
		TargetProvider: trackerIDPrefixForReview(rev.TargetProvider),
		TargetID:       rev.TargetID,
		SrcStart:       srcStart,
		SrcEnd:         srcEnd,
		TargetRange:    rev.TargetRange,
		CreatedAt:      time.Now().UTC(),
	}
	if videoFormat == "movie" {
		scope["media_type"] = "movie"
		encoded, err := json.Marshal(scope)
		if err != nil {
			return err
		}
		ov.SourceScope = string(encoded)
	}
	if ov.ID == "" {
		ov.ID = uuid.NewString()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_overrides (
		id, user_id, source_provider, source_id, source_scope,
		target_provider, target_id, src_start, src_end, target_range, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ov.ID, ov.UserID, ov.SourceProvider, ov.SourceID, ov.SourceScope,
		ov.TargetProvider, ov.TargetID, ov.SrcStart, ov.SrcEnd, ov.TargetRange, ov.CreatedAt); err != nil {
		return fmt.Errorf("dango: create override from review: %w", err)
	}
	if mediaType, _ := scope["media_type"].(string); strings.TrimSpace(mediaType) != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_review_resumptions(review_id) VALUES (?) ON CONFLICT(review_id) DO NOTHING`, rev.ID); err != nil {
			return fmt.Errorf("dango: persist review resumption: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit review approval: %w", err)
	}

	// 3. Approve sibling reviews if requested
	if approveSiblings {
		siblingQuery := `SELECT id, target_range,source_scope FROM user_reviews WHERE user_id = ? AND series_title = ? AND source_provider = ? AND source_id = ? AND target_provider = ? AND season = ? AND status = 'pending' AND id <> ? AND COALESCE(candidate_target_id, '') <> '' AND candidate_target_id <> '0'`
		rows, err := d.db.QueryContext(ctx, siblingQuery, rev.UserID, rev.SeriesTitle, rev.SourceProvider, rev.SourceID, rev.TargetProvider, rev.Season, rev.ID)
		if err == nil {
			type sibling struct {
				id          string
				targetRange string
			}
			var sibs []sibling
			for rows.Next() {
				var s sibling
				var siblingScope string
				if err := rows.Scan(&s.id, &s.targetRange, &siblingScope); err == nil && (!isReadingReviewScope(rev.SourceScope) || readingReviewClass(siblingScope) == readingReviewClass(rev.SourceScope)) {
					sibs = append(sibs, s)
				}
			}
			rows.Close()
			for _, sib := range sibs {
				_ = d.ApproveReview(ctx, sib.id, sib.targetRange, false)
			}
		}
	}

	return nil
}

func isNumericTracker(tracker string) bool {
	switch strings.ToLower(strings.TrimSpace(tracker)) {
	case "simkl", "mal", "myanimelist", "anilist":
		return true
	default:
		return false
	}
}

func parseEpisodeRange(value string) (int, int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, errors.New("range is empty")
	}
	parts := strings.Split(value, "-")
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	if len(parts) == 1 {
		return start, start, nil
	}
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	endText := strings.TrimSpace(parts[1])
	if endText == "" {
		return start, 2147483647, nil
	}
	end, err := strconv.Atoi(endText)
	if err != nil || end < start {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	return start, end, nil
}

// ApproveAllReviews approves all pending review candidates.
func (d *DB) ApproveAllReviews(ctx context.Context, userID string) (int64, error) {
	items, err := d.GetReviews(ctx, userID)
	if err != nil {
		return 0, err
	}
	var count int64
	var approvalErrors []error
	for _, it := range items {
		var scope struct {
			MissingMediaType bool `json:"missing_media_type"`
		}
		_ = json.Unmarshal([]byte(it.SourceScope), &scope)
		if scope.MissingMediaType {
			continue
		}
		if IsWatchlistImportReview(&it) {
			continue
		}
		if ReviewEpisodeSuggestion(&it) != nil {
			continue
		}
		if it.CandidateTargetID == "" || it.CandidateTargetID == "0" {
			continue
		}
		if isNumericTracker(it.TargetProvider) {
			val, err := strconv.Atoi(it.CandidateTargetID)
			if err != nil || val <= 0 {
				continue
			}
		}
		if err := d.ApproveReviewWithMapping(ctx, it.ID, it.CandidateTargetID, "", it.TargetRange, nil, false); err != nil {
			approvalErrors = append(approvalErrors, fmt.Errorf("review %s: %w", it.ID, err))
		} else {
			count++
		}
	}
	return count, errors.Join(approvalErrors...)
}

// RejectReview marks a candidate match as rejected.
func (d *DB) RejectReview(ctx context.Context, id string) error {
	return d.rejectReviewAndEvents(ctx, id)
}
