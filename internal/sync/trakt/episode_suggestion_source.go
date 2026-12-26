package trakt

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	gojellyfin "github.com/dango-service/go-jellyfin"
	goplex "github.com/dango-service/go-plex"
	gotrakt "github.com/dango-service/go-trakt"
)

// ErrCatalogUnavailable indicates that the remote catalog could not be fetched due to network or timeout issues.
var ErrCatalogUnavailable = errors.New("trakt catalog is temporarily unavailable")

func (d *Dispatcher) sourceEpisodeCatalog(ctx context.Context, item *model.OutboxItem) ([]catalogEpisode, string, error) {
	catalog, server, err := d.sourceEpisodeCatalogWithMetadata(ctx, item)
	if err != nil {
		if catalog != nil && len(catalog.Episodes) > 0 {
			return catalog.Episodes, server, nil
		}
		return nil, server, err
	}
	return catalog.Episodes, server, nil
}

func (d *Dispatcher) hasSupportedSourceCatalog(ctx context.Context, item *model.OutboxItem) bool {
	if d == nil || d.db == nil || item == nil || item.ID == "" {
		return false
	}
	observation, err := d.db.GetPlaybackObservation(ctx, item.ID)
	if err != nil || observation == nil {
		return false
	}
	sk := observation.SourceKey
	return strings.HasPrefix(sk, "plex:") || strings.HasPrefix(sk, "jellyfin:") || strings.HasPrefix(sk, "silo:")
}

