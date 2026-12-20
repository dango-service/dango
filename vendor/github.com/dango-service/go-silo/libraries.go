package silo

import (
	"context"
	"fmt"
)

// LibraryService exposes native reads; compatibility methods on Client delegate here.
type LibraryService struct{ client *Client }

func (s *LibraryService) List(ctx context.Context) ([]Library, error) {
	var result Collection[Library]
	err := s.client.get(ctx, "user/libraries", nil, &result)
	if err == nil && result.Page.HasMore {
		err = fmt.Errorf("Silo library list is incomplete")
	}
	return result.Items, err
}

// Libraries preserves the original Client API.
func (c *Client) Libraries(ctx context.Context) ([]Library, error) { return c.Library.List(ctx) }
