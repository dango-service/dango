package silo

import (
	"context"
	"fmt"
	"net/url"
	"time"
)

// ListService reads personal lists for the explicitly selected profile.
// It never adds, removes, requests, downloads or modifies source titles.
type ListService struct{ client *Client }

type ListRequest struct {
	Cursor string
	Limit  int
}

// WatchlistItem is a native catalog card. CatalogAddedAt is the catalog's date,
// not evidence of when the item joined the profile's watchlist.
type WatchlistItem struct {
	Item
	CatalogAddedAt  string              `json:"added_at"`
	MetadataStatus  string              `json:"status"`
	PositionSeconds *float64            `json:"position_seconds"`
	UserState       *WatchlistUserState `json:"user_state"`
}

// Pointer fields preserve missing playback/membership evidence as unknown.
type WatchlistUserState struct {
	Played       *bool `json:"played"`
	InWatchlist  *bool `json:"in_watchlist"`
	WatchedCount *int  `json:"watched_count"`
}

// WatchlistTitle is an external title that is not available in the library.
// TMDB identifiers remain scoped by MediaType (movie or series).
type WatchlistTitle struct {
	MediaType   string `json:"media_type"`
	TMDB        int64  `json:"tmdb_id"`
	Title       string `json:"title"`
	Year        int    `json:"year"`
	AddedAt     string `json:"added_at"`
	Status      string `json:"status"`
	PosterPath  string `json:"poster_path"`
	ReleaseDate string `json:"release_date"`
}

type PersonalListCapability struct {
	MembershipSupported bool   `json:"membership_supported"`
	Revision            string `json:"revision"`
	State               string `json:"state"`
	Allowed             bool   `json:"allowed"`
}

func (s *ListService) query(req ListRequest) (url.Values, error) {
	if s.client.profile == "" || req.Limit < 1 || req.Limit > 200 {
		return nil, fmt.Errorf("Silo lists require an explicit profile and a limit between 1 and 200")
	}
	q := url.Values{"limit": {fmt.Sprint(req.Limit)}}
	if req.Cursor != "" {
		q.Set("cursor", req.Cursor)
	}
	return q, nil
}

func validateListPage(page Page, req ListRequest) error {
	if page.HasMore && (page.NextCursor == "" || page.NextCursor == req.Cursor) {
		return fmt.Errorf("Silo list cursor did not advance")
	}
	return nil
}

func (s *ListService) ListWatchlist(ctx context.Context, req ListRequest) (Collection[WatchlistItem], error) {
	var result Collection[WatchlistItem]
	q, err := s.query(req)
	if err != nil {
		return result, err
	}
	if err := s.client.get(ctx, "watchlist", q, &result); err != nil {
		return result, err
	}
	for _, item := range result.Items {
		if item.ID == "" || item.Type == "" {
			return result, fmt.Errorf("Silo watchlist card is missing its native identity")
		}
	}
	return result, validateListPage(result.Page, req)
}

func (s *ListService) ListWatchlistTitles(ctx context.Context, req ListRequest) (Collection[WatchlistTitle], error) {
	var result Collection[WatchlistTitle]
	q, err := s.query(req)
	if err != nil {
		return result, err
	}
	if err := s.client.get(ctx, "watchlist/titles", q, &result); err != nil {
		return result, err
	}
	for _, item := range result.Items {
		at, err := time.Parse(time.RFC3339Nano, item.AddedAt)
		if (item.MediaType != "movie" && item.MediaType != "series") || item.TMDB <= 0 || item.Title == "" || item.Status == "" || err != nil || at.IsZero() {
			return result, fmt.Errorf("Silo external watchlist title is missing its typed identity or membership date")
		}
	}
	return result, validateListPage(result.Page, req)
}

func (s *ListService) Capabilities(ctx context.Context) (*PersonalListCapability, error) {
	if s.client.profile == "" {
		return nil, fmt.Errorf("Silo list capabilities require an explicit profile")
	}
	var wire struct {
		MembershipSupported *bool  `json:"membership_supported"`
		Revision            string `json:"revision"`
		State               string `json:"state"`
		Allowed             *bool  `json:"allowed"`
	}
	if err := s.client.get(ctx, "capabilities/personal-lists", nil, &wire); err != nil {
		return nil, err
	}
	if wire.MembershipSupported == nil || wire.Allowed == nil || wire.Revision == "" || wire.State == "" {
		return nil, fmt.Errorf("Silo list capability response is incomplete")
	}
	return &PersonalListCapability{MembershipSupported: *wire.MembershipSupported, Revision: wire.Revision, State: wire.State, Allowed: *wire.Allowed}, nil
}