func (d *Dispatcher) sourceEpisodeCatalogWithMetadata(ctx context.Context, item *model.OutboxItem) (*EpisodeCatalog, string, error) {
	observation, err := d.db.GetPlaybackObservation(ctx, item.ID)
	if err != nil || observation == nil {
		return nil, "", errors.New("source playback catalog is unavailable")
	}
	if strings.HasPrefix(observation.SourceKey, "silo:") {
		return d.siloEpisodeCatalog(ctx, item, observation)
	}
	parts := strings.SplitN(observation.SourceKey, ":", 4)
	if len(parts) != 4 || (parts[0] != "plex" && parts[0] != "jellyfin") || !validSourceItemID(parts[2]) {
		return nil, "", errors.New("source playback has no supported catalog reference")
	}
	provider, connectionID, itemID := parts[0], parts[1], parts[2]
	connection, err := d.db.GetConnectionByID(ctx, connectionID, item.UserID)
	if err != nil || connection == nil || !connection.IsActive || connection.ServerType != provider {
		return nil, provider, errors.New("source connection is unavailable")
	}
	token, err := crypto.Decrypt(connection.ServerToken, d.encKey)
	if err != nil || token == "" {
		return nil, provider, errors.New("source connection credentials are unavailable")
	}

	switch provider {
	case "plex":
		client := goplex.NewClient(connection.ServerURL, token, goplex.WithHTTPClient(d.httpClient))
		metadata, _, err := client.Library.GetMetadata(ctx, itemID)
		if err != nil || metadata == nil || metadata.Type != "episode" || metadata.ParentIndex != item.SeasonNumber || metadata.Index != item.EpisodeNumber {
			return nil, provider, errors.New("source episode coordinates could not be verified")
		}
		seriesID := metadata.GrandparentRatingKey.String()
		if seriesID == "" {
			seriesID = metadata.ParentRatingKey.String()
		}
		if !validSourceItemID(seriesID) {
			return nil, provider, errors.New("source episode has no series catalog")
		}

		showOrder := OrderUnknown
		showTitle := metadata.GrandparentTitle

		episodes, _, err := client.Library.GetAllLeaves(ctx, seriesID)
		if err != nil {
			return nil, provider, errors.New("source episode catalog could not be read")
		}

		catalog := &EpisodeCatalog{
			Provider:       "plex",
			ShowID:         seriesID,
			ShowTitle:      showTitle,
			Order:          showOrder,
			Coverage:       CoveragePartial,
			CoverageReason: "local_library_subset",
			FetchedAt:      time.Now().UTC(),
			Seasons:        make(map[int]SeasonCoverage),
		}

		seasonCounts := make(map[int]int)
		detailAttempts := 0
		enrichedCount := 0
		const maxEpisodeDetailFetches = 50
		for _, ep := range episodes {
			if ep.Type != "episode" || ep.Index <= 0 || ep.ParentIndex < 0 {
				continue
			}
			seasonCounts[ep.ParentIndex]++
			ids := make(map[string]string)
			// Only the episode's direct GUIDs are evidence. The helper methods
			// also examine its parents and can return the show's identity.
			for _, guid := range append(ep.Guids, goplex.Guid{ID: ep.Guid}) {
				addEpisodeID(ids, guid.Scheme(), guid.Value())
			}
			compTitles := make(map[string]string)
			if ep.Title != "" {
				compTitles["display"] = ep.Title
			}
			if ep.OriginalTitle != "" {
				compTitles["original"] = ep.OriginalTitle
			}
			airedDate := ep.OriginallyAvailableAt
			duration := ep.Duration
			ratingKey := ep.RatingKey.String()
			if len(ids) == 0 && ep.ParentIndex == item.SeasonNumber && ratingKey != "" && validSourceItemID(ratingKey) {
				if ep.Index == metadata.Index {
					for _, guid := range append(metadata.Guids, goplex.Guid{ID: metadata.Guid}) {
						addEpisodeID(ids, guid.Scheme(), guid.Value())
					}
					if airedDate == "" && metadata.OriginallyAvailableAt != "" {
						airedDate = metadata.OriginallyAvailableAt
					}
					if duration == 0 && metadata.Duration > 0 {
						duration = metadata.Duration
					}
				} else if detailAttempts < maxEpisodeDetailFetches {
					if err := ctx.Err(); err != nil {
						break
					}
					detailAttempts++
					detail, _, err := client.Library.GetMetadata(ctx, ratingKey)
					if err == nil && detail != nil && detail.Type == "episode" &&
						detail.ParentIndex == ep.ParentIndex && detail.Index == ep.Index {
						parentKey := detail.GrandparentRatingKey.String()
						if parentKey == "" {
							parentKey = detail.ParentRatingKey.String()
						}
						if parentKey == seriesID || seriesID == "" {
							enrichedCount++
							for _, guid := range append(detail.Guids, goplex.Guid{ID: detail.Guid}) {
								addEpisodeID(ids, guid.Scheme(), guid.Value())
							}
							if airedDate == "" && detail.OriginallyAvailableAt != "" {
								airedDate = detail.OriginallyAvailableAt
							}
							if duration == 0 && detail.Duration > 0 {
								duration = detail.Duration
							}
						}
					}
				}
			} else if ep.Index == metadata.Index && ep.ParentIndex == metadata.ParentIndex {
				if len(ids) == 0 {
					for _, guid := range append(metadata.Guids, goplex.Guid{ID: metadata.Guid}) {
						addEpisodeID(ids, guid.Scheme(), guid.Value())
					}
				}
				if airedDate == "" && metadata.OriginallyAvailableAt != "" {
					airedDate = metadata.OriginallyAvailableAt
				}
				if duration == 0 && metadata.Duration > 0 {
					duration = metadata.Duration
				}
			}
			catalog.Episodes = append(catalog.Episodes, catalogEpisode{
				Season:           ep.ParentIndex,
				Number:           ep.Index,
				Title:            ep.Title,
				OriginalTitle:    ep.OriginalTitle,
				ComparisonTitles: compTitles,
				IDs:              ids,
				Order:            showOrder,
				AiredDate:        airedDate,
				DurationMs:       duration,
			})
		}
		for s, count := range seasonCounts {
			catalog.Seasons[s] = SeasonCoverage{
				SeasonNumber:      s,
				AvailableEpisodes: count,
				IsDefinitive:      false,
				TotalSource:       "observed_source_prefix",
			}
		}
		catalog.Episodes = sortedCatalog(catalog.Episodes)
		return catalog, provider, nil

	case "jellyfin":
		client := gojellyfin.NewClient(connection.ServerURL, token, gojellyfin.WithHTTPClient(d.httpClient))
		metadata, _, err := client.Library.GetItem(ctx, connection.RemoteUserID, itemID)
		if err != nil || metadata == nil || metadata.Type != "Episode" || metadata.ParentIndexNumber != item.SeasonNumber || metadata.IndexNumber != item.EpisodeNumber || metadata.SeriesID == "" {
			return nil, provider, errors.New("source episode coordinates could not be verified")
		}

		showOrder := OrderUnknown
		showTitle := metadata.SeriesName

		episodes, _, err := client.Library.GetEpisodes(ctx, metadata.SeriesID, connection.RemoteUserID)
		if err != nil {
			return nil, provider, errors.New("source episode catalog could not be read")
		}

		catalog := &EpisodeCatalog{
			Provider:       "jellyfin",
			ShowID:         metadata.SeriesID,
			ShowTitle:      showTitle,
			Order:          showOrder,
			Coverage:       CoveragePartial,
			CoverageReason: "local_library_subset",
			FetchedAt:      time.Now().UTC(),
			Seasons:        make(map[int]SeasonCoverage),
		}

		seasonCounts := make(map[int]int)
		for _, ep := range episodes {
			if ep.Type != "Episode" || ep.IndexNumber <= 0 || ep.ParentIndexNumber < 0 {
				continue
			}
			seasonCounts[ep.ParentIndexNumber]++
			ids := make(map[string]string)
			for p, value := range ep.ProviderIds {
				addEpisodeID(ids, p, value)
			}
			compTitles := make(map[string]string)
			if ep.Name != "" {
				compTitles["display"] = ep.Name
			}
			if ep.OriginalTitle != "" {
				compTitles["original"] = ep.OriginalTitle
			}
			airedDate := ep.PremiereDate
			duration := int64(ep.DurationSeconds() * 1000)
			if ep.IndexNumber == metadata.IndexNumber && ep.ParentIndexNumber == metadata.ParentIndexNumber {
				if airedDate == "" && metadata.PremiereDate != "" {
					airedDate = metadata.PremiereDate
				}
				if duration == 0 && metadata.RunTimeTicks > 0 {
					duration = int64(metadata.DurationSeconds() * 1000)
				}
			}
			catalog.Episodes = append(catalog.Episodes, catalogEpisode{
				Season:           ep.ParentIndexNumber,
				Number:           ep.IndexNumber,
				Title:            ep.Name,
				OriginalTitle:    ep.OriginalTitle,
				ComparisonTitles: compTitles,
				IDs:              ids,
				Order:            showOrder,
				AiredDate:        airedDate,
				DurationMs:       duration,
			})
		}
		for s, count := range seasonCounts {
			catalog.Seasons[s] = SeasonCoverage{
				SeasonNumber:      s,
				AvailableEpisodes: count,
				IsDefinitive:      false,
				TotalSource:       "observed_source_prefix",
			}
		}
		catalog.Episodes = sortedCatalog(catalog.Episodes)
		return catalog, provider, nil
	}
	return nil, provider, errors.New("unsupported source media connection")
}

