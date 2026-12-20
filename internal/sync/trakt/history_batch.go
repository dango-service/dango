package trakt

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

// dispatchHistoricalBatch imports the exact saved played set. Backfill does
// not expand this evidence, and live observations always use the normal path.
func (d *Dispatcher) dispatchHistoricalBatch(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, source []model.HistoryEpisode) error {
	return d.dispatchHistoricalBatchWithRequest(ctx, client, item, source, nil)
}

func (d *Dispatcher) dispatchHistoricalBatchWithRequest(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, source []model.HistoryEpisode, req *contracts.SyncRequest) error {
	var observation *model.PlaybackObservation
	var err error
	if d.db != nil && item.ID != "" {
		observation, err = d.db.GetPlaybackObservation(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	historical := (observation != nil && observation.Historical) || (observation == nil && req != nil && req.Historical)
	if !historical || item.MediaType == "movie" {
		return errors.New("Trakt episode batches require a historical source snapshot")
	}
	original := *item
	ids, err := d.resolveShowIDsWithSuggestions(ctx, client, item, false)
	if err != nil {
		return fmt.Errorf("resolve Trakt batch parent: %w", err)
	}
	targetID := traktIDString(ids)
	if targetID == "" {
		return errors.New("Trakt batch has no resolved catalog identity")
	}
	item.TargetMediaID = "trakt:" + targetID
	if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
		return err
	}
	settings, _ := d.db.GetSyncSettings(ctx, item.UserID)
	suggestionsEnabled := settings != nil && settings.TraktEpisodeSuggestions &&
		(original.MediaType == "anime" || original.MediaType == "show" || original.MediaType == "series")

	var sourceCat, targetCat *EpisodeCatalog
	var sourceEpisodes, targetEpisodes []catalogEpisode
	var sourceServer string
	if suggestionsEnabled {
		catalogCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		sourceCat, sourceServer, _ = d.sourceEpisodeCatalogWithMetadata(catalogCtx, &original)
		targetCat, _ = traktEpisodeCatalogWithMetadata(catalogCtx, client, ids)
		cancel()
		if sourceCat != nil {
			sourceEpisodes = sourceCat.Episodes
		}
		if targetCat != nil {
			targetEpisodes = targetCat.Episodes
		}
	}

	getBatchSuggestion := func(epSeason, epNumber int) *model.EpisodeSuggestion {
		if len(sourceEpisodes) == 0 || len(targetEpisodes) == 0 {
			return nil
		}
		sug := suggestEpisodeBlock(sourceEpisodes, targetEpisodes, epSeason, epNumber, sourceCat, targetCat)
		matched := 0
		if sug != nil {
			matched = sug.SourceEnd - sug.SourceStart + 1
		}
		if (sug == nil || sug.MatchedByIDCount < matched) && client != nil && targetCat != nil && targetCat.ShowID != "" {
			catalogCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			enrichTargetTranslations(catalogCtx, client, targetCat, sourceEpisodes, epSeason)
			cancel()
			targetEpisodes = targetCat.Episodes
			sug = suggestEpisodeBlock(sourceEpisodes, targetEpisodes, epSeason, epNumber, sourceCat, targetCat)
		}
		return sug
	}
	wanted := make(map[database.TrackerEpisode]model.HistoryEpisode, len(source))
	var scope []database.TrackerEpisode
	for _, episode := range source {
		probe := original
		probe.SeasonNumber, probe.EpisodeNumber = episode.Season, episode.Number
		resolved, err := d.resolveShowIDsWithSuggestions(ctx, client, &probe, false)
		if err != nil {
			if errors.Is(err, outbox.ErrSuperseded) {
				continue
			}
			if errors.Is(err, resolution.ErrNeedsReview) {
				return err
			}
			return fmt.Errorf("resolve Trakt batch S%dE%d: %w", episode.Season, episode.Number, err)
		}
		if traktIDString(resolved) != targetID {
			return errors.New("[catalog_or_mapping_changed] Trakt historical batch crosses catalog entries; source episodes must be split by their mappings")
		}
		authoritative := false
		if d.db != nil {
			res, _ := d.db.ResolveOverrideForItem(ctx, original.UserID, original.MediaItemID, original.SeriesTitle, "trakt", original.MediaType, episode.Season, episode.Number)
			if res.Matched && !database.IsIdentityOnlyOverride(res.Rule) {
				if res.Action == "skip" {
					continue
				}
				authoritative = true
				if probe.SeasonNumber == episode.Season && probe.EpisodeNumber == episode.Number {
					database.ApplyOverride(&probe, res.Rule)
				}
			}
		}
		if !authoritative {
			sourceProbe := original
			sourceProbe.SeasonNumber, sourceProbe.EpisodeNumber = episode.Season, episode.Number
			mapped := resolution.CommunityMapping(d.mappingsSvc, &sourceProbe)
			if mapped != nil && mapped.HasMappedEpisode(episode.Number) {
				if targetMapID, mappedEp, ok := mapped.FindTarget("trakt", episode.Number); ok {
					if targetMapID != "" && targetMapID != targetID {
						if suggestionsEnabled {
							candidateTitle, candidateYear := probe.SeriesTitle, probe.Year
							if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &probe, "trakt", targetID, candidateTitle, candidateYear, 1); err != nil {
								return err
							}
							suggestion := getBatchSuggestion(episode.Season, episode.Number)
							if suggestion != nil {
									provider, sourceID := suggestionSourceIdentity(&probe)
									review := &model.ReviewItem{
										UserID:            probe.UserID,
										SeriesTitle:       probe.SeriesTitle,
										SourceProvider:    provider,
										SourceID:          sourceID,
										Season:            probe.SeasonNumber,
										Episode:           probe.EpisodeNumber,
										TargetProvider:    "trakt",
										CandidateTargetID: targetID,
									}
									if err := d.db.SetReviewEpisodeSuggestion(ctx, review, suggestion, sourceServer); err != nil {
										return err
									}
								}
							return resolution.ErrNeedsReview
						}
						return fmt.Errorf("trakt batch destination %s conflicts with community mapping destination %s for S%dE%d", targetID, targetMapID, episode.Season, episode.Number)
					}
					authoritative = true
					if mappedEp > 0 {
						probe.EpisodeNumber = mappedEp
					}
				}
			}
			if !authoritative && strings.EqualFold(sourceProbe.MediaType, "anime") {
				checkProbe := sourceProbe
				targetAnimeID, applied, _ := resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, &checkProbe, "trakt")
				if applied && (targetAnimeID == "" || targetAnimeID == targetID) {
					authoritative = true
				}
			}
		}
		if authoritative && suggestionsEnabled && len(targetEpisodes) > 0 && !targetEpisodeExists(targetEpisodes, probe.SeasonNumber, probe.EpisodeNumber) {
			authoritative = false
		}
		hasDemonstratedIdentity := false
		if !authoritative && suggestionsEnabled {
			suggestion := getBatchSuggestion(episode.Season, episode.Number)
			isMatchingBlock := false
			if suggestion != nil && suggestion.MappingKind == "same_numbering" {
				if probe.MediaType != "anime" {
					isMatchingBlock = true
				} else {
					if probe.SeasonNumber == episode.Season && probe.EpisodeNumber == episode.Number &&
						(len(targetEpisodes) == 0 || targetEpisodeExists(targetEpisodes, probe.SeasonNumber, probe.EpisodeNumber)) {
						isMatchingBlock = batchHasDemonstratedIDIdentity(source, suggestion)
						if isMatchingBlock {
							hasDemonstratedIdentity = true
						}
					}
				}
			}
			isConflict := len(targetEpisodes) > 0 && !targetEpisodeExists(targetEpisodes, probe.SeasonNumber, probe.EpisodeNumber)
			if !isMatchingBlock || isConflict {
				candidateTitle, candidateYear := probe.SeriesTitle, probe.Year
				targetShowID := traktIDString(resolved)
				sourceReviewProbe := original
				sourceReviewProbe.SeasonNumber, sourceReviewProbe.EpisodeNumber = episode.Season, episode.Number
				if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &sourceReviewProbe, "trakt", targetShowID, candidateTitle, candidateYear, 1); err != nil {
					return err
				}
				if suggestion != nil {
					provider, sourceID := suggestionSourceIdentity(&sourceReviewProbe)
					review := &model.ReviewItem{
						UserID:            sourceReviewProbe.UserID,
						SeriesTitle:       sourceReviewProbe.SeriesTitle,
						SourceProvider:    provider,
						SourceID:          sourceID,
						Season:            sourceReviewProbe.SeasonNumber,
						Episode:           sourceReviewProbe.EpisodeNumber,
						TargetProvider:    "trakt",
						CandidateTargetID: targetShowID,
					}
					if err := d.db.SetReviewEpisodeSuggestion(ctx, review, suggestion, sourceServer); err != nil {
						return err
					}
				}
				return resolution.ErrNeedsReview
			}
		}
		if !authoritative && !hasDemonstratedIdentity && strings.EqualFold(probe.MediaType, "anime") {
			candidateTitle, candidateYear := probe.SeriesTitle, probe.Year
			targetShowID := traktIDString(resolved)
			sourceReviewProbe := original
			sourceReviewProbe.SeasonNumber, sourceReviewProbe.EpisodeNumber = episode.Season, episode.Number
			if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &sourceReviewProbe, "trakt", targetShowID, candidateTitle, candidateYear, 1); err != nil {
				return err
			}
			return resolution.ErrNeedsReview
		}
		season := probe.SeasonNumber
		if season < 0 {
			season = 1
		}
		coordinate := database.TrackerEpisode{Season: season, Number: probe.EpisodeNumber}
		if coordinate.Number <= 0 {
			return errors.New("Trakt historical batch has an invalid mapped episode")
		}
		if _, duplicate := wanted[coordinate]; duplicate {
			return errors.New("Trakt historical batch maps multiple source episodes to the same destination")
		}
		episode.Season, episode.Number = coordinate.Season, coordinate.Number
		wanted[coordinate] = episode
		scope = append(scope, coordinate)
	}
	if len(scope) == 0 {
		return outbox.ErrSuperseded
	}
	sort.Slice(scope, func(i, j int) bool {
		if scope[i].Season != scope[j].Season {
			return scope[i].Season < scope[j].Season
		}
		return scope[i].Number < scope[j].Number
	})
	var beforePlays []*gotrakt.HistoryItem
	current, err := readBatchHistory(ctx, client, item, scope, &beforePlays)
	if err != nil {
		return fmt.Errorf("read Trakt history before batch: %w", err)
	}
	before := current
	saved, err := d.db.GetUndoSnapshot(ctx, item.ID)
	if err != nil {
		return err
	}
	if saved != nil {
		if saved.TargetMediaID != "" && item.TargetMediaID != "" && saved.TargetMediaID != item.TargetMediaID {
			return fmt.Errorf("trakt historical batch retry destination %s does not match saved undo target %s", item.TargetMediaID, saved.TargetMediaID)
		}
		if !saved.Before.WatchStateComplete {
			return errors.New("Trakt historical batch has no complete original history snapshot")
		}
		if saved.After.WatchStateComplete {
			owned := historyDifference(saved.After.HistoryIDs, saved.Before.HistoryIDs)
			if len(owned) > 0 && historyContains(current.HistoryIDs, owned) {
				return d.saveHistoryEventStates(ctx, client, item, withoutHistoryPlays(beforePlays, owned), beforePlays)
			}
			return errors.New("Trakt history changed after the confirmed batch")
		}
		before = saved.Before
	}
	for _, episode := range before.Episodes {
		delete(wanted, episode)
	}
	if len(wanted) == 0 {
		return outbox.ErrSuperseded
	}
	if saved != nil && !sameHistory(current.HistoryIDs, before.HistoryIDs) {
		if verifyErr := verifyBatchHistory(before, current, beforePlays, wanted); verifyErr != nil {
			return fmt.Errorf("Trakt history changed during an unconfirmed batch (%v); no duplicate import was attempted", verifyErr)
		}
		current.Episodes = append([]database.TrackerEpisode(nil), scope...)
		if err := d.db.ConfirmUndoSnapshot(ctx, item.ID, current); err != nil {
			return err
		}
		owned := historyDifference(current.HistoryIDs, before.HistoryIDs)
		return d.saveHistoryEventStates(ctx, client, item, withoutHistoryPlays(beforePlays, owned), beforePlays)
	}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: database.TrackerState{}}); err != nil {
		return err
	}
	show := &gotrakt.SyncShow{Title: item.SeriesTitle, IDs: ids}
	for _, coordinate := range scope {
		episode, missing := wanted[coordinate]
		if !missing {
			continue
		}
		if len(show.Seasons) == 0 || show.Seasons[len(show.Seasons)-1].Number != coordinate.Season {
			show.Seasons = append(show.Seasons, &gotrakt.SyncSeason{Number: coordinate.Season})
		}
		value := &gotrakt.SyncEpisode{Number: coordinate.Number}
		if episode.WatchedAt != nil {
			value.WatchedAt = episode.WatchedAt.UTC().Format(time.RFC3339Nano)
		} else {
			value.WatchedAt = "unknown"
		}
		season := show.Seasons[len(show.Seasons)-1]
		season.Episodes = append(season.Episodes, value)
	}
	result, _, writeErr := client.Sync.AddHistory(ctx, &gotrakt.SyncItems{Shows: []*gotrakt.SyncShow{show}})
	var afterPlays []*gotrakt.HistoryItem
	after, readErr := readBatchHistory(ctx, client, item, scope, &afterPlays)
	if readErr != nil {
		return fmt.Errorf("verify Trakt historical batch: %w", readErr)
	}
	if verifyErr := verifyBatchHistory(before, after, afterPlays, wanted); verifyErr != nil {
		if writeErr != nil {
			return fmt.Errorf("Trakt historical batch is unconfirmed: %w (verification: %v)", writeErr, verifyErr)
		}
		if result != nil && hasRejectedHistory(result.NotFound) {
			return fmt.Errorf("Trakt did not apply exactly the requested episode coordinates and watched dates: %w [provider_rejected_entries]: %s", verifyErr, formatRejectedHistory(result.NotFound))
		}
		return fmt.Errorf("Trakt did not apply exactly the requested episode coordinates and watched dates: %w", verifyErr)
	}
	if writeErr == nil && (result == nil || hasRejectedHistory(result.NotFound)) {
		return fmt.Errorf("Trakt rejected historical batch entries [provider_rejected_entries]: %s", formatRejectedHistory(result.NotFound))
	}
	after.Episodes = append([]database.TrackerEpisode(nil), scope...)
	if err := d.db.ConfirmUndoSnapshot(ctx, item.ID, after); err != nil {
		return err
	}
	return d.saveHistoryEventStates(ctx, client, item, beforePlays, afterPlays)
}

