package jellyfin

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	jfconn "github.com/dango-service/dango/internal/connections/jellyfin"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	jfsdk "github.com/dango-service/go-jellyfin"
)

// Module implements contracts.LibraryModule for Jellyfin.
type Module struct {
	opts []jfsdk.ClientOption
}

// NewModule constructs a Jellyfin library module.
func NewModule(opts ...jfsdk.ClientOption) *Module {
	return &Module{
		opts: append([]jfsdk.ClientOption(nil), opts...),
	}
}

// Describe returns static metadata and capabilities for Jellyfin.
func (m *Module) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "jellyfin",
		Role:        contracts.RoleLibrary,
		DisplayName: "Jellyfin",
		Aliases:     []string{"emby"},
		Description: "Jellyfin media server integration for playback sessions, library scans, and webhooks",
		WebsiteURL:  "https://jellyfin.org",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:       []contracts.MediaType{contracts.MediaTypeShow, contracts.MediaTypeMovie, contracts.MediaTypeAnime},
			AuthFlows:        []contracts.AuthFlow{contracts.AuthFlowAPIKey, contracts.AuthFlowDirectToken},
			SupportsScrobble: true,
			SupportsRatings:  true,
		},
	}
}

// OpenConnection returns an active connection wrapper for the provided binding.
func (m *Module) OpenConnection(_ context.Context, binding contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	if strings.TrimSpace(binding.ServerURL) == "" {
		return nil, fmt.Errorf("%w: jellyfin connection missing server URL", contracts.ErrPermanentConfig)
	}
	if strings.TrimSpace(binding.ProfileID) == "" {
		return nil, fmt.Errorf("%w: jellyfin connection missing profile ID", contracts.ErrPermanentConfig)
	}
	svc := jfconn.NewService("dango", m.opts...)
	return &Connection{
		module:        m,
		binding:       binding,
		service:       svc,
		itemCache:     make(map[string]*jfsdk.BaseItemDto),
		ancestorCache: make(map[string][]jfsdk.BaseItemDto),
	}, nil
}

// Connection represents an active connection session to a Jellyfin server.
type Connection struct {
	module        *Module
	binding       contracts.ConnectionBinding
	service       *jfconn.Service
	cacheMu       sync.Mutex
	itemCache     map[string]*jfsdk.BaseItemDto
	ancestorCache map[string][]jfsdk.BaseItemDto
}

func (c *Connection) Descriptor() contracts.ProviderDescriptor {
	return c.module.Describe()
}

func (c *Connection) Service() *jfconn.Service {
	return c.service
}

func (c *Connection) cacheKey(itemID string) string {
	return c.binding.ServerURL + "|" + c.binding.ConnectionID + "|" + c.binding.ProfileID + "|" + itemID
}

func (c *Connection) fetchItem(ctx context.Context, itemID string) (*jfsdk.BaseItemDto, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, fmt.Errorf("jellyfin reader: empty item ID")
	}
	key := c.cacheKey(itemID)
	c.cacheMu.Lock()
	if cached, ok := c.itemCache[key]; ok {
		c.cacheMu.Unlock()
		if cached == nil {
			return nil, fmt.Errorf("jellyfin reader: item %q unavailable", itemID)
		}
		return cached, nil
	}
	c.cacheMu.Unlock()

	item, err := c.service.GetItem(ctx, c.binding.ServerURL, c.binding.Token, c.binding.ProfileID, itemID)
	c.cacheMu.Lock()
	if err == nil && item != nil {
		c.itemCache[key] = item
	}
	c.cacheMu.Unlock()
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, fmt.Errorf("jellyfin reader: empty metadata for item %q", itemID)
	}
	return item, nil
}

