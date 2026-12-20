package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/matcher"
	mal "github.com/dango-service/go-myanimelist"
)

type posterIDs struct {
	TVDB, IMDb, TMDB string
	AniList          int
	MAL              int
}

type posterSource struct {
	URL      string
	Provider string
	Headers  map[string]string
}

func posterCatalogType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "manga", "manhwa", "manhua", "novel", "light_novel", "oneshot", "one_shot", "doujinshi", "reading", "chapter", "chapters":
		return "manga"
	default:
		return "anime"
	}
}

// Retrieval fragments are never used as title-match evidence.
func posterSearchQueries(title string) []string {
	return matcher.ReadingTitleQueries([]string{title})
}

func posterThreshold(ctx context.Context, s *Server, userID string) int {
	if s != nil && s.db != nil && userID != "" {
		if rules, err := s.db.GetSyncRules(ctx, userID); err == nil && rules != nil {
			return rules.SearchFallbackThreshold
		}
	}
	return 85
}

// posterSearchAllowed shares the configured title-match threshold with sync
// resolution. A negative threshold means mapping-only mode, so title searches
// must not silently introduce a guessed poster either.
func posterTitleScore(query string, candidates []string) float64 {
	best := 0.0
	for _, candidate := range candidates {
		if score := matcher.Similarity(query, candidate); score > best {
			best = score
		}
	}
	return best
}

func posterMatchScore(query string, candidates []string, mediaType string) float64 {
	if posterCatalogType(mediaType) != "manga" {
		return posterTitleScore(query, candidates)
	}
	best := 0.0
	for _, candidate := range candidates {
		best = max(best, matcher.ReadingTitleSimilarity(query, candidate))
	}
	return best
}

type jikanPosterResult struct {
	Type          string `json:"type"`
	Title         string `json:"title"`
	TitleEnglish  string `json:"title_english"`
	TitleJapanese string `json:"title_japanese"`
	Titles        []struct {
		Title string `json:"title"`
	} `json:"titles"`
	Images struct {
		JPG struct {
			Large string `json:"large_image_url"`
			Image string `json:"image_url"`
		} `json:"jpg"`
		WebP struct {
			Large string `json:"large_image_url"`
			Image string `json:"image_url"`
		} `json:"webp"`
	} `json:"images"`
}

func posterReadingFormatMatches(mediaType, format string) bool {
	format = strings.ReplaceAll(strings.TrimSpace(format), "_", " ")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "novel", "light_novel":
		return strings.EqualFold(format, "novel") || strings.EqualFold(format, "light novel")
	case "manga", "manhwa", "manhua", "oneshot", "one_shot":
		return strings.EqualFold(format, "manga") || strings.EqualFold(format, "one_shot") || strings.EqualFold(format, "one-shot") || strings.EqualFold(format, "manhwa") || strings.EqualFold(format, "manhua")
	}
	return true
}

func (s *Server) imageFromOfficialMAL(ctx context.Context, client *http.Client, id int, mediaType, userID string) []posterSource {
	if s == nil || s.db == nil || id <= 0 || userID == "" || !model.IsReadingMediaType(mediaType) {
		return nil
	}
	var clientID string
	for _, tracker := range []string{"myanimelist", "mal"} {
		auth, err := s.db.GetTrackerAuth(ctx, userID, tracker)
		if err == nil && auth != nil && auth.ClientID != "" {
			clientID = auth.ClientID
			break
		}
	}
	if clientID == "" {
		return nil
	}
	entry, _, err := mal.NewClient(clientID, mal.WithHTTPClient(client)).Manga.GetByID(ctx, id, "media_type,main_picture")
	if err != nil {
		s.Log("WARN", fmt.Sprintf("MyAnimeList poster metadata lookup failed for %s ID %d: %v", mediaType, id, err))
		return nil
	}
	if entry == nil || entry.ID != id || !posterReadingFormatMatches(mediaType, entry.MediaType) || entry.MainPicture == nil {
		s.Log("WARN", fmt.Sprintf("MyAnimeList poster metadata unavailable or incompatible for %s ID %d", mediaType, id))
		return nil
	}
	return []posterSource{{URL: entry.MainPicture.Large, Provider: "MyAnimeList"}, {URL: entry.MainPicture.Medium, Provider: "MyAnimeList"}}
}

