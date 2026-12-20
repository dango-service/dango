package simkl

import (
	"context"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	goanilist "github.com/dango-service/go-anilist"
)

type externalID struct {
	kind, value   string
	mappedEpisode int
}

// externalIDs keeps anime-entry IDs ahead of show IDs. Source episode ranges
// select the correct MAL/AniList entry when a TVDB season contains split cours.
func (d *Dispatcher) externalIDs(item *model.OutboxItem, mapped *mappings.Entry) []externalID {
	ids := make([]externalID, 0, 10)
	hasAnimeID := false
	anime := strings.EqualFold(item.MediaType, "anime")
	provider, sourceID, _ := strings.Cut(strings.ToLower(strings.TrimSpace(item.MediaItemID)), ":")
	for _, kind := range []string{"mal", "anilist", "anidb", "tvdb", "tmdb", "imdb"} {
		add := func(value string, episode int) {
			if value == "" {
				return
			}
			for _, previous := range ids {
				if previous.kind == kind && previous.value == value {
					return
				}
			}
			ids = append(ids, externalID{kind: kind, value: value, mappedEpisode: episode})
			if kind == "mal" || kind == "anilist" || kind == "anidb" {
				hasAnimeID = true
			}
		}
		// A known anime entry is more specific than a whole-show TVDB/TMDB ID.
		// Falling back to that show's first season would discard this evidence.
		if anime && (kind == "tvdb" || kind == "tmdb" || kind == "imdb") && hasAnimeID {
			break
		}
		if d.db != nil && (kind == "mal" || kind == "anilist") {
			res, err := d.db.ResolveOverrideForItem(context.Background(), item.UserID, item.MediaItemID, item.SeriesTitle, kind, item.MediaType, item.SeasonNumber, item.EpisodeNumber)
			if err == nil && res.Matched && res.Action != "skip" && res.TargetID != "" {
				add(res.TargetID, 0)
				continue
			}
		}
		if anime && (kind == "mal" || kind == "anilist") && d.mappingsSvc != nil {
			entry, id, _, episode, review := d.mappingsSvc.ResolveEpisodeMappingByProvider(provider, sourceID, kind, item.SeasonNumber, item.EpisodeNumber)
			if !review && entry != nil && entry.HasMappedEpisode(item.EpisodeNumber) && id != "" {
				add(id, episode)
				// Do not append a stale target or an arbitrary entry-level ID.
				continue
			}
		}
		for _, candidate := range []string{item.TargetMediaID, item.MediaItemID} {
			prefix, value, _ := strings.Cut(strings.TrimSpace(candidate), ":")
			prefix = strings.ToLower(prefix)
			if prefix == "myanimelist" {
				prefix = "mal"
			}
			if prefix == kind {
				episode := 0
				if candidate == item.MediaItemID && (kind == "mal" || kind == "anilist" || kind == "anidb") {
					episode = item.EpisodeNumber
				}
				add(value, episode)
			}
		}
		if mapped != nil {
			switch kind {
			case "mal", "anilist":
				if id, _, ok := mapped.FindTarget(kind, item.EpisodeNumber); ok {
					add(id, 0)
				}
			case "anidb":
				add(mapped.AniDBID, 0)
			case "tvdb":
				add(mapped.TVDBID, 0)
			case "tmdb":
				add(mapped.TMDBID, 0)
			case "imdb":
				add(mapped.IMDbID, 0)
			}
		}
	}
	return ids
}

// Catalog lookups run anonymously via SharedCatalogService (or injected unit-test stub)
// and accept both MAL and AniList IDs without requiring an AniList user token.
func (d *Dispatcher) catalogTitles(ctx context.Context, ids []externalID) (*mappings.Entry, int) {
	if d.catalogSvc == nil && d.catalog == nil {
		return nil, 0
	}
	for _, source := range ids {
		id, err := strconv.Atoi(source.value)
		if err != nil || id <= 0 {
			continue
		}
		if source.kind != "mal" && source.kind != "anilist" {
			continue
		}
		if d.catalogSvc != nil {
			rec, lookupErr := d.catalogSvc.LookupRecord(ctx, source.kind+":"+source.value, "anime")
			if lookupErr == nil && rec != nil {
				title := rec.RomajiTitle
				if title == "" {
					title = rec.Title
				}
				entry := &mappings.Entry{Title: title, AniListID: rec.AniListID, MALID: rec.MALID}
				if rec.EnglishTitle != "" {
					entry.Synonyms = append(entry.Synonyms, rec.EnglishTitle)
				}
				if rec.NativeTitle != "" {
					entry.Synonyms = append(entry.Synonyms, rec.NativeTitle)
				}
				entry.Synonyms = append(entry.Synonyms, rec.Synonyms...)
				return entry, rec.Year
			}
			continue
		}
		var media *goanilist.Media
		switch source.kind {
		case "mal":
			media, _, err = d.catalog.GetByIDMal(ctx, id)
		case "anilist":
			media, _, err = d.catalog.GetByID(ctx, id)
		}
		if err != nil || media == nil {
			continue
		}
		entry := &mappings.Entry{Title: media.Title.Romaji, AniListID: media.ID}
		if media.IDMal != nil {
			entry.MALID = *media.IDMal
		}
		if media.Title.English != nil {
			entry.Synonyms = append(entry.Synonyms, *media.Title.English)
		}
		if media.Title.Native != nil {
			entry.Synonyms = append(entry.Synonyms, *media.Title.Native)
		}
		entry.Synonyms = append(entry.Synonyms, media.Synonyms...)
		year := 0
		if media.SeasonYear != nil {
			year = *media.SeasonYear
		}
		return entry, year
	}
	return nil, 0
}