func (c *Connection) fetchAncestors(ctx context.Context, itemID string) ([]jfsdk.BaseItemDto, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, nil
	}
	key := c.cacheKey(itemID)
	c.cacheMu.Lock()
	if cached, ok := c.ancestorCache[key]; ok {
		c.cacheMu.Unlock()
		return cached, nil
	}
	c.cacheMu.Unlock()

	ancestors, err := c.service.GetAncestors(ctx, c.binding.ServerURL, c.binding.Token, c.binding.ProfileID, itemID)
	if err != nil {
		return nil, err
	}
	c.cacheMu.Lock()
	c.ancestorCache[key] = ancestors
	for i := range ancestors {
		a := ancestors[i]
		if a.ID != "" {
			if _, exists := c.itemCache[c.cacheKey(a.ID)]; !exists {
				copyA := a
				c.itemCache[c.cacheKey(a.ID)] = &copyA
			}
		}
	}
	c.cacheMu.Unlock()
	return ancestors, nil
}

// ReadObservations fetches paginated played items for the bound Jellyfin profile via go-jellyfin.
func (c *Connection) ReadObservations(ctx context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	if strings.TrimSpace(c.binding.ServerURL) == "" || strings.TrimSpace(c.binding.ProfileID) == "" || c.service == nil {
		return contracts.ObservationPage{}, contracts.ErrNotSupported
	}

	start := 0
	if trimmed := strings.TrimSpace(req.Cursor); trimmed != "" {
		parsed, err := strconv.Atoi(trimmed)
		if err != nil || parsed < 0 {
			return contracts.ObservationPage{}, fmt.Errorf("jellyfin reader: invalid pagination cursor %q", req.Cursor)
		}
		start = parsed
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}

	page, err := c.service.GetPlayedItems(ctx, c.binding.ServerURL, c.binding.Token, c.binding.ProfileID, start, limit)
	if err != nil {
		return contracts.ObservationPage{}, fmt.Errorf("jellyfin reader: get played items: %w", err)
	}
	if page == nil {
		return contracts.ObservationPage{Observations: nil, HasMore: false}, nil
	}

	allowedScopes := effectiveScopes(c.binding.Scopes, c.binding.ConnectionID, req.LibraryID)
	threshold := req.PlaybackThreshold
	if threshold > 1 {
		threshold = threshold / 100.0
	}
	if threshold <= 0 || threshold > 1 {
		threshold = 0.85
	}

	var result contracts.ObservationPage
	result.RawPageCount, result.RawPageTokens = jellyfinRawPageSignature(page.Items)
	obs := make([]model.PlaybackObservation, 0, len(page.Items))
	for i := range page.Items {
		item := &page.Items[i]
		if strings.TrimSpace(item.ID) == "" || !jellyfinSavedPlaybackComplete(item, threshold) {
			continue
		}

		var watchedAt *time.Time
		lastPlayed := ""
		playCount := 0
		var playedPct float64
		if item.UserData != nil {
			lastPlayed = strings.TrimSpace(item.UserData.LastPlayedDate)
			playCount = item.UserData.PlayCount
			playedPct = item.UserData.PlayedPercentage
			if lastPlayed != "" {
				if parsed, parseErr := time.Parse(time.RFC3339Nano, lastPlayed); parseErr == nil {
					if !req.Since.IsZero() && !parsed.After(req.Since) {
						continue
					}
					if !req.Until.IsZero() && parsed.After(req.Until) {
						continue
					}
					utc := parsed.UTC()
					watchedAt = &utc
				}
			}
		}

		// When an episode from GetPlayedItems omitted ParentId (and full item details such as tags
		// or parent hierarchy are missing), consult full item metadata before policy filtering.
		fullItem := item
		itemMetaVerified := true
		itemMetaErr := ""
		if strings.TrimSpace(item.ParentID) == "" && (req.VerifyExclusions || len(allowedScopes) > 0) {
			loaded, loadErr := c.fetchItem(ctx, item.ID)
			if loadErr != nil {
				itemMetaVerified = false
				itemMetaErr = loadErr.Error()
				result.IncompleteCoverage = true
				result.CoverageWarnings = append(result.CoverageWarnings, fmt.Sprintf("jellyfin item %s metadata unavailable: %v", item.ID, loadErr))
			} else if loaded != nil {
				merged := *item
				if strings.TrimSpace(merged.ParentID) == "" {
					merged.ParentID = loaded.ParentID
				}
				if strings.TrimSpace(merged.SeriesID) == "" {
					merged.SeriesID = loaded.SeriesID
				}
				if strings.TrimSpace(merged.SeriesName) == "" {
					merged.SeriesName = loaded.SeriesName
				}
				if strings.TrimSpace(merged.Name) == "" {
					merged.Name = loaded.Name
				}
				if strings.TrimSpace(merged.Type) == "" {
					merged.Type = loaded.Type
				}
				if merged.ProductionYear == 0 {
					merged.ProductionYear = loaded.ProductionYear
				}
				if merged.ParentIndexNumber == 0 {
					merged.ParentIndexNumber = loaded.ParentIndexNumber
				}
				if merged.IndexNumber == 0 {
					merged.IndexNumber = loaded.IndexNumber
				}
				if merged.RunTimeTicks == 0 {
					merged.RunTimeTicks = loaded.RunTimeTicks
				}
				merged.Tags = appendUniqueStrings(merged.Tags, loaded.Tags...)
				merged.Genres = appendUniqueStrings(merged.Genres, loaded.Genres...)
				if len(merged.ProviderIds) == 0 && len(loaded.ProviderIds) > 0 {
					merged.ProviderIds = loaded.ProviderIds
				}
				fullItem = &merged
			}
		}

		// 1. Ancestry-based library scope verification (FINAL-03)
		libID, libTitle, seriesFromWalk, allowed, scopeErr := c.verifyLibraryScope(ctx, fullItem, allowedScopes)
		if scopeErr != nil {
			result.IncompleteCoverage = true
			result.CoverageWarnings = append(result.CoverageWarnings, scopeErr.Error())
			if len(allowedScopes) > 0 && !req.VerifyExclusions {
				return contracts.ObservationPage{
					Observations:       obs,
					IncompleteCoverage: true,
					CoverageWarnings:   result.CoverageWarnings,
				}, scopeErr
			}
			// Preserve coverage warning in observation so checkpoint won't advance on metadata outage
			obs = append(obs, buildIncompleteObservation(fullItem, watchedAt, lastPlayed, playCount, playedPct, req.Trigger != "webhook", scopeErr.Error()))
			continue
		}
		if len(allowedScopes) > 0 && !allowed {
			continue
		}

		// 2. Series vs Episode Identity Separation (FINAL-02)
		built, warn := c.buildObservation(ctx, fullItem, seriesFromWalk, libID, libTitle, watchedAt, lastPlayed, playCount, playedPct, req.Trigger != "webhook", itemMetaVerified, itemMetaErr)
		if warn != "" {
			result.IncompleteCoverage = true
			result.CoverageWarnings = append(result.CoverageWarnings, warn)
		}
		obs = append(obs, built)
	}

	nextOffset := start + len(page.Items)
	hasMore := false
	nextCursor := ""
	if len(page.Items) > 0 {
		if page.TotalRecordCount > 0 {
			hasMore = nextOffset < page.TotalRecordCount
		} else if len(page.Items) == limit {
			hasMore = true
		}
		if hasMore {
			nextCursor = strconv.Itoa(nextOffset)
		}
	}

	result.Observations = obs
	result.NextCursor = nextCursor
	result.HasMore = hasMore
	return result, nil
}