func (item jikanPosterResult) titles() []string {
	result := []string{item.Title, item.TitleEnglish, item.TitleJapanese}
	for _, title := range item.Titles {
		result = append(result, title.Title)
	}
	return result
}

func (item jikanPosterResult) sources() []posterSource {
	result := make([]posterSource, 0, 4)
	for _, imageURL := range []string{item.Images.WebP.Large, item.Images.JPG.Large, item.Images.WebP.Image, item.Images.JPG.Image} {
		if imageURL != "" {
			result = append(result, posterSource{URL: imageURL, Provider: "MyAnimeList/Jikan"})
		}
	}
	return result
}

func imageFromJikan(ctx context.Context, client *http.Client, id int, title, mediaType string, threshold int) []posterSource {
	if client == nil {
		return nil
	}
	resource := posterCatalogType(mediaType)
	if id > 0 {
		endpoint := fmt.Sprintf("https://api.jikan.moe/v4/%s/%d", resource, id)
		if data, err := getPosterJSON(ctx, client, endpoint); err == nil {
			var result struct {
				Data jikanPosterResult `json:"data"`
			}
			if json.Unmarshal(data, &result) == nil && posterReadingFormatMatches(mediaType, result.Data.Type) {
				if sources := result.Data.sources(); len(sources) > 0 {
					return sources
				}
			}
		}
	}
	if strings.TrimSpace(title) == "" || threshold < 0 {
		return nil
	}
	for _, searchTitle := range posterSearchQueries(title) {
		if ctx.Err() != nil {
			return nil
		}
		query := url.Values{}
		query.Set("q", searchTitle)
		query.Set("limit", "5")
		data, err := getPosterJSON(ctx, client, "https://api.jikan.moe/v4/"+resource+"?"+query.Encode())
		if err != nil {
			continue
		}
		var result struct {
			Data []jikanPosterResult `json:"data"`
		}
		if json.Unmarshal(data, &result) != nil {
			continue
		}
		bestScore := -1.0
		var best []posterSource
		for _, item := range result.Data {
			if !posterReadingFormatMatches(mediaType, item.Type) {
				continue
			}
			score := posterMatchScore(title, item.titles(), mediaType)
			if score*100 < float64(threshold) || score < bestScore || len(item.sources()) == 0 {
				continue
			}
			bestScore = score
			best = item.sources()
		}
		if len(best) > 0 {
			return best
		}
	}
	return nil
}

func imageFromAniList(ctx context.Context, client *http.Client, title, mediaType string, threshold int) []posterSource {
	if client == nil {
		return nil
	}
	if strings.TrimSpace(title) == "" || threshold < 0 {
		return nil
	}
	svc := catalog.NewSharedCatalogServiceWithClient(nil, client)
	for _, searchTitle := range posterSearchQueries(title) {
		if ctx.Err() != nil {
			return nil
		}
		results, err := svc.SearchMetadata(ctx, searchTitle, posterCatalogType(mediaType), 10)
		if err != nil {
			continue
		}
		bestScore := -1.0
		var best []posterSource
		for _, media := range results {
			if !posterReadingFormatMatches(mediaType, media.MediaType) {
				continue
			}
			titles := make([]string, 0, 3+len(media.Synonyms))
			if media.RomajiTitle != "" {
				titles = append(titles, media.RomajiTitle)
			}
			if media.EnglishTitle != "" {
				titles = append(titles, media.EnglishTitle)
			}
			if media.NativeTitle != "" {
				titles = append(titles, media.NativeTitle)
			}
			titles = append(titles, media.Synonyms...)
			score := posterMatchScore(title, titles, mediaType)
			if score*100 < float64(threshold) || score < bestScore || len(media.CoverURLs) == 0 {
				continue
			}
			bestScore = score
			best = catalogRecordPosterSources(&media)
		}
		if len(best) > 0 {
			return best
		}
	}
	return nil
}

func catalogRecordPosterSources(media *contracts.CatalogRecord) []posterSource {
	if media == nil || len(media.CoverURLs) == 0 {
		return nil
	}
	result := make([]posterSource, 0, len(media.CoverURLs))
	for _, imageURL := range media.CoverURLs {
		if imageURL != "" {
			result = append(result, posterSource{URL: imageURL, Provider: "AniList"})
		}
	}
	return result
}

