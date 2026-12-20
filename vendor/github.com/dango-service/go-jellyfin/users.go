package jellyfin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// UserDto represents a user account on the Jellyfin server.
type UserDto struct {
	ID                       string `json:"Id"`
	Name                     string `json:"Name"`
	ServerID                 string `json:"ServerId,omitempty"`
	HasPassword              bool   `json:"HasPassword,omitempty"`
	HasConfiguredPassword    bool   `json:"HasConfiguredPassword,omitempty"`
	EnableAutoLogin          bool   `json:"EnableAutoLogin,omitempty"`
	LastLoginDate            string `json:"LastLoginDate,omitempty"`
	LastActivityDate         string `json:"LastActivityDate,omitempty"`
}

// GetUsers retrieves all users from the Jellyfin server.
func (s *UsersService) GetUsers(ctx context.Context) ([]UserDto, *Response, error) {
	var users []UserDto
	resp, err := s.client.doRequest(ctx, http.MethodGet, "/Users", nil, "", &users)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get users: %w", err)
	}

	return users, resp, nil
}

// GetUser retrieves details of a specific user given their user ID.
func (s *UsersService) GetUser(ctx context.Context, userID string) (*UserDto, *Response, error) {
	trimmed := strings.TrimSpace(userID)
	if trimmed == "" {
		return nil, nil, fmt.Errorf("jellyfin: user id cannot be empty")
	}

	path := fmt.Sprintf("/Users/%s", url.PathEscape(trimmed))
	var user UserDto
	resp, err := s.client.doRequest(ctx, http.MethodGet, path, nil, "", &user)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get user: %w", err)
	}

	return &user, resp, nil
}