func (c *Connection) verifyLibraryScope(ctx context.Context, item *jfsdk.BaseItemDto, allowedScopes []string) (libID string, libTitle string, foundSeries *jfsdk.BaseItemDto, allowed bool, err error) {
	if len(allowedScopes) == 0 {
		return "", "", nil, true, nil
	}

	curr := item
	var sawCollectionFolder *jfsdk.BaseItemDto
	for hop := 0; hop < 8 && curr != nil; hop++ {
		if strings.EqualFold(curr.Type, "Series") && foundSeries == nil {
			foundSeries = curr
		}
		if strings.EqualFold(curr.Type, "CollectionFolder") {
			sawCollectionFolder = curr
			if scopeMatchesItem(allowedScopes, curr) {
				return curr.ID, curr.Name, foundSeries, true, nil
			}
			// Reached an explicit root library that is not in allowedScopes.
			return curr.ID, curr.Name, foundSeries, false, nil
		}
		if hop > 0 && scopeMatchesItem(allowedScopes, curr) {
			return curr.ID, curr.Name, foundSeries, true, nil
		}
		parentID := strings.TrimSpace(curr.ParentID)
		if parentID == "" {
			break
		}
		parent, fetchErr := c.fetchItem(ctx, parentID)
		if fetchErr != nil {
			return "", "", foundSeries, false, fmt.Errorf("jellyfin reader: verify parent %q for item %s: %w", parentID, item.ID, fetchErr)
		}
		curr = parent
	}

	// Fallback: inspect GetAncestors when ParentId traversal ended before reaching a CollectionFolder.
	ancestors, ancErr := c.fetchAncestors(ctx, item.ID)
	if ancErr == nil && len(ancestors) > 0 {
		for i := range ancestors {
			anc := &ancestors[i]
			if strings.EqualFold(anc.Type, "Series") && foundSeries == nil {
				copyS := *anc
				foundSeries = &copyS
			}
			if strings.EqualFold(anc.Type, "CollectionFolder") {
				sawCollectionFolder = anc
				if scopeMatchesItem(allowedScopes, anc) {
					return anc.ID, anc.Name, foundSeries, true, nil
				}
			} else if scopeMatchesItem(allowedScopes, anc) {
				return anc.ID, anc.Name, foundSeries, true, nil
			}
		}
		if sawCollectionFolder != nil {
			return sawCollectionFolder.ID, sawCollectionFolder.Name, foundSeries, false, nil
		}
	}

	if ancErr != nil {
		return "", "", foundSeries, false, fmt.Errorf("jellyfin reader: cannot verify library scope for item %s: %w", item.ID, ancErr)
	}
	return "", "", foundSeries, false, fmt.Errorf("jellyfin reader: cannot verify library membership for item %s (missing parent hierarchy)", item.ID)
}

