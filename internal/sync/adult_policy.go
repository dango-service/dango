package sync

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/catalogcache"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	ani "github.com/dango-service/go-anilist"
	mal "github.com/dango-service/go-myanimelist"
)

// adultContentPolicy is evaluated immediately before each tracker write.
func (m *MultiDispatcher) adultContentPolicy(ctx context.Context, item *model.OutboxItem, tracker string) (bool, error) {
	if m.db == nil {
		return false, nil
	}
	_, mediaType := parseOutboxOperation(item.MediaType)
	rules, err := m.db.GetSyncRules(ctx, item.UserID)
	if err != nil {
		return false, err
	}
	if rules == nil || !(mediaType == "anime" && rules.PrivateAdultAnime || model.IsReadingMediaType(mediaType) && rules.PrivateAdultReading) {
		return false, nil
	}

	source := item.MediaItemID
	pairAni, pairMAL, isPair := model.ReadingPair(source)
	if isPair {
		source = fmt.Sprintf("anilist:%d", pairAni)
	}
	if !strings.HasPrefix(source, "mal:") && !strings.HasPrefix(source, "anilist:") {
		source = item.TargetMediaID
	}
	if !strings.HasPrefix(source, "mal:") && !strings.HasPrefix(source, "anilist:") && m.builtins != nil && m.builtins.Catalog != nil {
		id, lookupErr := m.builtins.Catalog.ResolveCrossIdentityScoped(ctx, item.MediaItemID, mediaType, "anilist")
		if lookupErr == nil && id != "" {
			source = "anilist:" + strings.TrimPrefix(id, "anilist:")
		}
	}
	parts := strings.SplitN(source, ":", 2)
	if len(parts) != 2 || (parts[0] != "mal" && parts[0] != "anilist") {
		return false, fmt.Errorf("%w: adult content policy: catalog identity unavailable", outbox.ErrSuperseded)
	}
	id, err := strconv.Atoi(parts[1])
	if err != nil || id <= 0 {
		return false, fmt.Errorf("%w: adult content policy: invalid catalog identity", outbox.ErrSuperseded)
	}
	mediaKind := ani.MediaTypeAnime
	mediaNS := "anime"
	if model.IsReadingMediaType(mediaType) {
		mediaKind = ani.MediaTypeManga
		mediaNS = "manga"
	}
	cacheKey := fmt.Sprintf("adult:%s:%s:%d", mediaNS, parts[0], id)
	if m.catalogCache != nil {
		if cached, fresh, cacheErr := m.catalogCache.GetFresh(ctx, cacheKey, time.Now().UTC()); cacheErr == nil && fresh && cached != nil && cached.Record.IsAdult != nil {
			adult := *cached.Record.IsAdult
			if !adult {
				return false, nil
			}
			if cached.Record.AniListID == 0 {
				return false, fmt.Errorf("%w: adult content has no AniList entry", outbox.ErrSuperseded)
			}
			if tracker != "anilist" {
				return false, fmt.Errorf("%w: adult content is restricted to AniList by profile settings", outbox.ErrSuperseded)
			}
			return true, nil
		}
	}

	opts := append([]ani.ClientOption(nil), m.anilistOpts...)
	client := ani.NewClient(m.httpClient, opts...)
	var media *ani.Media
	if parts[0] == "anilist" {
		media, _, err = client.Media.GetByID(ctx, id)
	} else {
		media, _, err = client.Media.GetByIDMalWithType(ctx, id, mediaKind)
	}
	if err != nil && !errors.Is(err, ani.ErrNotFound) {
		return false, fmt.Errorf("adult content policy: AniList lookup: %w", err)
	}
	adult := false
	availableOnAniList := err == nil && media != nil
	var aniRecord contracts.CatalogRecord
	if err == nil && media != nil {
		if media.Type != mediaKind {
			return false, errors.New("adult content policy: catalog type mismatch")
		}
		if parts[0] == "anilist" && media.ID != id || parts[0] == "mal" && (media.IDMal == nil || *media.IDMal != id) {
			return false, errors.New("adult content policy: catalog identity mismatch")
		}
		if media.IsAdult == nil {
			return false, errors.New("adult content policy: AniList classification unavailable")
		}
		adult = *media.IsAdult
		isAdultVal := adult
		aniRecord = contracts.CatalogRecord{
			Provider:      "anilist",
			ID:            strconv.Itoa(media.ID),
			MediaType:     mediaNS,
			AniListID:     media.ID,
			Title:         media.Title.Romaji,
			ReleaseStatus: string(media.Status),
			IsAdult:       &isAdultVal,
		}
		if media.IDMal != nil {
			aniRecord.MALID = *media.IDMal
		}
		if media.Episodes != nil {
			aniRecord.TotalEpisodes = *media.Episodes
		}
		if media.Chapters != nil {
			aniRecord.TotalChapters = *media.Chapters
		}
		if media.Volumes != nil {
			aniRecord.TotalVolumes = *media.Volumes
		}
	} else {
		if parts[0] != "mal" {
			malID := ""
			if isPair {
				malID = strconv.Itoa(pairMAL)
			} else if strings.HasPrefix(item.TargetMediaID, "mal:") {
				malID = strings.TrimPrefix(item.TargetMediaID, "mal:")
			} else {
				return false, fmt.Errorf("%w: adult content policy: AniList entry and MAL identity unavailable", outbox.ErrSuperseded)
			}
			id, err = strconv.Atoi(malID)
			if err != nil || id <= 0 {
				return false, fmt.Errorf("%w: adult content policy: invalid MAL identity", outbox.ErrSuperseded)
			}
		}
		auth, authErr := m.db.GetTrackerAuth(ctx, item.UserID, "myanimelist")
		if authErr != nil || auth == nil || auth.ClientID == "" {
			auth, authErr = m.db.GetTrackerAuth(ctx, item.UserID, "mal")
		}
		if authErr != nil || auth == nil || auth.ClientID == "" {
			return false, errors.New("adult content policy: MAL client ID unavailable")
		}
		options := append([]mal.ClientOption{mal.WithHTTPClient(m.httpClient)}, m.malOpts...)
		malClient := mal.NewClient(auth.ClientID, options...)
		var nsfw, rating string
		var genres []mal.Genre
		if mediaKind == ani.MediaTypeAnime {
			entry, _, e := malClient.Anime.GetByID(ctx, id, "nsfw,rating,genres")
			if e != nil {
				return false, fmt.Errorf("adult content policy: MAL lookup: %w", e)
			}
			nsfw, rating, genres = entry.NSFW, entry.Rating, entry.Genres
		} else {
			entry, _, e := malClient.Manga.GetByID(ctx, id, "nsfw,genres")
			if e != nil {
				return false, fmt.Errorf("adult content policy: MAL lookup: %w", e)
			}
			nsfw, genres = entry.NSFW, entry.Genres
		}
		nsfw = strings.ToLower(strings.TrimSpace(nsfw))
		rating = strings.ToLower(strings.TrimSpace(rating))
		adult = nsfw == "black" || nsfw == "gray" || rating == "r+" || rating == "r_plus" || rating == "rx"
		for _, genre := range genres {
			if strings.EqualFold(genre.Name, "hentai") || strings.EqualFold(genre.Name, "erotica") {
				adult = true
			}
		}
		if !adult && nsfw != "white" {
			return false, errors.New("adult content policy: MAL classification unavailable")
		}
		isAdultVal := adult
		aniRecord = contracts.CatalogRecord{
			Provider:  "mal",
			ID:        strconv.Itoa(id),
			MediaType: mediaNS,
			MALID:     id,
			IsAdult:   &isAdultVal,
		}
	}
	if m.catalogCache != nil && aniRecord.IsAdult != nil {
		_ = m.catalogCache.Upsert(ctx, catalogcache.Entry{
			CacheKey:  cacheKey,
			Record:    aniRecord,
			CheckedAt: time.Now().UTC(),
		})
	}
	if !adult {
		return false, nil
	}
	if !availableOnAniList {
		return false, fmt.Errorf("%w: adult content has no AniList entry", outbox.ErrSuperseded)
	}
	if tracker != "anilist" {
		return false, fmt.Errorf("%w: adult content is restricted to AniList by profile settings", outbox.ErrSuperseded)
	}
	return true, nil
}
