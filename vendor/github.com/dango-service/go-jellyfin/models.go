package jellyfin

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ProviderIds contains external metadata identifiers mapped by provider key.
type ProviderIds map[string]string

// Get retrieves a provider ID case-insensitively.
func (p ProviderIds) Get(provider string) string {
	target := strings.ToLower(provider)
	for k, v := range p {
		if strings.ToLower(k) == target {
			return v
		}
	}
	return ""
}

// AniList returns the AniList identifier if present.
func (p ProviderIds) AniList() string {
	return p.Get("anilist")
}

// MAL returns the MyAnimeList identifier if present.
func (p ProviderIds) MAL() string {
	if val := p.Get("mal"); val != "" {
		return val
	}
	return p.Get("myanimelist")
}

// AniDB returns the AniDB identifier if present.
func (p ProviderIds) AniDB() string {
	return p.Get("anidb")
}

// TVDB returns the TheTVDB identifier if present.
func (p ProviderIds) TVDB() string {
	return p.Get("tvdb")
}

// TMDB returns the TheMovieDb identifier if present.
func (p ProviderIds) TMDB() string {
	return p.Get("tmdb")
}

// IMDb returns the IMDb identifier if present.
func (p ProviderIds) IMDb() string {
	return p.Get("imdb")
}

// UserItemDataDto represents user-specific playback and rating state for an item.
type UserItemDataDto struct {
	Rating                float64 `json:"Rating,omitempty"`
	PlayedPercentage      float64 `json:"PlayedPercentage,omitempty"`
	PlaybackPositionTicks int64   `json:"PlaybackPositionTicks,omitempty"`
	PlayCount             int     `json:"PlayCount"`
	IsFavorite            bool    `json:"IsFavorite"`
	LastPlayedDate        string  `json:"LastPlayedDate,omitempty"`
	Played                bool    `json:"Played"`
	Key                   string  `json:"Key,omitempty"`
	ItemId                string  `json:"ItemId,omitempty"`
}

// BaseItemDto represents a media item or container in Jellyfin.
type BaseItemDto struct {
	ID                string           `json:"Id"`
	ParentID          string           `json:"ParentId,omitempty"`
	Path              string           `json:"Path,omitempty"`
	Name              string           `json:"Name"`
	OriginalTitle     string           `json:"OriginalTitle,omitempty"`
	DateCreated       string           `json:"DateCreated,omitempty"`
	PremiereDate      string           `json:"PremiereDate,omitempty"`
	ServerID          string           `json:"ServerId,omitempty"`
	Type              string           `json:"Type"`                     // "Series", "Season", "Episode", "Movie", "CollectionFolder"
	CollectionType    string           `json:"CollectionType,omitempty"` // "tvshows", "movies", etc. for library views
	Overview          string           `json:"Overview,omitempty"`
	ProductionYear    int              `json:"ProductionYear,omitempty"`
	IndexNumber       int              `json:"IndexNumber,omitempty"`       // Episode number
	ParentIndexNumber int              `json:"ParentIndexNumber,omitempty"` // Season number
	SeriesName        string           `json:"SeriesName,omitempty"`
	SeriesID          string           `json:"SeriesId,omitempty"`
	SeasonName        string           `json:"SeasonName,omitempty"`
	SeasonID          string           `json:"SeasonId,omitempty"`
	RunTimeTicks      int64            `json:"RunTimeTicks,omitempty"`
	ProviderIds       ProviderIds      `json:"ProviderIds,omitempty"`
	Genres            []string         `json:"Genres,omitempty"`
	Tags              []string         `json:"Tags,omitempty"`
	UserData          *UserItemDataDto `json:"UserData,omitempty"`
}

// DurationSeconds calculates runtime duration in seconds (10,000,000 ticks = 1 second).
func (b *BaseItemDto) DurationSeconds() float64 {
	if b.RunTimeTicks <= 0 {
		return 0
	}
	return float64(b.RunTimeTicks) / 10000000.0
}

// IsPlayed checks if the user data indicates the item has been watched.
func (b *BaseItemDto) IsPlayed() bool {
	return b.UserData != nil && b.UserData.Played
}

// QueryResult wraps paginated array results from Jellyfin library endpoints.
type QueryResult struct {
	Items            []BaseItemDto `json:"Items"`
	TotalRecordCount int           `json:"TotalRecordCount"`
	StartIndex       int           `json:"StartIndex"`
}

// UnmarshalJSON requires a result object, while preserving optional/nullable
// Items from Jellyfin's QueryResult contract (e.g. an unaired series).
func (q *QueryResult) UnmarshalJSON(data []byte) error {
	type resultAlias QueryResult
	var wire *resultAlias
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("jellyfin: decode item page: %w", err)
	}
	if wire == nil {
		return fmt.Errorf("jellyfin: missing query result object in response")
	}
	*q = QueryResult(*wire)
	return nil
}