func (s *Server) fetchPosterCandidates(ctx context.Context, client *http.Client, sources []posterSource) ([]byte, string, string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	seen := make(map[string]struct{}, len(sources))
	lastErr := fmt.Errorf("no poster source available")
	for _, source := range sources {
		if _, ok := seen[source.URL]; ok || !isAbsoluteHTTPURL(source.URL) {
			continue
		}
		seen[source.URL] = struct{}{}
		host := "unknown host"
		if parsed, err := url.Parse(source.URL); err == nil && parsed.Host != "" {
			host = parsed.Host
		}
		attempt, cancel := context.WithTimeout(ctx, 6*time.Second)
		req, err := http.NewRequestWithContext(attempt, http.MethodGet, source.URL, nil)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "Dango/1.0 (Media Poster Proxy)")
		for k, v := range source.Headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("%s request failed at %s", source.Provider, host)
			s.Log("WARN", lastErr.Error())
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			_ = resp.Body.Close()
			cancel()
			s.Log("WARN", fmt.Sprintf("Poster provider %s returned HTTP %d at %s", source.Provider, resp.StatusCode, host))
			continue
		}
		data, contentType, readErr := readPosterBody(resp)
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			s.Log("WARN", fmt.Sprintf("Poster provider %s returned an invalid image at %s: %v", source.Provider, host, readErr))
			continue
		}
		return data, contentType, source.Provider, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no usable poster source found")
	}
	return nil, "", "", lastErr
}