func (c *Connection) buildObservation(
	ctx context.Context,
	item *jfsdk.BaseItemDto,
	seriesHint *jfsdk.BaseItemDto,
	libID, libTitle string,
	watchedAt *time.Time,
	lastPlayed string,
	playCount int,
	playedPct float64,
	historical bool,
	itemMetaVerified bool,
	itemMetaErr string,
) (model.PlaybackObservation, string) {
	sourceKey := sourceKeyFor(item.ID, lastPlayed, playCount)
	if strings.EqualFold(item.Type, "Movie") {
		movieIDs := providerIDsMap(item.ProviderIds)
		mediaItemID := firstCatalogID(movieIDs)
		if mediaItemID == "" {
			mediaItemID = "jellyfin:" + strings.TrimSpace(item.ID)
		}
		return model.PlaybackObservation{
			MediaType:     "movie",
			MediaItemID:   mediaItemID,
			SeriesTitle:   strings.TrimSpace(item.Name),
			Year:          item.ProductionYear,
			SeasonNumber:  1,
			EpisodeNumber: 1,
			SourceKey:     sourceKey,
			WatchedAt:     watchedAt,
			Historical:    historical,
			ScanMeta: &model.ObservationScanMetadata{
				SourceMediaType:   "movie",
				OriginKind:        "history",
				ExternalItemID:    strings.TrimSpace(item.ID),
				EpisodeTitle:      strings.TrimSpace(item.Name),
				LibraryID:         libID,
				LibraryTitle:      libTitle,
				Genres:            append([]string(nil), item.Genres...),
				Tags:              append([]string(nil), item.Tags...),
				SeriesProviderIDs: movieIDs,
				PlayCount:         playCount,
				PlayedPercentage:  playedPct,
				Completed:         true,
				MetadataVerified:  itemMetaVerified,
				MetadataError:     itemMetaErr,
			},
		}, itemMetaErr
	}

	// Episode: NEVER elevate episode ProviderIds to series MediaItemID (FINAL-02).
	episodeIDs := providerIDsMap(item.ProviderIds)
	seriesItem := seriesHint
	seriesID := strings.TrimSpace(item.SeriesID)
	var warning string
	if seriesItem == nil && seriesID != "" {
		loaded, loadErr := c.fetchItem(ctx, seriesID)
		if loadErr != nil {
			warning = fmt.Sprintf("jellyfin reader: series %q metadata unavailable for episode %s: %v", seriesID, item.ID, loadErr)
		} else {
			seriesItem = loaded
		}
	}
	if seriesItem == nil && seriesID == "" {
		// Try resolving series from ParentID or GetAncestors when SeriesID is omitted.
		if strings.TrimSpace(item.ParentID) != "" {
			if parent, pErr := c.fetchItem(ctx, item.ParentID); pErr == nil && parent != nil {
				if strings.EqualFold(parent.Type, "Series") {
					seriesItem = parent
				} else if parent.SeriesID != "" {
					if sItem, sErr := c.fetchItem(ctx, parent.SeriesID); sErr == nil {
						seriesItem = sItem
					}
				} else if parent.ParentID != "" {
					if gp, gpErr := c.fetchItem(ctx, parent.ParentID); gpErr == nil && gp != nil && strings.EqualFold(gp.Type, "Series") {
						seriesItem = gp
					}
				}
			}
		}
		if seriesItem == nil && warning == "" {
			warning = fmt.Sprintf("jellyfin reader: episode %s missing SeriesId; cannot verify series identity", item.ID)
		}
	}

	seriesTitle := strings.TrimSpace(item.SeriesName)
	year := item.ProductionYear
	genres := append([]string(nil), item.Genres...)
	tags := append([]string(nil), item.Tags...)
	var seriesIDs map[string]string
	metadataVerified := itemMetaVerified && itemMetaErr == ""
	metadataErr := itemMetaErr
	if warning != "" && metadataErr == "" {
		metadataErr = warning
		metadataVerified = false
	}

	mediaItemID := ""
	if seriesItem != nil {
		if seriesTitle == "" {
			seriesTitle = strings.TrimSpace(seriesItem.Name)
		}
		if year == 0 && seriesItem.ProductionYear > 0 {
			year = seriesItem.ProductionYear
		}
		genres = appendUniqueStrings(genres, seriesItem.Genres...)
		tags = appendUniqueStrings(tags, seriesItem.Tags...)
		seriesIDs = providerIDsMap(seriesItem.ProviderIds)
		mediaItemID = firstCatalogID(seriesIDs)
		if mediaItemID == "" && strings.TrimSpace(seriesItem.ID) != "" {
			mediaItemID = "jellyfin:" + strings.TrimSpace(seriesItem.ID)
		}
		if libTitle == "" && seriesItem.ParentID != "" {
			// Preserve library metadata if available
			if libItem, lErr := c.fetchItem(ctx, seriesItem.ParentID); lErr == nil && libItem != nil && strings.EqualFold(libItem.Type, "CollectionFolder") {
				libID = libItem.ID
				libTitle = libItem.Name
			}
		}
	}
	if seriesTitle == "" {
		seriesTitle = strings.TrimSpace(item.Name)
	}

	mediaType := "show"
	if isJellyfinAnime(seriesTitle, item.Name, genres, tags) {
		mediaType = "anime"
	}

	return model.PlaybackObservation{
		MediaType:     mediaType,
		MediaItemID:   mediaItemID,
		SeriesTitle:   seriesTitle,
		Year:          year,
		SeasonNumber:  item.ParentIndexNumber,
		EpisodeNumber: item.IndexNumber,
		SourceKey:     sourceKey,
		WatchedAt:     watchedAt,
		Historical:    historical,
		ScanMeta: &model.ObservationScanMetadata{
			SourceMediaType:    "episode",
			OriginKind:         "history",
			ExternalItemID:     strings.TrimSpace(item.ID),
			EpisodeTitle:       strings.TrimSpace(item.Name),
			SeriesKey:          strings.TrimSpace(item.SeriesID),
			LibraryID:          libID,
			LibraryTitle:       libTitle,
			Genres:             genres,
			Tags:               tags,
			SeriesProviderIDs:  seriesIDs,
			EpisodeProviderIDs: episodeIDs,
			PlayCount:          playCount,
			PlayedPercentage:   playedPct,
			Completed:          true,
			MetadataVerified:   metadataVerified,
			MetadataError:      metadataErr,
		},
	}, warning
}

