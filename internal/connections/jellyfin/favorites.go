package jellyfin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dango-service/go-jellyfin"
)

// GetFavoriteItems returns one page of favorite series and movies belonging to
// the selected Jellyfin profile, including its provider IDs and watch state.
func (s *Service) GetFavoriteItems(ctx context.Context, serverURL, apiKey, userID string, start, limit int) (*jellyfin.QueryResult, error) {
	if start < 0 || limit <= 0 {
		return nil, errors.New("jellyfin service: favorites require a non-negative start and a positive limit")
	}
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)
	items, _, err := c.Library.GetItems(ctx, userID,
		jellyfin.WithFilters("IsFavorite"), jellyfin.WithIncludeItemTypes("Series", "Movie"),
		jellyfin.WithRecursive(true), jellyfin.WithStartIndex(start), jellyfin.WithLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: get favorite items: %w", err)
	}
	return items, nil
}

// HasWatchActivity checks whether a title has started for the selected profile.
// Series require checking every episode because their aggregate Played flag
// alone does not reveal partially watched or paused episodes.
func (s *Service) HasWatchActivity(ctx context.Context, serverURL, apiKey, userID string, item *jellyfin.BaseItemDto) (bool, error) {
	if strings.TrimSpace(userID) == "" {
		return false, errors.New("jellyfin service: watch activity requires a user ID")
	}
	if item == nil || strings.TrimSpace(item.ID) == "" {
		return false, errors.New("jellyfin service: watch activity requires an item ID")
	}
	if !strings.EqualFold(item.Type, "Movie") && !strings.EqualFold(item.Type, "Series") {
		return false, errors.New("jellyfin service: watch activity supports movies and series only")
	}
	if item.UserData == nil {
		return false, errors.New("jellyfin service: item watch state is missing")
	}
	if hasPlaybackData(item.UserData) {
		return true, nil
	}
	if strings.EqualFold(item.Type, "Movie") {
		return false, nil
	}
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)
	const pageSize = 100
	seen := make(map[string]bool)
	for start := 0; ; {
		episodes, _, err := c.Library.GetEpisodes(ctx, item.ID, userID,
			jellyfin.WithStartIndex(start), jellyfin.WithLimit(pageSize))
		if err != nil {
			return false, fmt.Errorf("jellyfin service: check favorite series episodes: %w", err)
		}
		for _, episode := range episodes {
			if episode.UserData == nil {
				return false, errors.New("jellyfin service: episode watch state is missing")
			}
			if hasPlaybackData(episode.UserData) {
				return true, nil
			}
			if episode.ID == "" || seen[episode.ID] {
				return false, errors.New("jellyfin service: episode pagination did not return unique item IDs")
			}
			seen[episode.ID] = true
		}
		if len(episodes) < pageSize {
			return false, nil
		}
		start += len(episodes)
	}
}

func hasPlaybackData(data *jellyfin.UserItemDataDto) bool {
	return data.Played || data.PlayCount > 0 || data.PlaybackPositionTicks > 0 || data.PlayedPercentage > 0 ||
		strings.TrimSpace(data.LastPlayedDate) != ""
}
