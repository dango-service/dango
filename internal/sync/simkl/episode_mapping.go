package simkl

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

// Catalogs are scoped to one dispatch, shared by its parent and batch members.
// Never retain account state or an unbounded franchise cache on the dispatcher.
type animeEpisodeCatalog struct {
	tvdbID   string
	episodes []*gosimkl.Episode
}

func sourceTVDBID(item *model.OutboxItem) string {
	provider, id, ok := strings.Cut(strings.TrimSpace(item.MediaItemID), ":")
	if !ok || !strings.EqualFold(provider, "tvdb") {
		return ""
	}
	if n, err := strconv.Atoi(id); err == nil && n > 0 {
		return strconv.Itoa(n)
	}
	return ""
}

// applyProviderEpisodeMapping uses SIMKL's per-episode TVDB coordinates, never
// a title comparison or the mere existence of the same native episode number.
func applyProviderEpisodeMapping(ctx context.Context, client *gosimkl.Client, source, target *model.OutboxItem, id int, evidence *catalogResolutionEvidence) (bool, error) {
	tvdbID := sourceTVDBID(source)
	if id <= 0 || tvdbID == "" || source.SeasonNumber < 0 || source.EpisodeNumber <= 0 || evidence.ambiguousEpisodes {
		return false, nil
	}
	if evidence.animeCatalogs == nil {
		evidence.animeCatalogs = make(map[int]*animeEpisodeCatalog)
	}
	cat, loaded := evidence.animeCatalogs[id]
	if !loaded {
		meta, _, err := client.Anime.GetByID(ctx, id)
		if err != nil && !gosimkl.IsNotFound(err) {
			return false, fmt.Errorf("read Simkl anime %d for episode correspondence: %w", id, err)
		}
		cat = &animeEpisodeCatalog{}
		if err == nil && meta != nil && meta.IDs.PrimaryID() == id && (meta.Type == "" || strings.EqualFold(meta.Type, "anime")) {
			cat.tvdbID = meta.IDs.TVDB
			if cat.tvdbID == tvdbID {
				cat.episodes, _, err = client.Anime.GetEpisodes(ctx, id)
				if err != nil && !gosimkl.IsNotFound(err) {
					return false, fmt.Errorf("read Simkl anime %d episode correspondence: %w", id, err)
				}
			}
		}
		evidence.animeCatalogs[id] = cat
	}
	if cat.tvdbID != tvdbID {
		return false, nil
	}
	var match *gosimkl.Episode
	for _, ep := range cat.episodes {
		if ep == nil || ep.TVDB == nil || ep.TVDB.Season == nil || *ep.TVDB.Season != source.SeasonNumber || ep.TVDB.Episode != source.EpisodeNumber {
			continue
		}
		if match != nil { // Even an apparently identical duplicate is ambiguous.
			return false, nil
		}
		match = ep
	}
	season, valid := catalogNativeSeason(match)
	if !valid {
		return false, nil
	}
	// A native coordinate must not be assigned to two different source episodes.
	for _, ep := range cat.episodes {
		s, ok := catalogNativeSeason(ep)
		if ep != match && ok && s == season && ep.Episode == match.Episode {
			return false, nil
		}
	}
	target.SeasonNumber, target.EpisodeNumber = season, match.Episode
	return true, nil
}

func catalogNativeSeason(ep *gosimkl.Episode) (int, bool) {
	if ep == nil || ep.Episode <= 0 || ep.Season < 0 || ep.Season > 1 {
		return 0, false
	}
	switch strings.ToLower(ep.Type) {
	case "episode":
		if ep.SeasonKnown && ep.Season != 1 {
			return 0, false
		}
		return 1, true
	case "special":
		return 0, !ep.SeasonKnown || ep.Season == 0
	case "":
		return ep.Season, ep.SeasonKnown
	default:
		return 0, false
	}
}

// A TVDB parent search can return multiple cours. Inspect a bounded set and
// authorize only a unique episode match, rather than choosing its first season.
func selectProviderEpisodeCandidate(ctx context.Context, client *gosimkl.Client, source *model.OutboxItem, results []*gosimkl.SearchResult, rejected map[string]bool, evidence *catalogResolutionEvidence) (*gosimkl.SearchResult, *model.OutboxItem, error) {
	const maxCandidates = 12
	seen := make(map[int]bool)
	var selected *gosimkl.SearchResult
	var mapped *model.OutboxItem
	for _, result := range results {
		if result == nil || result.IDs.PrimaryID() <= 0 || !simklResultMatchesType(result.Type, "anime") || rejected[strconv.Itoa(result.IDs.PrimaryID())] || seen[result.IDs.PrimaryID()] {
			continue
		}
		seen[result.IDs.PrimaryID()] = true
		if len(seen) > maxCandidates {
			evidence.ambiguousEpisodes = true
			return nil, nil, nil
		}
		probe := *source
		ok, err := applyProviderEpisodeMapping(ctx, client, source, &probe, result.IDs.PrimaryID(), evidence)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			if selected != nil {
				evidence.ambiguousEpisodes = true
				return nil, nil, nil
			}
			selected, mapped = result, &probe
		}
	}
	return selected, mapped, nil
}
