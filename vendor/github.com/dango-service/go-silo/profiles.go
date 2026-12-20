package silo

import (
	"context"
	"fmt"
)

// AccountsService exposes native reads; compatibility methods on Client delegate here.
type AccountsService struct{ client *Client }

func (s *AccountsService) Profiles(ctx context.Context) ([]Profile, error) {
	var result Collection[Profile]
	err := s.client.get(ctx, "profiles", nil, &result)
	if err == nil && result.Page.HasMore {
		err = fmt.Errorf("Silo profile list is incomplete")
	}
	return result.Items, err
}

// Profiles preserves the original Client API.
func (c *Client) Profiles(ctx context.Context) ([]Profile, error) { return c.Accounts.Profiles(ctx) }
