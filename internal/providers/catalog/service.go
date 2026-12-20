package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/catalogcache"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/providers/contracts"
	goanilist "github.com/dango-service/go-anilist"
)

// SharedCatalogService implements contracts.CatalogService and contracts.CatalogSearchService
// using the local community mapping index, optional anonymous public catalog HTTP lookups, and an
// isolated read-only cache. It performs zero user authentication and never accesses user OAuth
// tokens or personal tracker accounts.
type SharedCatalogService struct {
	mappingsSvc *mappings.Service
	cacheStore  *catalogcache.Store
	httpClient  *http.Client
	anilistOpts []goanilist.ClientOption
	cacheMu     sync.RWMutex
	cache       map[string]cachedEntry
}

type cachedEntry struct {
	targetID  string
	title     string
	year      int
	record    *contracts.CatalogRecord
	expiresAt time.Time
}

// NewSharedCatalogService creates an anonymous catalog service instance backed by community mappings.
func NewSharedCatalogService(mappingsSvc *mappings.Service) *SharedCatalogService {
	return &SharedCatalogService{
		mappingsSvc: mappingsSvc,
		cache:       make(map[string]cachedEntry),
	}
}

// NewSharedCatalogServiceWithClient creates an anonymous catalog service capable of public remote
// metadata lookups without user credentials.
func NewSharedCatalogServiceWithClient(mappingsSvc *mappings.Service, httpClient *http.Client, anilistOpts ...goanilist.ClientOption) *SharedCatalogService {
	return &SharedCatalogService{
		mappingsSvc: mappingsSvc,
		httpClient:  httpClient,
		anilistOpts: append([]goanilist.ClientOption(nil), anilistOpts...),
		cache:       make(map[string]cachedEntry),
	}
}

// SetMappingsService injects or updates the community mapping index service.
func (s *SharedCatalogService) SetMappingsService(svc *mappings.Service) {
	s.mappingsSvc = svc
}

// SetCacheStore attaches the persistent catalog_cache.db store.
func (s *SharedCatalogService) SetCacheStore(store *catalogcache.Store) {
	s.cacheStore = store
}

// SetHTTPClient sets the anonymous HTTP client used for public metadata queries.
func (s *SharedCatalogService) SetHTTPClient(client *http.Client) {
	s.httpClient = client
}

// SetAniListClientOptions configures public AniList client options (e.g., mock base URLs in tests).
func (s *SharedCatalogService) SetAniListClientOptions(opts ...goanilist.ClientOption) {
	s.anilistOpts = append([]goanilist.ClientOption(nil), opts...)
}

// ResolveCrossIdentity translates an identifier (e.g. "tvdb:123", "anilist:456") to targetProvider.
// For namespaces whose IDs are shared across media types (such as MyAnimeList "mal:"), callers should
// use ResolveCrossIdentityScoped with an explicit mediaType ("anime" or "manga").
func (s *SharedCatalogService) ResolveCrossIdentity(ctx context.Context, sourceID string, targetProvider string) (string, error) {
	return s.ResolveCrossIdentityScoped(ctx, sourceID, "", targetProvider)
}

