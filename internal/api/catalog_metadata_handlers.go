package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/mappings"
)

const catalogMetadataQuery = `query ($id: Int, $idMal: Int, $type: MediaType) {
  Media(id: $id, idMal: $idMal, type: $type) {
    id idMal type format status episodes chapters volumes duration seasonYear
    startDate { year month day }
    endDate { year month day }
    title { romaji english native }
    synonyms description(asHtml: false) genres
    coverImage { extraLarge large medium color }
    bannerImage siteUrl
  }
}`

type catalogResolveRequest struct {
	Title       string         `json:"title"`
	MediaType   string         `json:"media_type"`
	Type        string         `json:"type"`
	Identifiers map[string]any `json:"identifiers"`
}

type catalogDate struct {
	Year  *int `json:"year,omitempty"`
	Month *int `json:"month,omitempty"`
	Day   *int `json:"day,omitempty"`
}

type catalogMetadata struct {
	ID          int            `json:"anilist_id"`
	MALID       *int           `json:"mal_id,omitempty"`
	MediaType   string         `json:"media_type"`
	Format      string         `json:"format,omitempty"`
	Status      string         `json:"status,omitempty"`
	Episodes    *int           `json:"episodes,omitempty"`
	Chapters    *int           `json:"chapters,omitempty"`
	Volumes     *int           `json:"volumes,omitempty"`
	Duration    *int           `json:"duration,omitempty"`
	SeasonYear  *int           `json:"season_year,omitempty"`
	StartDate   catalogDate    `json:"start_date"`
	EndDate     catalogDate    `json:"end_date"`
	Title       catalogTitle   `json:"catalog_title"`
	Synonyms    []string       `json:"synonyms,omitempty"`
	Description string         `json:"description,omitempty"`
	Genres      []string       `json:"genres,omitempty"`
	Cover       catalogCover   `json:"cover"`
	BannerURL   string         `json:"banner_url,omitempty"`
	CatalogURL  string         `json:"catalog_url,omitempty"`
	PosterURL   string         `json:"poster_url"`
	Identifiers map[string]int `json:"identifiers"`
}

type catalogTitle struct {
	Romaji  string  `json:"romaji,omitempty"`
	English *string `json:"english,omitempty"`
	Native  *string `json:"native,omitempty"`
}

type catalogCover struct {
	ExtraLarge *string `json:"extra_large,omitempty"`
	Large      *string `json:"large,omitempty"`
	Medium     *string `json:"medium,omitempty"`
	Color      *string `json:"color,omitempty"`
}

type aniListCatalogMedia struct {
	ID          int          `json:"id"`
	IDMal       *int         `json:"idMal"`
	Type        string       `json:"type"`
	Format      string       `json:"format"`
	Status      string       `json:"status"`
	Episodes    *int         `json:"episodes"`
	Chapters    *int         `json:"chapters"`
	Volumes     *int         `json:"volumes"`
	Duration    *int         `json:"duration"`
	SeasonYear  *int         `json:"seasonYear"`
	StartDate   catalogDate  `json:"startDate"`
	EndDate     catalogDate  `json:"endDate"`
	Title       catalogTitle `json:"title"`
	Synonyms    []string     `json:"synonyms"`
	Description string       `json:"description"`
	Genres      []string     `json:"genres"`
	Cover       struct {
		ExtraLarge *string `json:"extraLarge"`
		Large      *string `json:"large"`
		Medium     *string `json:"medium"`
		Color      *string `json:"color"`
	} `json:"coverImage"`
	BannerURL  string `json:"bannerImage"`
	CatalogURL string `json:"siteUrl"`
}