// resolvePosterImage tries known URLs first, then exact tracker IDs, and only
// then configured-confidence title searches. AniList is deliberately last in
// the search chain so an outage there cannot hide a poster available elsewhere.
func (s *Server) resolvePosterImage(ctx context.Context, client *http.Client, initial []posterSource, ids posterIDs, titles []string, mediaType, userID string) ([]byte, string, string, error) {
	threshold := posterThreshold(ctx, s, userID)
	lastErr := fmt.Errorf("no poster source available")
	try := func(sources []posterSource) ([]byte, string, string, bool) {
		if len(sources) == 0 {
			return nil, "", "", false
		}
		data, contentType, provider, err := s.fetchPosterCandidates(ctx, client, sources)
		if err != nil {
			lastErr = err
			return nil, "", "", false
		}
		return data, contentType, provider, true
	}
	if data, contentType, provider, ok := try(initial); ok {
		return data, contentType, provider, nil
	}

	if mediaType == "show" || mediaType == "series" {
		for _, lookup := range []struct{ key, id string }{{"thetvdb", ids.TVDB}, {"imdb", ids.IMDb}} {
			if sources := tvmazePosters(ctx, client, lookup.key, lookup.id); len(sources) > 0 {
				if data, mime, provider, ok := try(sources); ok {
					return data, mime, provider, nil
				}
			}
		}
		if data, mime, provider, ok := try(tvdbSeriesPosters(ctx, client, ids.TVDB)); ok {
			return data, mime, provider, nil
		}
		if data, mime, provider, ok := try(tmdbPosters(ctx, client, "tv", ids.TMDB)); ok {
			return data, mime, provider, nil
		}
		if data, mime, provider, ok := try(cinemetaPosters(ctx, client, "series", ids.IMDb)); ok {
			return data, mime, provider, nil
		}
		if ids.AniList > 0 {
			if data, mime, provider, ok := try(imageFromAniListID(ctx, client, ids.AniList, "anime")); ok {
				return data, mime, provider, nil
			}
		}
		if ids.MAL > 0 {
			if data, mime, provider, ok := try(imageFromJikan(ctx, client, ids.MAL, "", "anime", threshold)); ok {
				return data, mime, provider, nil
			}
		}
		if data, mime, provider, ok := try(tvmazeSearchPosters(ctx, client, titles, threshold)); ok {
			return data, mime, provider, nil
		}
		if data, mime, provider, ok := try(cinemetaSearchPosters(ctx, client, "series", titles, threshold)); ok {
			return data, mime, provider, nil
		}
		return nil, "", "", lastErr
	}
	if mediaType == "movie" {
		if data, mime, provider, ok := try(tmdbPosters(ctx, client, "movie", ids.TMDB)); ok {
			return data, mime, provider, nil
		}
		if data, mime, provider, ok := try(cinemetaPosters(ctx, client, "movie", ids.IMDb)); ok {
			return data, mime, provider, nil
		}
		if ids.AniList > 0 {
			if data, mime, provider, ok := try(imageFromAniListID(ctx, client, ids.AniList, "anime")); ok {
				return data, mime, provider, nil
			}
		}
		if ids.MAL > 0 {
			if data, mime, provider, ok := try(imageFromJikan(ctx, client, ids.MAL, "", "anime", threshold)); ok {
				return data, mime, provider, nil
			}
		}
		if data, mime, provider, ok := try(cinemetaSearchPosters(ctx, client, "movie", titles, threshold)); ok {
			return data, mime, provider, nil
		}
		return nil, "", "", lastErr
	}

	// Resolve exact catalog IDs before searching by title.
	if ids.AniList > 0 {
		if sources := imageFromAniListID(ctx, client, ids.AniList, mediaType); len(sources) > 0 {
			if data, contentType, provider, ok := try(sources); ok {
				return data, contentType, provider, nil
			}
		}
	}
	if ids.MAL > 0 {
		if sources := s.imageFromOfficialMAL(ctx, client, ids.MAL, mediaType, userID); len(sources) > 0 {
			if data, contentType, provider, ok := try(sources); ok {
				return data, contentType, provider, nil
			}
		}
		if sources := imageFromJikan(ctx, client, ids.MAL, "", mediaType, threshold); len(sources) > 0 {
			if data, contentType, provider, ok := try(sources); ok {
				return data, contentType, provider, nil
			}
		}
	}

	if threshold >= 0 {
		seenTitles := make(map[string]struct{}, len(titles))
		for _, title := range titles {
			title = strings.TrimSpace(title)
			if title == "" {
				continue
			}
			if _, ok := seenTitles[strings.ToLower(title)]; ok {
				continue
			}
			seenTitles[strings.ToLower(title)] = struct{}{}
			if sources := imageFromJikan(ctx, client, 0, title, mediaType, threshold); len(sources) > 0 {
				if data, contentType, provider, ok := try(sources); ok {
					return data, contentType, provider, nil
				}
			}
		}
		// Search AniList after MAL/Jikan had a chance for all
		// official and original title variants. This returns coverImage, never
		// the promotional img.anili.st composite.
		for _, title := range titles {
			title = strings.TrimSpace(title)
			if title == "" {
				continue
			}
			if sources := imageFromAniList(ctx, client, title, mediaType, threshold); len(sources) > 0 {
				if data, contentType, provider, ok := try(sources); ok {
					return data, contentType, provider, nil
				}
			}
		}
	}
	return nil, "", "", lastErr
}