// ResolveCrossIdentityScoped translates an identifier scoped by mediaType ("anime", "manga", etc.)
// to targetProvider.
func (s *SharedCatalogService) ResolveCrossIdentityScoped(ctx context.Context, sourceID string, mediaType string, targetProvider string) (string, error) {
	if sourceID == "" {
		return "", fmt.Errorf("catalog service: empty source ID")
	}

	// Parse prefix:id
	parts := strings.SplitN(sourceID, ":", 2)
	prefix := strings.ToLower(strings.TrimSpace(parts[0]))
	val := strings.TrimSpace(parts[0])
	if len(parts) == 2 {
		val = strings.TrimSpace(parts[1])
	}
	if prefix == "myanimelist" {
		prefix = "mal"
	}

	ns, _, nsErr := normalizeCatalogMediaNamespace(mediaType)
	if nsErr != nil {
		return "", nsErr
	}
	if prefix == "mal" && ns == "" {
		return "", fmt.Errorf("catalog service: mediaType scope is required for MyAnimeList ID %q: %w", sourceID, contracts.ErrCatalogMissing)
	}

	normTarget := strings.ToLower(strings.TrimSpace(targetProvider))
	if normTarget == "mal" {
		normTarget = "myanimelist"
	}

	cacheKey := fmt.Sprintf("cross:%s:%s:%s->%s", ns, prefix, val, normTarget)
	s.cacheMu.RLock()
	if entry, ok := s.cache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
		s.cacheMu.RUnlock()
		return entry.targetID, nil
	}
	s.cacheMu.RUnlock()

	if s.mappingsSvc == nil && s.httpClient == nil && len(s.anilistOpts) == 0 {
		return "", contracts.ErrCatalogMissing
	}

	var entry *mappings.Entry
	if s.mappingsSvc != nil {
		switch prefix {
		case "tvdb":
			entry = s.mappingsSvc.FindByTVDB(val)
		case "tmdb":
			entry = s.mappingsSvc.FindByTMDB(val)
		case "anilist":
			aniID, _ := strconv.Atoi(val)
			if ns != "" {
				entry = s.mappingsSvc.FindByAniListForType(aniID, ns)
			} else {
				entry = s.mappingsSvc.FindByAniList(aniID)
			}
		case "mal":
			malID, _ := strconv.Atoi(val)
			var cand *mappings.Entry
			if ns != "" {
				cand = s.mappingsSvc.FindByMALForType(malID, ns)
			} else {
				cand = s.mappingsSvc.FindByMAL(malID)
			}
			if mappingsEntryMatchesNamespace(cand, ns) {
				entry = cand
			}
		}
		if entry != nil && ns != "" && !mappingsEntryMatchesNamespace(entry, ns) {
			entry = nil
		}
	}

	var targetID string
	if entry != nil {
		switch normTarget {
		case "anilist":
			if entry.AniListID > 0 {
				targetID = strconv.Itoa(entry.AniListID)
			}
		case "myanimelist":
			if entry.MALID > 0 {
				targetID = strconv.Itoa(entry.MALID)
			}
		case "tvdb":
			targetID = entry.TVDBID
		case "tmdb":
			targetID = entry.TMDBID
		}
	}

	if targetID == "" && s.cacheStore != nil {
		recKey := fmt.Sprintf("rec:%s:%s", ns, sourceID)
		switch prefix {
		case "anilist":
			recKey = fmt.Sprintf("rec:anilist:%s", val)
		case "mal":
			recKey = fmt.Sprintf("rec:mal:%s:%s", ns, val)
		}
		if cached, cacheErr := s.cacheStore.Get(ctx, recKey); cacheErr == nil && cached != nil {
			if normTarget == "anilist" && cached.Record.AniListID > 0 {
				targetID = strconv.Itoa(cached.Record.AniListID)
			} else if normTarget == "myanimelist" && cached.Record.MALID > 0 {
				targetID = strconv.Itoa(cached.Record.MALID)
			} else if rid := strings.TrimSpace(cached.RelatedIDs[normTarget]); rid != "" {
				targetID = rid
			}
		}
	}

	if targetID == "" && (normTarget == "anilist" || normTarget == "myanimelist") {
		if rec, err := s.LookupRecord(ctx, sourceID, ns); err == nil && rec != nil {
			if normTarget == "anilist" && rec.AniListID > 0 {
				targetID = strconv.Itoa(rec.AniListID)
			} else if normTarget == "myanimelist" && rec.MALID > 0 {
				targetID = strconv.Itoa(rec.MALID)
			}
		}
	}

	if targetID == "" {
		return "", contracts.ErrCatalogMissing
	}

	s.cacheMu.Lock()
	s.cache[cacheKey] = cachedEntry{
		targetID:  targetID,
		expiresAt: time.Now().Add(1 * time.Hour),
	}
	s.cacheMu.Unlock()

	return targetID, nil
}

// LookupMetadata retrieves title and year for an identifier without user authentication.
func (s *SharedCatalogService) LookupMetadata(ctx context.Context, id string, mediaType string) (string, int, error) {
	rec, err := s.LookupRecord(ctx, id, mediaType)
	if err != nil {
		return "", 0, err
	}
	if rec.Title == "" {
		return "", 0, contracts.ErrCatalogMissing
	}
	return rec.Title, rec.Year, nil
}