func batchHasDemonstratedIDIdentity(source []model.HistoryEpisode, suggestion *model.EpisodeSuggestion) bool {
	if suggestion == nil || suggestion.MappingKind != "same_numbering" || len(suggestion.Evidence) == 0 {
		return false
	}
	evidenceByID := make(map[int]model.EpisodeSuggestionEvidence, len(suggestion.Evidence))
	for _, ev := range suggestion.Evidence {
		if strings.EqualFold(ev.MatchedBy, "id") {
			evidenceByID[ev.SourceEpisode] = ev
		}
	}
	for _, ep := range source {
		if ep.Season != suggestion.SourceSeason {
			return false
		}
		ev, ok := evidenceByID[ep.Number]
		if !ok || ev.TargetEpisode != ep.Number {
			return false
		}
	}
	return true
}

func formatRejectedHistory(rejected map[string]any) string {
	if len(rejected) == 0 {
		return "entries not found"
	}
	var details []string
	for k, v := range rejected {
		if items, ok := v.([]any); ok && len(items) > 0 {
			var coords []string
			for _, item := range items {
				if m, ok := item.(map[string]any); ok {
					s, hasS := m["season"]
					e, hasE := m["number"]
					if hasS && hasE {
						coords = append(coords, fmt.Sprintf("S%vE%v", s, e))
					} else if id, hasID := m["ids"]; hasID {
						coords = append(coords, fmt.Sprintf("id:%v", id))
					}
				}
			}
			if len(coords) > 0 {
				details = append(details, fmt.Sprintf("%s (%d: %s)", k, len(items), strings.Join(coords, ", ")))
			} else {
				details = append(details, fmt.Sprintf("%s (%d)", k, len(items)))
			}
		} else if v != nil {
			details = append(details, fmt.Sprintf("%s: %v", k, v))
		}
	}
	if len(details) == 0 {
		return "rejected entries"
	}
	return strings.Join(details, "; ")
}