func buildIncompleteObservation(item *jfsdk.BaseItemDto, watchedAt *time.Time, lastPlayed string, playCount int, playedPct float64, historical bool, errMsg string) model.PlaybackObservation {
	mediaType := "show"
	if strings.EqualFold(item.Type, "Movie") {
		mediaType = "movie"
	}
	return model.PlaybackObservation{
		MediaType:     mediaType,
		SeriesTitle:   strings.TrimSpace(item.SeriesName),
		Year:          item.ProductionYear,
		SeasonNumber:  item.ParentIndexNumber,
		EpisodeNumber: item.IndexNumber,
		SourceKey:     sourceKeyFor(item.ID, lastPlayed, playCount),
		WatchedAt:     watchedAt,
		Historical:    historical,
		ScanMeta: &model.ObservationScanMetadata{
			OriginKind:       "history",
			ExternalItemID:   strings.TrimSpace(item.ID),
			EpisodeTitle:     strings.TrimSpace(item.Name),
			PlayCount:        playCount,
			PlayedPercentage: playedPct,
			MetadataVerified: false,
			MetadataError:    errMsg,
		},
	}
}

// NormalizeWebhookObservation converts a Jellyfin webhook payload into a normalized PlaybackObservation.
func NormalizeWebhookObservation(payload *jfsdk.WebhookPayload, targetUser string) (*model.PlaybackObservation, error) {
	ev, err := jfconn.NormalizeWebhook(payload, targetUser)
	if err != nil {
		return nil, err
	}
	mediaItemID := firstNonEmptyID(
		prefixedID("tvdb", ev.TVDB),
		prefixedID("tmdb", ev.TMDB),
		prefixedID("anidb", ev.AniDB),
		prefixedID("imdb", ev.IMDb),
		prefixedID("anilist", ev.AniList),
		prefixedID("mal", ev.MAL),
	)
	if mediaItemID == "" && ev.RatingKey != "" {
		mediaItemID = "jellyfin:" + ev.RatingKey
	}
	return &model.PlaybackObservation{
		MediaType:     ev.MediaType,
		MediaItemID:   mediaItemID,
		SeriesTitle:   ev.SeriesTitle,
		Year:          ev.Year,
		SeasonNumber:  ev.SeasonNumber,
		EpisodeNumber: ev.EpisodeNumber,
		SourceKey:     ev.RatingKey,
		Historical:    false,
	}, nil
}