// LookupRecord resolves structured anonymous metadata (IDs, official titles, synonyms, year, covers)
// for a source identifier such as "anilist:123", "mal:456", or "tvdb:789".
// For MyAnimeList IDs ("mal:"), mediaType MUST specify either anime or manga scope; otherwise an
// ambiguity error wrapping contracts.ErrCatalogMissing is returned.
func (s *SharedCatalogService) LookupRecord(ctx context.Context, id string, mediaType string) (*contracts.CatalogRecord, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("catalog service: empty ID")
	}

	ns, aniMediaType, nsErr := normalizeCatalogMediaNamespace(mediaType)
	if nsErr != nil {
		return nil, nsErr
	}

	parts := strings.SplitN(id, ":", 2)
	val := strings.TrimSpace(parts[0])
	prefix := "tvdb"
	if len(parts) == 2 {
		prefix = strings.ToLower(strings.TrimSpace(parts[0]))
		val = strings.TrimSpace(parts[1])
	}
	if prefix == "myanimelist" {
		prefix = "mal"
	}
	if prefix == "mal" && ns == "" {
		return nil, fmt.Errorf("catalog service: mediaType scope is required for MyAnimeList ID %q: %w", id, contracts.ErrCatalogMissing)
	}

	cacheKey := fmt.Sprintf("rec:%s:%s", ns, id)
	switch prefix {
	case "anilist":
		cacheKey = fmt.Sprintf("rec:anilist:%s", val)
	case "mal":
		cacheKey = fmt.Sprintf("rec:mal:%s:%s", ns, val)
	}

	s.cacheMu.RLock()
	if entry, ok := s.cache[cacheKey]; ok && entry.record != nil && time.Now().Before(entry.expiresAt) {
		if ns != "" && entry.record.MediaType != "" {
			cachedNS, _, _ := normalizeCatalogMediaNamespace(entry.record.MediaType)
			if cachedNS != "" && cachedNS != ns {
				s.cacheMu.RUnlock()
				return nil, fmt.Errorf("catalog service: cached media type %q does not match requested %q for %s:%s: %w",
					entry.record.MediaType, ns, prefix, val, contracts.ErrCatalogMissing)
			}
		}
		cloned := cloneCatalogRecord(entry.record)
		s.cacheMu.RUnlock()
		return cloned, nil
	}
	s.cacheMu.RUnlock()

	if s.cacheStore != nil {
		if cached, fresh, cacheErr := s.cacheStore.GetFresh(ctx, cacheKey, time.Now().UTC()); cacheErr == nil && fresh && cached != nil {
			if ns != "" && cached.Record.MediaType != "" {
				cachedNS, _, _ := normalizeCatalogMediaNamespace(cached.Record.MediaType)
				if cachedNS != "" && cachedNS != ns {
					return nil, fmt.Errorf("catalog service: cached media type %q does not match requested %q for %s:%s: %w",
						cached.Record.MediaType, ns, prefix, val, contracts.ErrCatalogMissing)
				}
			}
			cloned := cloneCatalogRecord(&cached.Record)
			s.cacheMu.Lock()
			s.cache[cacheKey] = cachedEntry{
				record:    cloneCatalogRecord(cloned),
				expiresAt: time.Now().Add(1 * time.Hour),
			}
			s.cacheMu.Unlock()
			return cloned, nil
		}
	}

	var mapped *mappings.Entry
	if s.mappingsSvc != nil {
		switch prefix {
		case "tvdb":
			mapped = s.mappingsSvc.FindByTVDB(val)
		case "tmdb":
			mapped = s.mappingsSvc.FindByTMDB(val)
		case "anilist":
			aniID, _ := strconv.Atoi(val)
			if ns != "" {
				mapped = s.mappingsSvc.FindByAniListForType(aniID, ns)
			} else {
				mapped = s.mappingsSvc.FindByAniList(aniID)
			}
		case "mal":
			malID, _ := strconv.Atoi(val)
			var cand *mappings.Entry
			if ns != "" {
				cand = s.mappingsSvc.FindByMALForType(malID, ns)
			} else {
				cand = s.mappingsSvc.FindByMAL(malID)
			}
			if mappingsEntryMatchesNamespace(cand, ns) {
				mapped = cand
			}
		}
		if mapped != nil && ns != "" && !mappingsEntryMatchesNamespace(mapped, ns) {
			mapped = nil
		}
	}

	var aniMedia *goanilist.Media
	var mismatchErr error
	if (s.httpClient != nil || len(s.anilistOpts) > 0) && (prefix == "anilist" || prefix == "mal") {
		if numID, convErr := strconv.Atoi(val); convErr == nil && numID > 0 {
			aniClient := goanilist.NewClient(s.httpClient, s.anilistOpts...)
			var (
				media *goanilist.Media
				err   error
			)
			if prefix == "anilist" {
				media, _, err = aniClient.Media.GetByID(ctx, numID)
			} else {
				media, _, err = aniClient.Media.GetByIDMalWithType(ctx, numID, aniMediaType)
			}
			if err != nil && mapped == nil && !errors.Is(err, goanilist.ErrNotFound) {
				return nil, err
			}
			if err == nil && media != nil {
				if ns != "" && !aniMediaMatchesNamespace(media, ns) {
					mismatchErr = fmt.Errorf("catalog service: remote media type %q/%q does not match requested %q for %s:%s: %w",
						media.Type, media.Format, ns, prefix, val, contracts.ErrCatalogMissing)
				} else {
					aniMedia = media
				}
			}
		}
	}

	if mismatchErr != nil && mapped == nil {
		return nil, mismatchErr
	}

	rec := buildCatalogRecord(prefix, val, mapped, aniMedia)
	if rec == nil {
		return nil, contracts.ErrCatalogMissing
	}
	if rec.MediaType == "" {
		if mapped != nil && mapped.Type != "" {
			if normMapped, _, _ := normalizeCatalogMediaNamespace(mapped.Type); normMapped != "" {
				rec.MediaType = normMapped
			}
		} else if prefix == "mal" && ns != "" {
			rec.MediaType = ns
		}
	}

	s.cacheMu.Lock()
	s.cache[cacheKey] = cachedEntry{
		record:    cloneCatalogRecord(rec),
		expiresAt: time.Now().Add(1 * time.Hour),
	}
	s.cacheMu.Unlock()

	if s.cacheStore != nil {
		relIDs := make(map[string]string)
		if mapped != nil {
			if mapped.TVDBID != "" {
				relIDs["tvdb"] = mapped.TVDBID
			}
			if mapped.TMDBID != "" {
				relIDs["tmdb"] = mapped.TMDBID
			}
			if mapped.AniDBID != "" {
				relIDs["anidb"] = mapped.AniDBID
			}
			if mapped.IMDbID != "" {
				relIDs["imdb"] = mapped.IMDbID
			}
		}
		if rec.AniListID > 0 {
			relIDs["anilist"] = strconv.Itoa(rec.AniListID)
		}
		if rec.MALID > 0 {
			relIDs["myanimelist"] = strconv.Itoa(rec.MALID)
		}
		_ = s.cacheStore.Upsert(ctx, catalogcache.Entry{
			CacheKey:   cacheKey,
			Record:     *cloneCatalogRecord(rec),
			RelatedIDs: relIDs,
			CheckedAt:  time.Now().UTC(),
		})
	}

	return rec, nil
}