func traktEpisodeCatalog(ctx context.Context, client *gotrakt.Client, ids gotrakt.IDs) ([]catalogEpisode, error) {
	catalog, err := traktEpisodeCatalogWithMetadata(ctx, client, ids)
	if err != nil {
		if catalog != nil && len(catalog.Episodes) > 0 {
			return catalog.Episodes, nil
		}
		return nil, err
	}
	return catalog.Episodes, nil
}

func traktEpisodeCatalogWithMetadata(ctx context.Context, client *gotrakt.Client, ids gotrakt.IDs) (*EpisodeCatalog, error) {
	showID := traktIDString(ids)
	if showID == "" {
		return nil, errors.New("trakt show ID cannot be empty")
	}

	seasons, resp, err := client.Shows.GetSeasons(ctx, showID)
	if err != nil {
		coverageReason := "fetch_error"
		if resp != nil && (resp.StatusCode == 404 || resp.StatusCode == 410) {
			coverageReason = "show_not_found"
		}
		return &EpisodeCatalog{
			Provider:       "trakt",
			ShowID:         showID,
			Coverage:       CoverageUnavailable,
			CoverageReason: coverageReason,
			FetchedAt:      time.Now().UTC(),
		}, fmt.Errorf("%w: %v", ErrCatalogUnavailable, err)
	}

	catalog := &EpisodeCatalog{
		Provider:       "trakt",
		ShowID:         showID,
		Order:          OrderAired,
		Coverage:       CoverageComplete,
		CoverageReason: "canonical_ended",
		FetchedAt:      time.Now().UTC(),
		Seasons:        make(map[int]SeasonCoverage),
	}

	hasIncompleteSeason := false
	hasOngoingSeason := false
	maxSeason := 0
	for _, s := range seasons {
		if s != nil && s.Number > maxSeason {
			maxSeason = s.Number
		}
	}

	for _, season := range seasons {
		if season == nil || season.Number < 0 {
			continue
		}
		epCount := len(season.Episodes)
		isDefinitive := true
		totalSource := "canonical_catalog"
		if season.EpisodeCount > 0 && epCount < season.EpisodeCount {
			isDefinitive = false
			hasIncompleteSeason = true
			if season.AiredEpisodes > 0 && season.AiredEpisodes < season.EpisodeCount {
				totalSource = "ongoing_series"
				hasOngoingSeason = true
			} else {
				totalSource = "partial_catalog"
			}
		} else if season.AiredEpisodes > 0 && epCount < season.AiredEpisodes {
			isDefinitive = false
			hasIncompleteSeason = true
			totalSource = "ongoing_series"
			hasOngoingSeason = true
		} else if season.EpisodeCount > 0 && season.AiredEpisodes > 0 && season.AiredEpisodes < season.EpisodeCount {
			isDefinitive = false
			hasIncompleteSeason = true
			totalSource = "ongoing_series"
			hasOngoingSeason = true
		}

		catalog.Seasons[season.Number] = SeasonCoverage{
			SeasonNumber:      season.Number,
			AiredEpisodes:     season.AiredEpisodes,
			AvailableEpisodes: epCount,
			IsDefinitive:      isDefinitive,
			TotalSource:       totalSource,
		}

		for _, ep := range season.Episodes {
			if ep == nil || ep.Number <= 0 {
				continue
			}
			identities := make(map[string]string)
			if ep.IDs.TVDB > 0 {
				identities["tvdb"] = strconv.Itoa(ep.IDs.TVDB)
			}
			if ep.IDs.TMDB > 0 {
				identities["tmdb"] = strconv.Itoa(ep.IDs.TMDB)
			}
			addEpisodeID(identities, "imdb", ep.IDs.IMDb)
			epSeason := season.Number
			if ep.Season > 0 {
				epSeason = ep.Season
			}
			compTitles := make(map[string]string)
			if ep.Title != "" {
				compTitles["en"] = ep.Title
			}
			for _, tr := range ep.Translations {
				if tr != nil && tr.Title != "" && tr.Language != "" {
					compTitles[strings.ToLower(tr.Language)] = tr.Title
				}
			}
			isEpComplete := isDefinitive
			if season.EpisodeCount > 0 && epCount < season.EpisodeCount {
				isEpComplete = false
			}
			if season.AiredEpisodes > 0 && epCount < season.AiredEpisodes {
				isEpComplete = false
			}
			catalog.Episodes = append(catalog.Episodes, catalogEpisode{
				Season:           epSeason,
				Number:           ep.Number,
				Title:            ep.Title,
				ComparisonTitles: compTitles,
				IDs:              identities,
				TotalInSeason:    season.EpisodeCount,
				IsComplete:       isEpComplete,
				Order:            OrderAired,
				AiredDate:        ep.FirstAired,
				DurationMs:       int64(ep.Runtime * 60 * 1000),
			})
		}
	}
	if hasIncompleteSeason {
		catalog.Coverage = CoveragePartial
		if hasOngoingSeason {
			catalog.CoverageReason = "ongoing_series"
		} else {
			catalog.CoverageReason = "partial_catalog"
		}
	}
	catalog.Episodes = sortedCatalog(catalog.Episodes)
	return catalog, nil
}

func addEpisodeID(ids map[string]string, provider, value string) {
	provider, value = strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(value)
	switch provider {
	case "tvdb", "tmdb":
		if number, err := strconv.Atoi(value); err == nil && number > 0 {
			ids[provider] = strconv.Itoa(number)
		}
	case "imdb":
		if strings.HasPrefix(value, "tt") && validSourceItemID(value) {
			ids[provider] = value
		}
	}
}

func validSourceItemID(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for _, char := range value {
		if !unicode.IsLetter(char) && !unicode.IsDigit(char) && char != '-' && char != '_' {
			return false
		}
	}
	return true
}
