package resolution

import (
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

// CanContinueAnimeMapping permits a missing regular episode only when the
// community mapping is an unambiguous, contiguous 1:1 prefix for this season.
// Catalog totals bound progress. When the total is unknown, only the next
// unmapped episode can extend an ongoing series. Specials and splits need review.
func CanContinueAnimeMapping(svc *mappings.Service, item *model.OutboxItem, tracker, targetID string, total int, status string) bool {
	if svc == nil || !svc.IsLoaded() || item == nil || item.SeasonNumber <= 0 || item.EpisodeNumber <= 0 || targetID == "" {
		return false
	}
	provider, sourceID, ok := strings.Cut(strings.ToLower(strings.TrimSpace(item.MediaItemID)), ":")
	if !ok {
		return false
	}
	entry, _, season, _, needsReview := svc.ResolveEpisodeMappingByProvider(provider, sourceID, tracker, item.SeasonNumber, item.EpisodeNumber)
	if entry == nil || !needsReview || season != item.SeasonNumber || entry.HasMappedEpisode(item.EpisodeNumber) {
		return false
	}
	if finishedCatalog(status) && (total <= 0 || item.EpisodeNumber > total) {
		return false
	}
	if total <= 0 && !ongoingCatalog(status) {
		return false
	}
	if total > 0 && item.EpisodeNumber > total {
		return false
	}

	tracker = strings.ToLower(tracker)
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	end := 0
	matched := false
	for _, target := range entry.Targets {
		if len(target.EpMap) == 0 && len(target.EpRanges) == 0 {
			continue
		}
		if len(target.EpMap) != 0 || len(target.EpRanges) != 1 {
			return false
		}
		r := target.EpRanges[0]
		if r.SourceStart != 1 || r.TargetStart != 1 || r.SourceEnd <= 0 || r.TargetEnd != r.SourceEnd {
			return false
		}
		if end != 0 && end != r.SourceEnd {
			return false
		}
		end = r.SourceEnd
		if strings.EqualFold(target.Tracker, tracker) {
			if target.ID != targetID {
				return false
			}
			matched = true
		}
	}
	if !matched || item.EpisodeNumber <= end {
		return false
	}
	if total <= 0 && item.EpisodeNumber > end+1 {
		return false
	}
	// Do not infer a continuation when this source episode is mapped as a
	// special in the community graph.
	if provider == "tvdb" {
		if special := svc.FindByTVDB(sourceID, 0); special != nil && special.HasMappedEpisode(item.EpisodeNumber) {
			return false
		}
	}
	return true
}

// ExceedsKnownAnimeTotal requires a proven 1:1 source prefix before comparing
// unmapped source coordinates to a catalog total for the same target.
func ExceedsKnownAnimeTotal(svc *mappings.Service, item *model.OutboxItem, tracker, targetID string, total int) bool {
	if svc == nil || !svc.IsLoaded() || item == nil || item.SeasonNumber <= 0 || total <= 0 || item.EpisodeNumber <= total {
		return false
	}
	provider, id, ok := strings.Cut(strings.ToLower(strings.TrimSpace(item.MediaItemID)), ":")
	if !ok {
		return false
	}
	entry, _, season, _, _ := svc.ResolveEpisodeMappingByProvider(provider, id, tracker, item.SeasonNumber, item.EpisodeNumber)
	if entry == nil || season != item.SeasonNumber || entry.HasMappedEpisode(item.EpisodeNumber) {
		return false
	}
	if provider == "tvdb" {
		if special := svc.FindByTVDB(id, 0); special != nil && special.HasMappedEpisode(item.EpisodeNumber) {
			return false
		}
	}
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	matched, end := false, 0
	for _, target := range entry.Targets {
		if len(target.EpMap) == 0 && len(target.EpRanges) == 0 {
			continue
		}
		if len(target.EpMap) != 0 || len(target.EpRanges) != 1 {
			return false
		}
		r := target.EpRanges[0]
		if r.SourceStart != 1 || r.TargetStart != 1 || r.SourceEnd <= 0 || r.TargetEnd != r.SourceEnd || end != 0 && end != r.SourceEnd {
			return false
		}
		end = r.SourceEnd
		if strings.EqualFold(target.Tracker, tracker) && target.ID == targetID {
			matched = true
		}
	}
	return matched
}

func finishedCatalog(status string) bool {
	switch strings.ToLower(status) {
	case "finished", "finished_airing":
		return true
	}
	return false
}

func ongoingCatalog(status string) bool {
	switch strings.ToLower(status) {
	case "releasing", "currently_airing":
		return true
	}
	return false
}

func CatalogID(item *model.OutboxItem, tracker string) string {
	if item == nil {
		return ""
	}
	for _, raw := range []string{item.TargetMediaID, item.MediaItemID} {
		prefix, id, ok := strings.Cut(raw, ":")
		if ok && (strings.EqualFold(prefix, tracker) || (tracker == "mal" && strings.EqualFold(prefix, "myanimelist"))) {
			if n, err := strconv.Atoi(id); err == nil && n > 0 {
				return id
			}
		}
	}
	return ""
}