// SearchMetadata performs an anonymous title search against the public catalog.
func (s *SharedCatalogService) SearchMetadata(ctx context.Context, query string, mediaType string, limit int) ([]contracts.CatalogRecord, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if s.httpClient == nil && len(s.anilistOpts) == 0 {
		return nil, contracts.ErrCatalogMissing
	}
	if limit <= 0 {
		limit = 10
	}
	searchType := goanilist.MediaTypeAnime
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		searchType = goanilist.MediaTypeManga
	}
	aniClient := goanilist.NewClient(s.httpClient, s.anilistOpts...)
	results, _, err := aniClient.Media.Search(ctx, query, goanilist.WithType(searchType), goanilist.WithLimit(limit))
	if err != nil {
		return nil, err
	}
	records := make([]contracts.CatalogRecord, 0, len(results))
	for i := range results {
		if rec := mediaToCatalogRecord(&results[i]); rec != nil {
			records = append(records, *rec)
		}
	}
	return records, nil
}

func buildCatalogRecord(provider, id string, mapped *mappings.Entry, aniMedia *goanilist.Media) *contracts.CatalogRecord {
	var rec *contracts.CatalogRecord
	if aniMedia != nil {
		rec = mediaToCatalogRecord(aniMedia)
	}
	if rec == nil && mapped != nil {
		rec = &contracts.CatalogRecord{
			Provider:  provider,
			ID:        id,
			AniListID: mapped.AniListID,
			MALID:     mapped.MALID,
			Title:     mapped.Title,
			Synonyms:  append([]string(nil), mapped.Synonyms...),
		}
	} else if rec != nil && mapped != nil {
		if rec.MALID == 0 && mapped.MALID > 0 {
			rec.MALID = mapped.MALID
		}
		if rec.AniListID == 0 && mapped.AniListID > 0 {
			rec.AniListID = mapped.AniListID
		}
		if rec.Title == "" && mapped.Title != "" {
			rec.Title = mapped.Title
		}
		if len(mapped.Synonyms) > 0 {
			rec.Synonyms = append(rec.Synonyms, mapped.Synonyms...)
		}
	}
	if rec == nil {
		return nil
	}
	if rec.Title == "" && len(rec.Synonyms) == 0 && rec.EnglishTitle == "" && rec.RomajiTitle == "" && rec.AniListID == 0 && rec.MALID == 0 {
		return nil
	}
	return rec
}

