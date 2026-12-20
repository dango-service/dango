package jellyfin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Standard notification types emitted by jellyfin-plugin-webhook.
const (
	NotificationPlaybackStart    = "PlaybackStart"
	NotificationPlaybackProgress = "PlaybackProgress"
	NotificationPlaybackStop     = "PlaybackStop"
	NotificationUserCreated      = "UserCreated"
	NotificationItemAdded        = "ItemAdded"
	NotificationUserDataSaved    = "UserDataSaved"
)

// WebhookPayload represents the event payload sent by jellyfin-plugin-webhook.
type WebhookPayload struct {
	ServerID                 string      `json:"ServerId,omitempty"`
	ServerName               string      `json:"ServerName,omitempty"`
	ServerVersion            string      `json:"ServerVersion,omitempty"`
	ServerURL                string      `json:"ServerUrl,omitempty"`
	NotificationType         string      `json:"NotificationType"`
	Timestamp                string      `json:"Timestamp,omitempty"`
	UtcTimestamp             string      `json:"UtcTimestamp,omitempty"`
	UserID                   string      `json:"UserId,omitempty"`
	Username                 string      `json:"Username,omitempty"`
	DeviceID                 string      `json:"DeviceId,omitempty"`
	DeviceName               string      `json:"DeviceName,omitempty"`
	ClientName               string      `json:"ClientName,omitempty"`
	PlaySessionID            string      `json:"PlaySessionId,omitempty"`
	ItemID                   string      `json:"ItemId,omitempty"`
	ItemType                 string      `json:"ItemType,omitempty"` // "Episode", "Movie", "Series"
	Name                     string      `json:"Name,omitempty"`
	SeriesName               string      `json:"SeriesName,omitempty"`
	SeasonNumber             int         `json:"SeasonNumber,omitempty"`
	SeasonNumber00           string      `json:"SeasonNumber00,omitempty"`
	EpisodeNumber            int         `json:"EpisodeNumber,omitempty"`
	EpisodeNumber00          string      `json:"EpisodeNumber00,omitempty"`
	Overview                 string      `json:"Overview,omitempty"`
	RunTime                  string      `json:"RunTime,omitempty"`
	PlaybackPosition         string      `json:"PlaybackPosition,omitempty"`
	PlaybackPositionTicks    int64       `json:"PlaybackPositionTicks,omitempty"`
	RunTimeTicks             int64       `json:"RunTimeTicks,omitempty"`
	PlayedToCompletion       bool        `json:"PlayedToCompletion,omitempty"`
	LastPlayedDate           string      `json:"LastPlayedDate,omitempty"`
	PlayCount                int         `json:"PlayCount,omitempty"`
	IsPaused                 bool        `json:"IsPaused,omitempty"`
	ProviderIds              ProviderIds `json:"ProviderIds,omitempty"`
	playbackPositionTicksSet bool
}

// UnmarshalJSON preserves whether a zero playback position was actually sent.
func (p *WebhookPayload) UnmarshalJSON(data []byte) error {
	type payloadAlias WebhookPayload
	var value payloadAlias
	decoded := struct {
		*payloadAlias
		PositionTicks *int64 `json:"PlaybackPositionTicks"`
	}{payloadAlias: &value}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("jellyfin: decode webhook payload: %w", err)
	}
	*p = WebhookPayload(value)
	if decoded.PositionTicks != nil {
		p.PlaybackPositionTicks = *decoded.PositionTicks
		p.playbackPositionTicksSet = true
	}
	return nil
}

// HasPlaybackPositionTicks distinguishes an explicit zero from an omitted field.
func (p *WebhookPayload) HasPlaybackPositionTicks() bool {
	return p.playbackPositionTicksSet || p.PlaybackPositionTicks != 0
}

// IsPlaybackStart checks if the event marks playback initiation.
func (p *WebhookPayload) IsPlaybackStart() bool {
	return strings.EqualFold(p.NotificationType, NotificationPlaybackStart)
}

// IsPlaybackProgress checks if the event reports ongoing playback progress.
func (p *WebhookPayload) IsPlaybackProgress() bool {
	return strings.EqualFold(p.NotificationType, NotificationPlaybackProgress)
}

// IsPlaybackStop checks if the event marks playback termination.
func (p *WebhookPayload) IsPlaybackStop() bool {
	return strings.EqualFold(p.NotificationType, NotificationPlaybackStop)
}

// IsUserDataSaved reports a watch-state update, including manually marked items.
func (p *WebhookPayload) IsUserDataSaved() bool {
	return strings.EqualFold(p.NotificationType, NotificationUserDataSaved)
}

// Season returns the season number, parsing SeasonNumber00 if SeasonNumber is 0.
func (p *WebhookPayload) Season() int {
	if p.SeasonNumber > 0 {
		return p.SeasonNumber
	}
	if p.SeasonNumber00 != "" {
		if val, err := strconv.Atoi(p.SeasonNumber00); err == nil {
			return val
		}
	}
	return 0
}

// Episode returns the episode number, parsing EpisodeNumber00 if EpisodeNumber is 0.
func (p *WebhookPayload) Episode() int {
	if p.EpisodeNumber > 0 {
		return p.EpisodeNumber
	}
	if p.EpisodeNumber00 != "" {
		if val, err := strconv.Atoi(p.EpisodeNumber00); err == nil {
			return val
		}
	}
	return 0
}

// IsCompleted checks if the media was played to completion or reached >= 90% progress.
func (p *WebhookPayload) IsCompleted() bool {
	if p.PlayedToCompletion {
		return true
	}
	if p.RunTimeTicks > 0 && p.PlaybackPositionTicks > 0 {
		ratio := float64(p.PlaybackPositionTicks) / float64(p.RunTimeTicks)
		return ratio >= 0.90
	}
	return false
}

// ParseWebhook parses an incoming HTTP request payload from jellyfin-plugin-webhook.
func ParseWebhook(r *http.Request) (*WebhookPayload, error) {
	if r == nil {
		return nil, fmt.Errorf("jellyfin: http request cannot be nil")
	}

	if r.Method != http.MethodPost {
		return nil, fmt.Errorf("jellyfin: invalid webhook method %s: %w", r.Method, ErrBadRequest)
	}

	limitedReader := io.LimitReader(r.Body, DefaultMaxBodyBytes)
	var payload WebhookPayload
	if err := json.NewDecoder(limitedReader).Decode(&payload); err != nil {
		return nil, fmt.Errorf("jellyfin: decode webhook json: %w", err)
	}

	if payload.NotificationType == "" {
		return nil, fmt.Errorf("jellyfin: missing NotificationType in webhook payload: %w", ErrBadRequest)
	}

	return &payload, nil
}
