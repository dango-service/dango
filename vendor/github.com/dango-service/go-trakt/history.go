package trakt

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// GetItemHistory retrieves individual plays for a specific Trakt catalog item.
func (s *SyncService) GetItemHistory(ctx context.Context, mediaType, id string, opts ...SyncOption) ([]*HistoryItem, *Response, error) {
	if (mediaType != "movies" && mediaType != "shows" && mediaType != "episodes") || id == "" {
		return nil, nil, fmt.Errorf("trakt: item history: valid media type and ID are required")
	}
	path := applySyncOptions(fmt.Sprintf("/sync/history/%s/%s", mediaType, url.PathEscape(id)), opts...)
	var history []*HistoryItem
	response, err := s.client.doRequest(ctx, http.MethodGet, path, nil, &history)
	if err != nil {
		return nil, response, fmt.Errorf("trakt: item history %s %s: %w", mediaType, id, err)
	}
	return history, response, nil
}