func mediaToCatalogRecord(media *goanilist.Media) *contracts.CatalogRecord {
	if media == nil {
		return nil
	}
	rec := &contracts.CatalogRecord{
		Provider:    "anilist",
		ID:          strconv.Itoa(media.ID),
		AniListID:   media.ID,
		RomajiTitle: media.Title.Romaji,
		Synonyms:    append([]string(nil), media.Synonyms...),
	}
	switch media.Format {
	case goanilist.MediaFormatMovie:
		rec.VideoFormat = "movie"
	case goanilist.MediaFormatTV, goanilist.MediaFormatTVShort:
		rec.VideoFormat = "series"
	}
	if media.Type != "" {
		rec.MediaType = strings.ToLower(string(media.Type))
	} else if ns, _, err := normalizeCatalogMediaNamespace(string(media.Format)); err == nil && ns != "" {
		rec.MediaType = ns
	}
	if media.IDMal != nil {
		rec.MALID = *media.IDMal
	}
	if strings.EqualFold(string(media.Format), "NOVEL") {
		rec.MediaType = "novel"
	}
	if media.Title.English != nil {
		rec.EnglishTitle = *media.Title.English
	}
	if media.Title.Native != nil {
		rec.NativeTitle = *media.Title.Native
	}
	if rec.Title == "" {
		rec.Title = rec.RomajiTitle
	}
	if rec.Title == "" {
		rec.Title = rec.EnglishTitle
	}
	if media.SeasonYear != nil {
		rec.Year = *media.SeasonYear
	}
	rec.ReleaseStatus = strings.TrimSpace(string(media.Status))
	if media.Episodes != nil {
		rec.TotalEpisodes = *media.Episodes
	}
	if media.Chapters != nil {
		rec.TotalChapters = *media.Chapters
	}
	if media.Volumes != nil {
		rec.TotalVolumes = *media.Volumes
	}
	if media.IsAdult != nil {
		v := *media.IsAdult
		rec.IsAdult = &v
	}
	if media.CoverImage != nil {
		for _, imageURL := range []*string{media.CoverImage.ExtraLarge, media.CoverImage.Large, media.CoverImage.Medium} {
			if imageURL != nil && *imageURL != "" {
				rec.CoverURLs = append(rec.CoverURLs, *imageURL)
			}
		}
	}
	return rec
}

func cloneCatalogRecord(src *contracts.CatalogRecord) *contracts.CatalogRecord {
	if src == nil {
		return nil
	}
	copyRec := *src
	copyRec.Synonyms = append([]string(nil), src.Synonyms...)
	copyRec.CoverURLs = append([]string(nil), src.CoverURLs...)
	if src.IsAdult != nil {
		v := *src.IsAdult
		copyRec.IsAdult = &v
	}
	return &copyRec
}

var _ contracts.CatalogService = (*SharedCatalogService)(nil)
var _ contracts.CatalogSearchService = (*SharedCatalogService)(nil)

func normalizeCatalogMediaNamespace(mediaType string) (string, goanilist.MediaType, error) {
	trimmed := strings.ToLower(strings.TrimSpace(mediaType))
	switch trimmed {
	case "":
		return "", "", nil
	case "anime", "tv", "tv_short", "movie", "special", "ova", "ona", "music", "series", "show", "episode", "episodes":
		return "anime", goanilist.MediaTypeAnime, nil
	case "manga", "manhwa", "manhua", "novel", "light_novel", "one_shot", "oneshot", "doujinshi", "reading", "chapter", "chapters":
		return "manga", goanilist.MediaTypeManga, nil
	default:
		return "", "", fmt.Errorf("catalog service: unsupported mediaType %q: %w", mediaType, contracts.ErrCatalogMissing)
	}
}

func mappingsEntryMatchesNamespace(entry *mappings.Entry, ns string) bool {
	if entry == nil {
		return false
	}
	if ns == "" {
		return true
	}
	entryType := strings.TrimSpace(entry.Type)
	if entryType == "" {
		return ns == "anime"
	}
	entryNS, _, err := normalizeCatalogMediaNamespace(entryType)
	return err == nil && entryNS == ns
}

func aniMediaMatchesNamespace(media *goanilist.Media, ns string) bool {
	if media == nil {
		return false
	}
	if ns == "" {
		return true
	}
	if media.Type != "" {
		actualNS, _, err := normalizeCatalogMediaNamespace(string(media.Type))
		return err == nil && actualNS == ns
	}
	if media.Format != "" {
		actualNS, _, err := normalizeCatalogMediaNamespace(string(media.Format))
		return err == nil && actualNS == ns
	}
	return true
}
