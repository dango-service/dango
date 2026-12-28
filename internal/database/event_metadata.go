package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// EventMetadata aggregates all 1:1 side-table metadata attached to a timeline event.
type EventMetadata struct {
	EventID          string
	VideoFormat      string
	RequestID        string
	Observation      *model.PlaybackObservation
	TokenHash        string
	ReadingInputJSON string
	PreviousProgress *int
	RatingChange     *model.RatingChange
	UndoSnapshot     *UndoSnapshot
	EventStates      *UndoSnapshot
}

const eventMetadataBatchSize = 500

// GetEventMetadata loads all side-table metadata for one event in a single LEFT JOIN query.
func (d *DB) GetEventMetadata(ctx context.Context, eventID string) (*EventMetadata, error) {
	if eventID == "" {
		return nil, nil
	}
	batch, err := d.GetEventMetadataBatch(ctx, []string{eventID})
	if err != nil {
		return nil, err
	}
	return batch[eventID], nil
}

// GetEventMetadataBatch loads side-table metadata for many events using one
// LEFT JOIN query per chunk instead of issuing N+1 queries per timeline row.
func (d *DB) GetEventMetadataBatch(ctx context.Context, eventIDs []string) (map[string]*EventMetadata, error) {
	result := make(map[string]*EventMetadata, len(eventIDs))
	if len(eventIDs) == 0 {
		return result, nil
	}
	unique := make([]string, 0, len(eventIDs))
	seen := make(map[string]struct{}, len(eventIDs))
	for _, id := range eventIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return result, nil
	}

	for start := 0; start < len(unique); start += eventMetadataBatchSize {
		end := start + eventMetadataBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		if err := d.queryEventMetadataChunk(ctx, unique[start:end], result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (d *DB) queryEventMetadataChunk(ctx context.Context, chunk []string, out map[string]*EventMetadata) error {
	var b strings.Builder
	b.WriteString(`WITH ids(event_id) AS (VALUES `)
	args := make([]any, len(chunk))
	for i, id := range chunk {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?)`)
		args[i] = id
	}
	b.WriteString(`)
SELECT
	ids.event_id,
	COALESCE(vf.video_format, ''),
	COALESCE(er.request_id, ''),
	po.source_key, po.watched_at, COALESCE(po.historical, 0),
	COALESCE(st.token_hash, ''),
	COALESCE(ri.input_json, ''),
	pc.previous_progress,
	rc.score, COALESCE(rc.require_completed, 0),
	us.target_media_id, us.before_state, us.after_state, us.undone_at, COALESCE(us.undo_blocked_by, ''),
	es.before_state, es.after_state
FROM ids
LEFT JOIN sync_video_formats vf ON vf.event_id = ids.event_id
LEFT JOIN sync_event_requests er ON er.event_id = ids.event_id
LEFT JOIN sync_playback_observations po ON po.event_id = ids.event_id
LEFT JOIN scrobble_token_events st ON st.event_id = ids.event_id
LEFT JOIN reading_snapshot_inputs ri ON ri.event_id = ids.event_id
LEFT JOIN sync_progress_changes pc ON pc.event_id = ids.event_id
LEFT JOIN sync_rating_changes rc ON rc.event_id = ids.event_id
LEFT JOIN sync_undo_snapshots us ON us.event_id = ids.event_id
LEFT JOIN sync_event_states es ON es.event_id = ids.event_id`)

	rows, err := d.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			meta            EventMetadata
			obsSourceKey    sql.NullString
			obsWatchedAt    sql.NullString
			obsHistorical   bool
			prevProgress    sql.NullInt64
			ratingScore     sql.NullFloat64
			ratingReqComp   bool
			undoTargetID    sql.NullString
			undoBefore      sql.NullString
			undoAfter       sql.NullString
			undoUndoneAt    sql.NullTime
			undoBlockedBy   string
			stateBeforeJSON sql.NullString
			stateAfterJSON  sql.NullString
		)
		if err := rows.Scan(
			&meta.EventID,
			&meta.VideoFormat,
			&meta.RequestID,
			&obsSourceKey, &obsWatchedAt, &obsHistorical,
			&meta.TokenHash,
			&meta.ReadingInputJSON,
			&prevProgress,
			&ratingScore, &ratingReqComp,
			&undoTargetID, &undoBefore, &undoAfter, &undoUndoneAt, &undoBlockedBy,
			&stateBeforeJSON, &stateAfterJSON,
		); err != nil {
			return err
		}

		if obsSourceKey.Valid {
			obs := &model.PlaybackObservation{
				SourceKey:  obsSourceKey.String,
				Historical: obsHistorical,
			}
			validObs := true
			if obsWatchedAt.Valid {
				parsed, parseErr := time.Parse(time.RFC3339Nano, obsWatchedAt.String)
				if parseErr != nil {
					validObs = false
				} else {
					obs.WatchedAt = &parsed
				}
			}
			if validObs {
				meta.Observation = obs
			}
		}

		if prevProgress.Valid {
			v := int(prevProgress.Int64)
			meta.PreviousProgress = &v
		}

		if ratingScore.Valid && ValidateScore(ratingScore.Float64) == nil {
			meta.RatingChange = &model.RatingChange{
				Score:            ratingScore.Float64,
				RequireCompleted: ratingReqComp,
			}
		}

		if undoTargetID.Valid && undoBefore.Valid && undoAfter.Valid {
			snap := UndoSnapshot{
				EventID:       meta.EventID,
				TargetMediaID: undoTargetID.String,
				UndoBlockedBy: undoBlockedBy,
			}
			if json.Unmarshal([]byte(undoBefore.String), &snap.Before) == nil &&
				json.Unmarshal([]byte(undoAfter.String), &snap.After) == nil {
				if undoUndoneAt.Valid {
					t := undoUndoneAt.Time
					snap.UndoneAt = &t
				}
				meta.UndoSnapshot = &snap
			}
		}

		if stateBeforeJSON.Valid && stateAfterJSON.Valid {
			states := UndoSnapshot{EventID: meta.EventID}
			if json.Unmarshal([]byte(stateBeforeJSON.String), &states.Before) == nil &&
				json.Unmarshal([]byte(stateAfterJSON.String), &states.After) == nil {
				meta.EventStates = &states
			}
		}

		m := meta
		out[m.EventID] = &m
	}
	return rows.Err()
}