func (s *Server) jellyfinPosterSources(ctx context.Context, userID string, ids posterIDs, entry *model.LibraryEntry) []posterSource {
	if s == nil || s.db == nil || userID == "" {
		return nil
	}
	conns, err := s.db.GetConnectionsByUserID(ctx, userID)
	if err != nil {
		return nil
	}
	var jfConns []model.MediaConnection
	for _, c := range conns {
		if c.IsActive && c.ServerType == "jellyfin" && isAbsoluteHTTPURL(c.ServerURL) && c.ServerToken != "" {
			jfConns = append(jfConns, c)
		}
	}
	if len(jfConns) == 0 {
		return nil
	}

	var mediaIDs []string
	if ids.TVDB != "" {
		mediaIDs = append(mediaIDs, "tvdb:"+ids.TVDB)
	}
	if ids.TMDB != "" {
		mediaIDs = append(mediaIDs, "tmdb:"+ids.TMDB)
	}
	if ids.IMDb != "" {
		mediaIDs = append(mediaIDs, "imdb:"+ids.IMDb)
	}

	var sources []posterSource
	if entry != nil && strings.HasPrefix(entry.PosterURL, "/Items/") {
		for _, c := range jfConns {
			key, err := crypto.Decrypt(c.ServerToken, s.encKey)
			if err != nil || key == "" {
				continue
			}
			base, err := url.Parse(strings.TrimRight(c.ServerURL, "/") + entry.PosterURL)
			if err != nil {
				continue
			}
			sources = append(sources, posterSource{
				URL:      base.String(),
				Provider: "Jellyfin",
				Headers:  map[string]string{"X-Emby-Token": key},
			})
		}
	}

	for _, mid := range mediaIDs {
		obsKey, err := s.db.JellyfinPosterSource(ctx, userID, mid)
		if err != nil || obsKey == "" {
			continue
		}
		parts := strings.Split(obsKey, ":")
		if len(parts) < 2 {
			continue
		}
		itemID := strings.TrimSpace(parts[len(parts)-1])
		if itemID == "" {
			continue
		}
		for _, c := range jfConns {
			key, err := crypto.Decrypt(c.ServerToken, s.encKey)
			if err != nil || key == "" {
				continue
			}
			imgURL := strings.TrimRight(c.ServerURL, "/") + "/Items/" + url.PathEscape(itemID) + "/Images/Primary"
			sources = append(sources, posterSource{
				URL:      imgURL,
				Provider: "Jellyfin",
				Headers:  map[string]string{"X-Emby-Token": key},
			})
		}
	}

	if len(sources) == 0 && (ids.TVDB != "" || ids.TMDB != "" || ids.IMDb != "") {
		var anyProv []string
		if ids.TVDB != "" {
			anyProv = append(anyProv, "tvdb."+ids.TVDB)
		}
		if ids.TMDB != "" {
			anyProv = append(anyProv, "tmdb."+ids.TMDB)
		}
		if ids.IMDb != "" {
			anyProv = append(anyProv, "imdb."+ids.IMDb)
		}
		for _, c := range jfConns {
			if c.RemoteUserID == "" {
				continue
			}
			key, err := crypto.Decrypt(c.ServerToken, s.encKey)
			if err != nil || key == "" {
				continue
			}
			httpClient := s.httpClient
			if httpClient == nil {
				httpClient = http.DefaultClient
			}
			q := url.Values{}
			q.Set("Recursive", "true")
			q.Set("IncludeItemTypes", "Series,Movie")
			q.Set("AnyProviderIdEquals", strings.Join(anyProv, ","))
			q.Set("Limit", "1")
			endpoint := fmt.Sprintf("%s/Users/%s/Items?%s", strings.TrimRight(c.ServerURL, "/"), url.PathEscape(c.RemoteUserID), q.Encode())
			attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
			req, reqErr := http.NewRequestWithContext(attempt, http.MethodGet, endpoint, nil)
			if reqErr == nil {
				req.Header.Set("X-Emby-Token", key)
				req.Header.Set("Accept", "application/json")
				if resp, err := httpClient.Do(req); err == nil {
					if resp.StatusCode == http.StatusOK {
						var res struct {
							Items []struct {
								ID string `json:"Id"`
							} `json:"Items"`
						}
						if json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&res) == nil && len(res.Items) > 0 && res.Items[0].ID != "" {
							imgURL := strings.TrimRight(c.ServerURL, "/") + "/Items/" + url.PathEscape(res.Items[0].ID) + "/Images/Primary"
							sources = append(sources, posterSource{
								URL:      imgURL,
								Provider: "Jellyfin",
								Headers:  map[string]string{"X-Emby-Token": key},
							})
						}
					}
					_ = resp.Body.Close()
				}
			}
			cancel()
		}
	}
	return sources
}

func imageFromAniListID(ctx context.Context, client *http.Client, id int, mediaType string) []posterSource {
	if client == nil || id <= 0 {
		return nil
	}
	svc := catalog.NewSharedCatalogServiceWithClient(nil, client)
	rec, err := svc.LookupRecord(ctx, fmt.Sprintf("anilist:%d", id), mediaType)
	if err != nil {
		return nil
	}
	if !posterReadingFormatMatches(mediaType, rec.MediaType) {
		return nil
	}
	return catalogRecordPosterSources(rec)
}

func isAniListPromotionalURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(parsed.Hostname(), "img.anili.st")
}

func getPosterJSON(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Dango/1.0 (Poster Resolver)")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("provider returned HTTP %d", resp.StatusCode)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 || len(payload) > 2*1024*1024 {
		return nil, fmt.Errorf("provider response is empty or too large")
	}
	return payload, nil
}