// handleCatalogMetadataResolve returns catalog details for a MAL/AniList ID or
// a known community mapping. It is read-only and uses the caller's API key.
func (s *Server) handleCatalogMetadataResolve(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var req catalogResolveRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	title := strings.TrimSpace(req.Title)
	requestedMediaType := strings.TrimSpace(req.MediaType)
	if requestedMediaType == "" {
		requestedMediaType = strings.TrimSpace(req.Type)
	}
	mediaType := normalizeCatalogMediaType(requestedMediaType)
	if requestedMediaType == "" {
		mediaType = "MANGA"
	} else if mediaType == "" {
		writeError(w, http.StatusBadRequest, "media_type must be anime or a reading type")
		return
	}
	if title == "" && len(req.Identifiers) == 0 {
		writeError(w, http.StatusBadRequest, "title or catalog identifiers are required")
		return
	}
	ids := normalizedCatalogIDs(req.Identifiers)
	var mapped *mappings.Entry
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		if requestedMediaType != "" {
			mapped = s.mappingsSvc.ResolveForType(title, mediaType, req.Identifiers)
		} else {
			mapped = s.mappingsSvc.Resolve(title, req.Identifiers)
		}
		if mapped != nil {
			mergeCatalogIDs(ids, mapped)
		}
	}
	release, err := s.catalogMetadataGate.acquire(r.Context(), user.ID)
	if err != nil {
		if errors.Is(err, errCatalogMetadataQueueFull) {
			w.Header().Set("Retry-After", "2")
			writeError(w, http.StatusTooManyRequests, "Catalog metadata queue is full; retry shortly")
			return
		}
		return
	}
	defer release()

	media, err := s.fetchCatalogMetadata(r.Context(), ids, mediaType)
	if err != nil {
		if errors.Is(err, errCatalogMetadataNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"found": false, "resolved_ids": ids})
			return
		}
		writeError(w, http.StatusBadGateway, "Catalog metadata provider is temporarily unavailable")
		return
	}

	if media.IDMal != nil && *media.IDMal > 0 {
		ids["mal_id"] = *media.IDMal
	}
	ids["anilist_id"] = media.ID
	posterType := "manga"
	if strings.EqualFold(media.Type, "ANIME") {
		posterType = "anime"
	}
	result := catalogMetadata{
		ID: media.ID, MALID: media.IDMal, MediaType: strings.ToLower(media.Type), Format: media.Format,
		Status: media.Status, Episodes: media.Episodes, Chapters: media.Chapters, Volumes: media.Volumes,
		Duration: media.Duration, SeasonYear: media.SeasonYear, StartDate: media.StartDate, EndDate: media.EndDate,
		Title: media.Title, Synonyms: media.Synonyms, Description: media.Description, Genres: media.Genres,
		Cover:     catalogCover{ExtraLarge: media.Cover.ExtraLarge, Large: media.Cover.Large, Medium: media.Cover.Medium, Color: media.Cover.Color},
		BannerURL: media.BannerURL, CatalogURL: media.CatalogURL,
		PosterURL: fmt.Sprintf("/api/v1/poster/anilist/%d?type=%s", media.ID, posterType), Identifiers: ids,
	}
	writeJSON(w, http.StatusOK, map[string]any{"found": true, "metadata": result})
}

var errCatalogMetadataNotFound = errors.New("catalog item not found")

func normalizeCatalogMediaType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "anime", "episode", "video":
		return "ANIME"
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return "MANGA"
	default:
		return ""
	}
}

func normalizedCatalogIDs(raw map[string]any) map[string]int {
	ids := map[string]int{}
	for canonical, keys := range map[string][]string{
		"anilist_id": {"anilist_id", "anilist", "al_id", "al"},
		"mal_id":     {"mal_id", "mal", "myanimelist"},
	} {
		for _, key := range keys {
			value, ok := raw[key]
			if !ok {
				continue
			}
			var id int
			switch typed := value.(type) {
			case float64:
				if typed == float64(int(typed)) {
					id = int(typed)
				}
			case json.Number:
				id, _ = strconv.Atoi(string(typed))
			case string:
				id, _ = strconv.Atoi(strings.TrimSpace(typed))
			}
			if id > 0 {
				ids[canonical] = id
				break
			}
		}
	}
	return ids
}

func mergeCatalogIDs(ids map[string]int, entry *mappings.Entry) {
	if entry == nil {
		return
	}
	if ids["anilist_id"] == 0 && entry.AniListID > 0 {
		ids["anilist_id"] = entry.AniListID
	}
	if ids["mal_id"] == 0 && entry.MALID > 0 {
		ids["mal_id"] = entry.MALID
	}
}

func (s *Server) fetchCatalogMetadata(ctx context.Context, ids map[string]int, mediaType string) (*aniListCatalogMedia, error) {
	aniID, malID := ids["anilist_id"], ids["mal_id"]
	if aniID <= 0 && malID <= 0 {
		return nil, errCatalogMetadataNotFound
	}
	variables := map[string]any{"type": mediaType}
	if aniID > 0 {
		variables["id"] = aniID
	} else {
		variables["idMal"] = malID
	}
	body, err := json.Marshal(map[string]any{"query": catalogMetadataQuery, "variables": variables})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://graphql.anilist.co", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	client := s.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > MaxBodyBytes {
		return nil, fmt.Errorf("catalog response exceeded size limit")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("catalog provider returned HTTP %d", response.StatusCode)
	}
	var decoded struct {
		Data struct {
			Media *aniListCatalogMedia `json:"Media"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, err
	}
	if decoded.Data.Media == nil {
		if len(decoded.Errors) > 0 {
			return nil, errCatalogMetadataNotFound
		}
		return nil, errCatalogMetadataNotFound
	}
	return decoded.Data.Media, nil
}
