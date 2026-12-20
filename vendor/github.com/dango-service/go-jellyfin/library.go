package jellyfin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	defaultQueryFields = "ProviderIds,Overview,Genres,Tags,UserData"
)

// GetViews retrieves all top-level library views (e.g. Anime, TV Shows, Movies) accessible to the user.
func (s *LibraryService) GetViews(ctx context.Context, userID string) ([]BaseItemDto, *Response, error) {
	trimmedUser := strings.TrimSpace(userID)
	if trimmedUser == "" {
		return nil, nil, fmt.Errorf("jellyfin: user id cannot be empty")
	}

	path := fmt.Sprintf("/Users/%s/Views", url.PathEscape(trimmedUser))
	var result QueryResult
	resp, err := s.client.doRequest(ctx, http.MethodGet, path, nil, "", &result)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get views: %w", err)
	}

	return result.Items, resp, nil
}

// GetItems retrieves library items accessible to the user according to the specified query options.
func (s *LibraryService) GetItems(ctx context.Context, userID string, opts ...QueryOption) (*QueryResult, *Response, error) {
	trimmedUser := strings.TrimSpace(userID)
	if trimmedUser == "" {
		return nil, nil, fmt.Errorf("jellyfin: user id cannot be empty")
	}

	values := url.Values{}
	values.Set("fields", defaultQueryFields)
	for _, opt := range opts {
		if opt != nil {
			opt(&values)
		}
	}

	path := fmt.Sprintf("/Users/%s/Items?%s", url.PathEscape(trimmedUser), values.Encode())
	var result QueryResult
	resp, err := s.client.doRequest(ctx, http.MethodGet, path, nil, "", &result)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get items: %w", err)
	}

	return &result, resp, nil
}

// GetPlayedItems retrieves one page of watched episodes and movies for one
// Jellyfin profile, newest playback first. Callers can paginate with
// WithStartIndex and WithLimit without reading another user's play state.
func (s *LibraryService) GetPlayedItems(ctx context.Context, userID string, opts ...QueryOption) (*QueryResult, *Response, error) {
	query := []QueryOption{
		WithRecursive(true),
		WithIncludeItemTypes("Episode", "Movie"),
		WithFilters("IsPlayed"),
		WithSort("DatePlayed", "Descending"),
	}
	query = append(query, opts...)
	return s.GetItems(ctx, userID, query...)
}

// GetItem retrieves detailed metadata for a specific media item.
func (s *LibraryService) GetItem(ctx context.Context, userID, itemID string) (*BaseItemDto, *Response, error) {
	trimmedUser := strings.TrimSpace(userID)
	if trimmedUser == "" {
		return nil, nil, fmt.Errorf("jellyfin: user id cannot be empty")
	}
	trimmedItem := strings.TrimSpace(itemID)
	if trimmedItem == "" {
		return nil, nil, fmt.Errorf("jellyfin: item id cannot be empty")
	}

	path := fmt.Sprintf("/Users/%s/Items/%s", url.PathEscape(trimmedUser), url.PathEscape(trimmedItem))
	var result BaseItemDto
	resp, err := s.client.doRequest(ctx, http.MethodGet, path, nil, "", &result)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get item: %w", err)
	}

	return &result, resp, nil
}

// GetAncestors returns all parent items of a media item. Unlike ParentId on
// episode metadata, this endpoint also works when the item DTO omits its
// immediate parent, allowing callers to identify the owning library view.
func (s *LibraryService) GetAncestors(ctx context.Context, itemID, userID string) ([]BaseItemDto, *Response, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, nil, fmt.Errorf("jellyfin: item id cannot be empty")
	}
	path := fmt.Sprintf("/Items/%s/Ancestors", url.PathEscape(itemID))
	if userID = strings.TrimSpace(userID); userID != "" {
		path += "?userId=" + url.QueryEscape(userID)
	}
	var result []BaseItemDto
	resp, err := s.client.doRequest(ctx, http.MethodGet, path, nil, "", &result)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get ancestors: %w", err)
	}
	return result, resp, nil
}

// GetEpisodes retrieves all episodes belonging to a series.
func (s *LibraryService) GetEpisodes(ctx context.Context, seriesID, userID string, opts ...QueryOption) ([]BaseItemDto, *Response, error) {
	trimmedSeries := strings.TrimSpace(seriesID)
	if trimmedSeries == "" {
		return nil, nil, fmt.Errorf("jellyfin: series id cannot be empty")
	}

	values := url.Values{}
	values.Set("fields", defaultQueryFields)
	if trimmedUser := strings.TrimSpace(userID); trimmedUser != "" {
		values.Set("userId", trimmedUser)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&values)
		}
	}

	path := fmt.Sprintf("/Shows/%s/Episodes?%s", url.PathEscape(trimmedSeries), values.Encode())
	var result QueryResult
	resp, err := s.client.doRequest(ctx, http.MethodGet, path, nil, "", &result)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get episodes: %w", err)
	}

	return result.Items, resp, nil
}
