package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// SaveHistoryBatch records the exact played episodes before their parent task
// is queued. Retrying a task cannot replace its original source evidence.
func (d *DB) SaveHistoryBatch(ctx context.Context, eventID string, episodes []model.HistoryEpisode) error {
	if eventID == "" {
		return errors.New("a history batch requires an event ID")
	}
	normalized, err := normalizeHistoryBatch(episodes)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("encode history batch: %w", err)
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO sync_history_batches(event_id, episodes) VALUES (?, ?) ON CONFLICT(event_id) DO NOTHING`, eventID, string(encoded))
	if err != nil {
		return fmt.Errorf("save history batch: %w", err)
	}
	var original string
	if err := d.db.QueryRowContext(ctx, `SELECT episodes FROM sync_history_batches WHERE event_id = ?`, eventID).Scan(&original); err != nil {
		return err
	}
	if original != string(encoded) {
		var origEpisodes []model.HistoryEpisode
		if err := json.Unmarshal([]byte(original), &origEpisodes); err != nil {
			return errors.New("history batch source episodes changed for this event")
		}
		if len(origEpisodes) != len(normalized) {
			return errors.New("history batch source episodes changed for this event")
		}
		merged := make([]model.HistoryEpisode, len(origEpisodes))
		canEnrich := false
		for i := range normalized {
			if origEpisodes[i].Season != normalized[i].Season || origEpisodes[i].Number != normalized[i].Number ||
				!sameHistoryWatchedAt(origEpisodes[i].WatchedAt, normalized[i].WatchedAt) {
				return errors.New("history batch source episodes changed for this event")
			}
			merged[i] = origEpisodes[i]
			if origEpisodes[i].SourceKey != "" && normalized[i].SourceKey != "" && origEpisodes[i].SourceKey != normalized[i].SourceKey {
				return errors.New("history batch source episodes changed for this event")
			}
			if origEpisodes[i].SourceKey == "" && normalized[i].SourceKey != "" {
				merged[i].SourceKey = normalized[i].SourceKey
				canEnrich = true
			}
		}
		if canEnrich {
			mergedJSON, err := json.Marshal(merged)
			if err != nil {
				return fmt.Errorf("encode enriched history batch: %w", err)
			}
			if _, err := d.db.ExecContext(ctx, `UPDATE sync_history_batches SET episodes = ? WHERE event_id = ?`, string(mergedJSON), eventID); err != nil {
				return fmt.Errorf("enrich history batch: %w", err)
			}
		}
	}
	return nil
}

func sameHistoryWatchedAt(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UTC().Truncate(time.Second).Equal(b.UTC().Truncate(time.Second))
}

func (d *DB) GetHistoryBatch(ctx context.Context, eventID string) ([]model.HistoryEpisode, error) {
	var raw string
	err := d.db.QueryRowContext(ctx, `SELECT episodes FROM sync_history_batches WHERE event_id = ?`, eventID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read history batch: %w", err)
	}
	var episodes []model.HistoryEpisode
	if err := json.Unmarshal([]byte(raw), &episodes); err != nil {
		return nil, fmt.Errorf("decode history batch: %w", err)
	}
	return normalizeHistoryBatch(episodes)
}

func (d *DB) CopyHistoryBatchForResync(ctx context.Context, originalID, newID string) error {
	if originalID == "" || newID == "" || originalID == newID {
		return errors.New("history batch replay needs distinct event IDs")
	}
	batch, err := d.GetHistoryBatch(ctx, originalID)
	if err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	return d.SaveHistoryBatch(ctx, newID, batch)
}

func (d *DB) DiscardHistoryBatch(ctx context.Context, eventID string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM sync_history_batches WHERE event_id = ?`, eventID)
	return err
}

func normalizeHistoryBatch(episodes []model.HistoryEpisode) ([]model.HistoryEpisode, error) {
	if len(episodes) == 0 || len(episodes) > 10000 {
		return nil, errors.New("history batch requires between 1 and 10000 source episodes")
	}
	result := make([]model.HistoryEpisode, len(episodes))
	copy(result, episodes)
	seen := make(map[[2]int]bool, len(episodes))
	for i, episode := range result {
		coordinate := [2]int{episode.Season, episode.Number}
		if episode.Season < 0 || episode.Number <= 0 || seen[coordinate] {
			return nil, errors.New("a historical snapshot batch requires unique valid episode coordinates")
		}
		seen[coordinate] = true
		if episode.WatchedAt != nil {
			if episode.WatchedAt.IsZero() || episode.WatchedAt.Year() < 1970 || episode.WatchedAt.Year() > 9999 {
				return nil, errors.New("history batch has an invalid source watched date")
			}
			at := episode.WatchedAt.UTC()
			result[i].WatchedAt = &at
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Season != result[j].Season {
			return result[i].Season < result[j].Season
		}
		return result[i].Number < result[j].Number
	})
	return result, nil
}