func jellyfinSavedPlaybackComplete(item *jfsdk.BaseItemDto, threshold float64) bool {
	if item == nil || !item.IsPlayed() {
		return false
	}
	if threshold > 1 {
		threshold = threshold / 100.0
	}
	if threshold <= 0 || threshold > 1 {
		threshold = 0.85
	}
	// Played remains true during a rewatch; a new resume position still has to
	// cross this viewing's threshold before LastPlayedDate becomes an occurrence.
	if position := item.UserData.PlaybackPositionTicks; position > 0 {
		return item.UserData.PlayCount > 0 && item.RunTimeTicks > 0 && float64(position)/float64(item.RunTimeTicks) >= threshold
	}
	return true
}

func sourceKeyFor(itemID, lastPlayed string, playCount int) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ""
	}
	if lastPlayed != "" || playCount > 0 {
		return fmt.Sprintf("jellyfin:%s:%s:%d", itemID, lastPlayed, playCount)
	}
	return "jellyfin:" + itemID
}

func providerIDsMap(ids jfsdk.ProviderIds) map[string]string {
	out := make(map[string]string)
	if v := strings.TrimSpace(ids.TVDB()); v != "" {
		out["tvdb"] = v
	}
	if v := strings.TrimSpace(ids.TMDB()); v != "" {
		out["tmdb"] = v
	}
	if v := strings.TrimSpace(ids.IMDb()); v != "" {
		out["imdb"] = v
	}
	if v := strings.TrimSpace(ids.AniDB()); v != "" {
		out["anidb"] = v
	}
	if v := strings.TrimSpace(ids.AniList()); v != "" {
		out["anilist"] = v
	}
	if v := strings.TrimSpace(ids.MAL()); v != "" {
		out["mal"] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func firstCatalogID(ids map[string]string) string {
	for _, k := range []string{"tvdb", "tmdb", "imdb", "anidb", "anilist", "mal"} {
		if v := strings.TrimSpace(ids[k]); v != "" {
			return k + ":" + v
		}
	}
	return ""
}

func isJellyfinAnime(seriesTitle, itemName string, genres, tags []string) bool {
	if strings.Contains(strings.ToLower(seriesTitle), "anime") || strings.Contains(strings.ToLower(itemName), "anime") {
		return true
	}
	for _, g := range genres {
		if strings.EqualFold(strings.TrimSpace(g), "anime") {
			return true
		}
	}
	for _, tag := range tags {
		if strings.EqualFold(strings.TrimSpace(tag), "anime") {
			return true
		}
	}
	return false
}

func effectiveScopes(bindingScopes []string, connectionID, libraryID string) []string {
	var out []string
	for _, s := range bindingScopes {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if trimmed := strings.TrimSpace(libraryID); trimmed != "" && trimmed != connectionID && !slices.Contains(out, trimmed) {
		out = append(out, trimmed)
	}
	return out
}

func scopeMatchesItem(allowed []string, item *jfsdk.BaseItemDto) bool {
	if item == nil {
		return false
	}
	for _, s := range allowed {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if (item.ID != "" && strings.EqualFold(trimmed, strings.TrimSpace(item.ID))) ||
			(item.Name != "" && strings.EqualFold(trimmed, strings.TrimSpace(item.Name))) {
			return true
		}
	}
	return false
}

func appendUniqueStrings(dst []string, src ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, item := range dst {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			seen[strings.ToLower(trimmed)] = struct{}{}
		}
	}
	for _, item := range src {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, trimmed)
	}
	return dst
}

func prefixedID(prefix, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return prefix + ":" + value
}

func firstNonEmptyID(candidates ...string) string {
	for _, candidate := range candidates {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

func jellyfinRawPageSignature(items []jfsdk.BaseItemDto) (int, []string) {
	if len(items) == 0 {
		return 0, nil
	}
	tokenFor := func(item *jfsdk.BaseItemDto) string {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = fmt.Sprintf("%s|%s|%d|%d", strings.TrimSpace(item.Type), strings.TrimSpace(item.Name), item.ParentIndexNumber, item.IndexNumber)
		}
		if item.UserData != nil {
			lp := strings.TrimSpace(item.UserData.LastPlayedDate)
			return fmt.Sprintf("%s@%s#%d", id, lp, item.UserData.PlayCount)
		}
		return id
	}
	if len(items) <= 4 {
		tokens := make([]string, len(items))
		for i := range items {
			tokens[i] = tokenFor(&items[i])
		}
		return len(items), tokens
	}
	return len(items), []string{
		tokenFor(&items[0]),
		tokenFor(&items[1]),
		tokenFor(&items[len(items)-2]),
		tokenFor(&items[len(items)-1]),
	}
}
