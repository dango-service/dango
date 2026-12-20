package silo

import (
	"context"
	"fmt"
	"net/url"
)

// CatalogService exposes native reads; compatibility methods on Client delegate here.
type CatalogService struct{ client *Client }

func (s *CatalogService) Item(ctx context.Context, id string) (*Item, error) {
	var result Item
	err := s.client.get(ctx, "catalog/items/"+url.PathEscape(id), nil, &result)
	if err == nil && (result.ID != id || result.Type == "") {
		return nil, fmt.Errorf("Silo returned metadata for a different item")
	}
	return &result, err
}

// Item preserves the original Client API.
func (c *Client) Item(ctx context.Context, id string) (*Item, error) { return c.Catalog.Item(ctx, id) }

func (s *CatalogService) Collections(ctx context.Context, id string) ([]string, error) {
	var result Collection[struct {
		Title string `json:"title"`
		Name  string `json:"name"`
	}]
	err := s.client.get(ctx, "catalog/items/"+url.PathEscape(id)+"/collections", nil, &result)
	if err != nil {
		return nil, err
	}
	if result.Page.HasMore {
		return nil, fmt.Errorf("Silo collection scope is incomplete")
	}
	names := make([]string, 0, len(result.Items))
	for _, v := range result.Items {
		if v.Title != "" {
			names = append(names, v.Title)
		} else {
			names = append(names, v.Name)
		}
	}
	return names, nil
}

// Collections preserves the original Client API.
func (c *Client) Collections(ctx context.Context, id string) ([]string, error) {
	return c.Catalog.Collections(ctx, id)
}

func (s *CatalogService) Seasons(ctx context.Context, series, library string) ([]Season, error) {
	var result Collection[Season]
	err := s.client.get(ctx, "catalog/series/"+url.PathEscape(series)+"/seasons", url.Values{"library_id": {library}, "include_artwork": {"false"}}, &result)
	if err == nil && result.Page.HasMore {
		err = fmt.Errorf("Silo season list is incomplete")
	}
	return result.Items, err
}

// Seasons preserves the original Client API.
func (c *Client) Seasons(ctx context.Context, series, library string) ([]Season, error) {
	return c.Catalog.Seasons(ctx, series, library)
}

func (s *CatalogService) Episodes(ctx context.Context, series, library string, season int) ([]Episode, error) {
	var result Collection[Episode]
	err := s.client.get(ctx, fmt.Sprintf("catalog/series/%s/seasons/%d/episodes", url.PathEscape(series), season), url.Values{"library_id": {library}}, &result)
	if err == nil && result.Page.HasMore {
		err = fmt.Errorf("Silo episode list is incomplete")
	}
	return result.Items, err
}

// Episodes preserves the original Client API.
func (c *Client) Episodes(ctx context.Context, series, library string, season int) ([]Episode, error) {
	return c.Catalog.Episodes(ctx, series, library, season)
}
