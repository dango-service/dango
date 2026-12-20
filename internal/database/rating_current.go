package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// IsRatingChangeCurrent prevents a delayed retry from replacing a newer score.
// Sidecar insertion order expresses the user's latest intent, including edits
// later undone or failed. Trackers in the same edit group remain independent.
func (d *DB) IsRatingChangeCurrent(ctx context.Context, eventID string) (bool, error) {
	if managed, current, err := d.IsRatingPolicyEventCurrent(ctx, eventID); err != nil || managed {
		// Managed native-entry decisions have their own explicit-edit generation.
		// A later scan sidecar or a member edit under a joint policy cannot
		// replace that ordering with the legacy task insertion order.
		return current, err
	}
	var sequence int64
	var score float64
	var libraryID, groupID string
	err := d.db.QueryRowContext(ctx, `SELECT rowid, library_entry_id, correction_group_id, score
		FROM sync_rating_changes WHERE event_id = ?`, eventID).Scan(&sequence, &libraryID, &groupID, &score)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("rating change for event %s was not found", eventID)
	}
	if err != nil {
		return false, err
	}
	var newer bool
	if libraryID != "" {
		var explicitSeq, latestExplicit int64
		if err := d.db.QueryRowContext(ctx, `SELECT
			COALESCE((SELECT seq FROM rating_explicit_edits e WHERE e.user_id=l.user_id AND e.library_id=l.id AND e.edit_key=?),0),
			COALESCE((SELECT MAX(seq) FROM rating_explicit_edits e WHERE e.user_id=l.user_id AND e.library_id=l.id),0)
			FROM library_entries l WHERE l.id=?`, groupID, libraryID).Scan(&explicitSeq, &latestExplicit); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if explicitSeq > 0 {
			// Before native resolution has created a policy event, the durable
			// manual ledger already protects this edit from later passive copies.
			return explicitSeq == latestExplicit, nil
		}
		// A manual edit made with every tracker disabled has no newer rating
		// task. Its persisted authority still invalidates older queued imports.
		var local sql.NullFloat64
		var editedAt sql.NullTime
		var authority sql.NullString
		var libraryUser string
		var localAt time.Time
		var outboxAt, timelineAt sql.NullTime
		var outboxKey, timelineKey sql.NullString
		err := d.db.QueryRowContext(ctx, `SELECT l.score,s.updated_at,o.created_at,t.created_at,o.idempotency_key,t.idempotency_key,s.source,l.user_id,l.updated_at
			FROM library_entries l LEFT JOIN library_rating_sources s ON s.library_entry_id = l.id
			LEFT JOIN sync_outbox o ON o.id = ? LEFT JOIN sync_timeline t ON t.id = ?
			WHERE l.id = ?`, eventID, eventID, libraryID).Scan(&local, &editedAt, &outboxAt, &timelineAt, &outboxKey, &timelineKey, &authority, &libraryUser, &localAt)
		if err == nil && !authority.Valid && local.Valid {
			inferred, inferErr := d.LibraryRatingSource(ctx, libraryUser, libraryID)
			if inferErr != nil {
				return false, inferErr
			}
			authority = sql.NullString{String: inferred, Valid: inferred != ""}
			editedAt = sql.NullTime{Time: localAt, Valid: true}
		}
		queuedAt := outboxAt
		if !queuedAt.Valid {
			queuedAt = timelineAt
		}
		key := outboxKey.String
		if !outboxKey.Valid {
			key = timelineKey.String
		}
		if err == nil && local.Float64 != score && (strings.HasPrefix(key, "dango-fullscan:") || strings.HasPrefix(key, "dango-playback-rating:")) {
			return false, nil // A copy cannot outlive the canonical value it copied.
		}
		if err == nil && authority.String == "dango" && local.Float64 != score {
			// Only a newer explicit UI edit may temporarily differ from the
			// local value: the handler queues it before updating the library.
			if !strings.HasPrefix(key, "library-rating:") || !queuedAt.Valid || !editedAt.Valid || editedAt.Time.After(queuedAt.Time) {
				return false, nil
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		err = d.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sync_rating_changes
			WHERE rowid > ? AND library_entry_id = ?
			AND (? = '' OR correction_group_id != ?) AND ABS(score - ?) > 0.000001)`, sequence, libraryID, groupID, groupID, score).Scan(&newer)
		return !newer, err
	}
	// Imports without a local library row still have a durable event identity.
	// Include the timeline so pruning the worker queue cannot revive old scores.
	event, err := d.GetOutboxItemByID(ctx, eventID)
	if err != nil {
		return false, err
	}
	if event == nil {
		return false, errors.New("rating change has no queued or archived event identity")
	}
	if manual, err := d.manualRatingSupersedesCatalog(ctx, event, score); err != nil || manual {
		return false, err
	}
	err = d.db.QueryRowContext(ctx, `WITH events AS (
		SELECT id, user_id, tracker, media_type, media_item_id FROM sync_outbox
		UNION SELECT id, user_id, tracker, media_type, media_item_id FROM sync_timeline
	) SELECT EXISTS (
		SELECT 1 FROM events current
		JOIN events replacement ON replacement.user_id = current.user_id
			AND replacement.tracker = current.tracker
			AND replacement.media_type = current.media_type
			AND replacement.media_item_id = current.media_item_id
		JOIN sync_rating_changes newer ON newer.event_id = replacement.id
		WHERE current.id = ? AND newer.rowid > ?
			AND (? = '' OR newer.correction_group_id != ?))`, eventID, sequence, groupID, groupID).Scan(&newer)
	return !newer, err
}

// An import can predate the local library row itself. Its immutable catalog
// identity still identifies later manual intent when no replacement task was
// queued (for example, while every tracker was disabled). Never match titles
// or an anime season through a whole-show TVDB identifier here.
func (d *DB) manualRatingSupersedesCatalog(ctx context.Context, event *model.OutboxItem, score float64) (bool, error) {
	kind := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(event.MediaType)), "rate_")
	family := ""
	switch {
	case kind == "anime":
		family = `l.media_type = 'anime'`
	case model.IsReadingMediaType(kind):
		family = `l.media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')`
	case kind == "show" || kind == "series":
		family = `l.media_type IN ('show','series')`
	case kind == "movie":
		family = `l.media_type = 'movie'`
	default:
		return false, nil
	}
	column, catalogID := "", ""
	for _, candidate := range []string{event.MediaItemID, event.TargetMediaID} {
		provider, raw, ok := strings.Cut(candidate, ":")
		if !ok || raw == "" {
			continue
		}
		switch provider {
		case "anilist", "mal":
			if kind != "anime" && !model.IsReadingMediaType(kind) {
				continue
			}
			id, err := strconv.Atoi(raw)
			if err != nil || id <= 0 {
				continue
			}
			catalogID = strconv.Itoa(id)
			if provider == "anilist" {
				column = "l.anilist_id"
			} else {
				column = "l.mal_id"
			}
		case "tvdb", "tmdb", "imdb":
			if kind != "show" && kind != "series" && kind != "movie" {
				continue
			}
			catalogID = raw
			switch provider {
			case "tvdb":
				column = "l.tvdb_id"
			case "tmdb":
				column = "l.tmdb_id"
			case "imdb":
				column = "l.imdb_id"
			}
		}
		if column != "" {
			break // Prefer the source identity over a tracker-specific target.
		}
	}
	if column == "" {
		return false, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT l.id,l.updated_at,s.updated_at,s.source FROM library_entries l
		LEFT JOIN library_rating_sources s ON s.library_entry_id = l.id
		WHERE l.user_id = ? AND `+family+` AND `+column+` = ? AND COALESCE(l.score,0) != ?`, event.UserID, catalogID, score)
	if err != nil {
		return false, err
	}
	type catalogAuthority struct {
		id       string
		localAt  time.Time
		editedAt sql.NullTime
		source   sql.NullString
	}
	var authorities []catalogAuthority
	for rows.Next() {
		var authority catalogAuthority
		if err := rows.Scan(&authority.id, &authority.localAt, &authority.editedAt, &authority.source); err != nil {
			rows.Close()
			return false, err
		}
		authorities = append(authorities, authority)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	for _, authority := range authorities {
		source := authority.source.String
		editedAt := authority.editedAt.Time
		if !authority.source.Valid {
			var err error
			source, err = d.LibraryRatingSource(ctx, event.UserID, authority.id)
			if err != nil {
				return false, err
			}
			editedAt = authority.localAt
		}
		if source == "dango" && (!strings.HasPrefix(event.IdempotencyKey, "library-rating:") || editedAt.After(event.CreatedAt)) {
			return true, nil
		}
	}
	return false, nil
}
