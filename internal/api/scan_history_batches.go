package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

type scanHistoryBatchKey struct{}
type scanHistorySourceItemKey struct{}

type scanHistoryEntry struct {
	item        model.OutboxItem
	observation model.PlaybackObservation
}

type scanHistoryCollector struct {
	provider, connection string
	entries              []scanHistoryEntry
	ratings              map[[2]string]bool
	flushed              bool
}

func withScanHistoryBatches(rctx context.Context, provider, connection string) (context.Context, *scanHistoryCollector) {
	collector := &scanHistoryCollector{provider: provider, connection: connection, ratings: make(map[[2]string]bool)}
	return context.WithValue(rctx, scanHistoryBatchKey{}, collector), collector
}

func (c *scanHistoryCollector) collect(ctx context.Context, item *model.OutboxItem, observation *model.PlaybackObservation) bool {
	if c.flushed || item == nil || (item.Tracker != "trakt" && item.Tracker != "simkl") ||
		(item.Tracker == "trakt" && item.VideoFormat == "movie") ||
		(item.MediaType != "anime" && item.MediaType != "show" && item.MediaType != "series") || item.EpisodeNumber <= 0 ||
		(observation != nil && !observation.Historical) {
		return false
	}
	entry := scanHistoryEntry{item: *item, observation: model.PlaybackObservation{Historical: true}}
	if observation != nil {
		entry.observation = *observation
		if observation.WatchedAt != nil {
			at := observation.WatchedAt.UTC()
			entry.observation.WatchedAt = &at
		}
	}
	if entry.observation.SourceKey == "" {
		if source, _ := ctx.Value(scanHistorySourceItemKey{}).(string); source != "" {
			entry.observation.SourceKey = fmt.Sprintf("%s:%s:%s:saved-watch-state", c.provider, c.connection, source)
		} else {
			entry.observation.SourceKey = fmt.Sprintf("%s:%s:%s:s%de%d", c.provider, c.connection, item.MediaItemID, item.SeasonNumber, item.EpisodeNumber)
		}
	}
	c.entries = append(c.entries, entry)
	return true
}

// flush imports the exact watched episode set. It never fills gaps or treats a
// saved season flag as a live play, and preserves each episode's own date.
func (c *scanHistoryCollector) flush(ctx context.Context, s *Server) (int, error) {
	c.flushed = true
	type group struct {
		key      string
		parent   scanHistoryEntry
		episodes []model.HistoryEpisode
		seen     map[[2]int]bool
		first    int
	}
	var groups []*group
	current := make(map[string]*group)
	for index, entry := range c.entries {
		if s.db != nil {
			suppressed, err := s.db.IsHistoryMemberSuppressed(ctx, entry.item.UserID, entry.item.Tracker, entry.item.MediaItemID,
				entry.item.SeasonNumber, entry.item.EpisodeNumber, entry.observation.SourceKey, entry.observation.WatchedAt)
			if err != nil {
				return 0, err
			}
			if suppressed {
				continue
			}
		}
		ruleKey := ""
		if res, err := s.db.ResolveOverrideForItem(ctx, entry.item.UserID, entry.item.MediaItemID, entry.item.SeriesTitle,
			entry.item.Tracker, entry.item.MediaType, entry.item.SeasonNumber, entry.item.EpisodeNumber); err != nil {
			return 0, err
		} else if res.Matched && !database.IsIdentityOnlyOverride(res.Rule) {
			if res.Action == "skip" {
				continue
			}
			ruleKey = res.Rule.ID + ":" + res.TargetID
		}
		keyBytes, _ := json.Marshal([]any{entry.item.UserID, c.provider, c.connection, entry.item.Tracker, entry.item.MediaType,
			entry.item.MediaItemID, entry.item.SeriesTitle, entry.item.SeasonNumber, entry.item.TargetMediaID, ruleKey})
		key := string(keyBytes)
		coordinate := [2]int{entry.item.SeasonNumber, entry.item.EpisodeNumber}
		batch := current[key]
		if batch == nil || batch.seen[coordinate] || len(batch.episodes) >= 500 {
			batch = &group{key: key, first: index, seen: make(map[[2]int]bool)}
			current[key] = batch
			groups = append(groups, batch)
		}
		batch.parent = entry
		batch.seen[coordinate] = true
		batch.episodes = append(batch.episodes, model.HistoryEpisode{
			Season:    coordinate[0],
			Number:    coordinate[1],
			WatchedAt: entry.observation.WatchedAt,
			SourceKey: entry.observation.SourceKey,
		})
	}
	// Groups retain their first source occurrence's order; each group's episode
	// dates, including later episodes, remain in the persisted batch payload.
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].first < groups[j].first })
	queued := 0
	for _, batch := range groups {
		sort.Slice(batch.episodes, func(i, j int) bool {
			if batch.episodes[i].Season != batch.episodes[j].Season {
				return batch.episodes[i].Season < batch.episodes[j].Season
			}
			return batch.episodes[i].Number < batch.episodes[j].Number
		})
		type canonicalEpisode struct {
			Season    int        `json:"season"`
			Number    int        `json:"number"`
			WatchedAt *time.Time `json:"watched_at,omitempty"`
		}
		canonicalEpisodes := make([]canonicalEpisode, len(batch.episodes))
		for i, ep := range batch.episodes {
			canonicalEpisodes[i] = canonicalEpisode{Season: ep.Season, Number: ep.Number, WatchedAt: ep.WatchedAt}
		}
		canonical, err := json.Marshal(struct {
			Key      string
			Episodes []canonicalEpisode
		}{batch.key, canonicalEpisodes})
		if err != nil {
			return queued, err
		}
		digest := sha256.Sum256(canonical)
		parent := batch.parent.item
		parent.ID = uuid.NewSHA1(uuid.NameSpaceOID, digest[:]).String()
		parent.IdempotencyKey = "history-batch:" + hex.EncodeToString(digest[:])
		observation := batch.parent.observation
		observation.Historical = true
		for _, episode := range batch.episodes {
			if episode.WatchedAt != nil && (observation.WatchedAt == nil || episode.WatchedAt.Before(*observation.WatchedAt)) {
				observation.WatchedAt = episode.WatchedAt
			}
		}
		if err := s.db.SaveHistoryBatch(ctx, parent.ID, batch.episodes); err != nil {
			return queued, err
		}
		if err := s.db.SavePlaybackObservation(ctx, parent.ID, &observation); err != nil {
			return queued, err
		}
		added, err := s.outboxRepo.EnqueueWithResult(ctx, &parent)
		if err != nil {
			return queued, err
		}
		if added {
			queued++
		}
	}
	// A newly enabled tracker must receive the saved episodes before ratings
	// that may otherwise try to update an entry which has not been created.
	ratingCtx := context.WithValue(ctx, scanHistoryBatchKey{}, (*scanHistoryCollector)(nil))
	for key := range c.ratings {
		if err := s.pushEntryRatingToMissingTrackers(ratingCtx, key[0], &model.LibraryEntry{ID: key[1]}); err != nil {
			return queued, err
		}
	}
	return queued, nil
}

func scanBatchSourceContext(ctx context.Context, itemID string) context.Context {
	return context.WithValue(ctx, scanHistorySourceItemKey{}, strings.TrimSpace(itemID))
}
