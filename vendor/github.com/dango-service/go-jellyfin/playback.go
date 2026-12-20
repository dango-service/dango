package jellyfin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PlayerStateInfo contains playback status for an active session.
type PlayerStateInfo struct {
	PositionTicks int64  `json:"PositionTicks,omitempty"`
	IsPaused      bool   `json:"IsPaused"`
	PlayMethod    string `json:"PlayMethod,omitempty"`
}

// SessionInfoDto represents an active playback session on the Jellyfin server.
type SessionInfoDto struct {
	ID             string           `json:"Id"`
	UserID         string           `json:"UserId"`
	UserName       string           `json:"UserName"`
	Client         string           `json:"Client"`
	DeviceName     string           `json:"DeviceName"`
	DeviceID       string           `json:"DeviceId"`
	NowPlayingItem *BaseItemDto     `json:"NowPlayingItem,omitempty"`
	PlayState      *PlayerStateInfo `json:"PlayState,omitempty"`
}

// PositionSeconds returns current playback position in seconds (10,000,000 ticks = 1 sec).
func (s *SessionInfoDto) PositionSeconds() float64 {
	if s.PlayState == nil || s.PlayState.PositionTicks <= 0 {
		return 0
	}
	return float64(s.PlayState.PositionTicks) / 10000000.0
}

// IsPlaying returns true if a media item is currently actively playing (not paused).
func (s *SessionInfoDto) IsPlaying() bool {
	return s.NowPlayingItem != nil && s.PlayState != nil && !s.PlayState.IsPaused
}

// GetSessions retrieves all active streaming playback sessions from the server.
func (s *PlaybackService) GetSessions(ctx context.Context) ([]SessionInfoDto, *Response, error) {
	var sessions []SessionInfoDto
	resp, err := s.client.doRequest(ctx, http.MethodGet, "/Sessions", nil, "", &sessions)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: get sessions: %w", err)
	}

	return sessions, resp, nil
}

// MarkPlayed marks a media item as watched for the given user.
func (s *PlaybackService) MarkPlayed(ctx context.Context, userID, itemID string, datePlayed *time.Time) (*UserItemDataDto, *Response, error) {
	trimmedUser := strings.TrimSpace(userID)
	if trimmedUser == "" {
		return nil, nil, fmt.Errorf("jellyfin: user id cannot be empty")
	}
	trimmedItem := strings.TrimSpace(itemID)
	if trimmedItem == "" {
		return nil, nil, fmt.Errorf("jellyfin: item id cannot be empty")
	}

	path := fmt.Sprintf("/Users/%s/PlayedItems/%s", url.PathEscape(trimmedUser), url.PathEscape(trimmedItem))
	if datePlayed != nil && !datePlayed.IsZero() {
		v := url.Values{}
		v.Set("datePlayed", datePlayed.UTC().Format(time.RFC3339))
		path += "?" + v.Encode()
	}

	var data UserItemDataDto
	resp, err := s.client.doRequest(ctx, http.MethodPost, path, nil, "", &data)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: mark item played: %w", err)
	}

	return &data, resp, nil
}

// MarkUnplayed unmarks a media item as watched for the given user.
func (s *PlaybackService) MarkUnplayed(ctx context.Context, userID, itemID string) (*UserItemDataDto, *Response, error) {
	trimmedUser := strings.TrimSpace(userID)
	if trimmedUser == "" {
		return nil, nil, fmt.Errorf("jellyfin: user id cannot be empty")
	}
	trimmedItem := strings.TrimSpace(itemID)
	if trimmedItem == "" {
		return nil, nil, fmt.Errorf("jellyfin: item id cannot be empty")
	}

	path := fmt.Sprintf("/Users/%s/PlayedItems/%s", url.PathEscape(trimmedUser), url.PathEscape(trimmedItem))
	var data UserItemDataDto
	resp, err := s.client.doRequest(ctx, http.MethodDelete, path, nil, "", &data)
	if err != nil {
		return nil, resp, fmt.Errorf("jellyfin: mark item unplayed: %w", err)
	}

	return &data, resp, nil
}