// Batch writes can span several coordinates. Preserve the complete show's ID
// baseline so an uncertain response cannot hide an unexpected play outside
// the selected episode set and cause another write on retry.
func readBatchHistory(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, scope []database.TrackerEpisode, plays *[]*gotrakt.HistoryItem) (database.TrackerState, error) {
	state, err := readHistory(ctx, client, item, scope, plays)
	if err != nil {
		return state, err
	}
	state.HistoryIDs = nil
	for _, play := range *plays {
		state.HistoryIDs = append(state.HistoryIDs, play.ID)
	}
	sort.Slice(state.HistoryIDs, func(i, j int) bool { return state.HistoryIDs[i] < state.HistoryIDs[j] })
	state.Exists = len(state.HistoryIDs) > 0
	return state, nil
}

func verifyBatchHistory(before, after database.TrackerState, plays []*gotrakt.HistoryItem, wanted map[database.TrackerEpisode]model.HistoryEpisode) error {
	if !after.WatchStateComplete {
		return errors.New("[history_read_incomplete] Trakt history read was incomplete or truncated; cannot verify batch")
	}
	if !historyContains(after.HistoryIDs, before.HistoryIDs) {
		missingIDs := historyDifference(before.HistoryIDs, after.HistoryIDs)
		if len(missingIDs) > 0 {
			return fmt.Errorf("[baseline_history_missing] %d pre-existing Trakt history record(s) missing after write (e.g. ID %d)", len(missingIDs), missingIDs[0])
		}
		return errors.New("[baseline_history_missing] pre-existing Trakt history records were modified or removed")
	}
	newIDs := historyDifference(after.HistoryIDs, before.HistoryIDs)
	if len(newIDs) < len(wanted) {
		return fmt.Errorf("[expected_episodes_missing] Trakt created %d new history record(s); expected %d", len(newIDs), len(wanted))
	}
	if len(newIDs) > len(wanted) {
		return fmt.Errorf("[unexpected_new_history_ids] Trakt created %d new history record(s); expected %d", len(newIDs), len(wanted))
	}
	owned := make(map[int64]bool, len(newIDs))
	for _, id := range newIDs {
		owned[id] = true
	}
	seen := make(map[database.TrackerEpisode]bool, len(wanted))
	for _, play := range plays {
		if play == nil || !owned[play.ID] {
			continue
		}
		if play.Episode == nil {
			return fmt.Errorf("[unexpected_episode_coordinates] Trakt history record %d has no episode coordinates", play.ID)
		}
		coordinate := database.TrackerEpisode{Season: play.Episode.Season, Number: play.Episode.Number}
		expected, ok := wanted[coordinate]
		if !ok {
			return fmt.Errorf("[unexpected_episode_coordinates] Trakt recorded unexpected episode S%02dE%02d (history ID %d)", coordinate.Season, coordinate.Number, play.ID)
		}
		if seen[coordinate] {
			return fmt.Errorf("[duplicate_play_in_batch] Trakt recorded duplicate play for S%02dE%02d (history ID %d)", coordinate.Season, coordinate.Number, play.ID)
		}
		if expected.WatchedAt != nil {
			at, err := time.Parse(time.RFC3339Nano, play.WatchedAt)
			if err != nil {
				return fmt.Errorf("[watched_at_mismatch] Trakt returned unparseable watched_at %q for S%02dE%02d: %v", play.WatchedAt, coordinate.Season, coordinate.Number, err)
			}
			if !at.UTC().Truncate(time.Minute).Equal(expected.WatchedAt.UTC().Truncate(time.Minute)) {
				return fmt.Errorf("[watched_at_mismatch] S%02dE%02d watched_at mismatch: expected %s; received %s", coordinate.Season, coordinate.Number, expected.WatchedAt.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339))
			}
		} else {
			if play.WatchedAt != "" && play.WatchedAt != "unknown" {
				return fmt.Errorf("[unknown_date_not_preserved] S%02dE%02d date mismatch: expected unknown date; received %s", coordinate.Season, coordinate.Number, play.WatchedAt)
			}
		}
		seen[coordinate] = true
	}
	if len(seen) < len(wanted) {
		var missing []string
		for c := range wanted {
			if !seen[c] {
				missing = append(missing, fmt.Sprintf("S%02dE%02d", c.Season, c.Number))
			}
		}
		sort.Strings(missing)
		return fmt.Errorf("[expected_episodes_missing] Trakt did not create plays for expected episode(s): %s", strings.Join(missing, ", "))
	}
	return nil
}

func exactBatchHistory(before, after database.TrackerState, plays []*gotrakt.HistoryItem, wanted map[database.TrackerEpisode]model.HistoryEpisode) bool {
	return verifyBatchHistory(before, after, plays, wanted) == nil
}
