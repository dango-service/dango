package simkl

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/resolution"
	gosimkl "github.com/dango-service/go-simkl"
)

func (d *Dispatcher) mapHistoryBatch(ctx context.Context, client *gosimkl.Client, source *model.OutboxItem, ids gosimkl.IDs, batch []model.HistoryEpisode, evidence *catalogResolutionEvidence) ([]model.HistoryEpisode, error) {
	result := make([]model.HistoryEpisode, 0, len(batch))
	seen := make(map[[2]int]bool)
	for _, episode := range batch {
		probe := *source
		probe.SeasonNumber, probe.EpisodeNumber = episode.Season, episode.Number
		targetID, explicit := "", false
		res, err := d.db.ResolveOverrideForItem(ctx, source.UserID, source.MediaItemID, source.SeriesTitle, "simkl", source.MediaType, episode.Season, episode.Number)
		if err != nil {
			return nil, err
		}
		if res.Matched && !database.IsIdentityOnlyOverride(res.Rule) {
			if res.Action == "skip" {
				continue
			}
			database.ApplyOverride(&probe, res.Rule)
			targetID, explicit = res.TargetID, true
		} else if strings.EqualFold(source.MediaType, "anime") {
			targetID, explicit, err = resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, &probe, "simkl")
			if err != nil {
				return nil, err
			}
		}
		if strings.EqualFold(source.MediaType, "anime") && !explicit {
			original := probe
			explicit, err = applyProviderEpisodeMapping(ctx, client, &original, &probe, ids.PrimaryID(), evidence)
			if err != nil {
				return nil, err
			}
		}
		if strings.EqualFold(source.MediaType, "anime") && !explicit {
			candidateID := ""
			if ids.PrimaryID() > 0 {
				candidateID = strconv.Itoa(ids.PrimaryID())
			}
			failedMember := *source
			failedMember.SeasonNumber = episode.Season
			failedMember.EpisodeNumber = episode.Number
			if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &failedMember, "simkl", candidateID, source.SeriesTitle, source.Year, 1); err != nil {
				return nil, err
			}
			return nil, resolution.EpisodeMappingReviewError(d.mappingsSvc, &failedMember, "simkl", candidateID)
		}
		if targetID != "" && targetID != strconv.Itoa(ids.PrimaryID()) {
			return nil, fmt.Errorf("Simkl history batch spans different catalog entries; its source episodes need separate mappings")
		}
		season := probe.SeasonNumber
		if strings.EqualFold(source.MediaType, "anime") {
			season = nativeAnimeSeason(season)
		}
		coordinate := [2]int{season, probe.EpisodeNumber}
		if season < 0 || probe.EpisodeNumber <= 0 || seen[coordinate] {
			return nil, fmt.Errorf("Simkl history batch contains conflicting destination episodes")
		}
		seen[coordinate] = true
		result = append(result, model.HistoryEpisode{Season: season, Number: probe.EpisodeNumber, WatchedAt: episode.WatchedAt})
	}
	if len(result) == 0 {
		return nil, outbox.ErrSuperseded
	}
	return result, nil
}
