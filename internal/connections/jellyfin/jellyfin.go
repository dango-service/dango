package jellyfin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/go-jellyfin"
)

var (
	// ErrUserMismatch is returned when the webhook account does not match the configured user.
	ErrUserMismatch = errors.New("jellyfin: webhook username does not match connection")

	// ErrNotScrobbable is returned when playback is not completed.
	ErrNotScrobbable = errors.New("jellyfin: playback event is not completed")
)

// Service interacts with Jellyfin Server and parses its webhooks.
type Service struct {
	clientName string
	opts       []jellyfin.ClientOption
}

// NewService creates a new Jellyfin connection service.
func NewService(clientName string, opts ...jellyfin.ClientOption) *Service {
	if clientName == "" {
		clientName = "dango-sync-daemon"
	}
	return &Service{
		clientName: clientName,
		opts:       opts,
	}
}

// VerifyConnection verifies server reachability and API key validity by querying user accounts.
func (s *Service) VerifyConnection(ctx context.Context, serverURL, apiKey string) ([]jellyfin.UserDto, error) {
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)

	users, _, err := c.Users.GetUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: verify connection: %w", err)
	}
	return users, nil
}

// GetLibraries queries the root media libraries (Views) of the Jellyfin server.
func (s *Service) GetLibraries(ctx context.Context, serverURL, apiKey, userID string) ([]jellyfin.BaseItemDto, error) {
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)

	views, _, err := c.Library.GetViews(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: get views: %w", err)
	}
	return views, nil
}

// GetItem retrieves Jellyfin metadata for a webhook item so tags and genres on
// the series can be checked against the user's exclusion rules.
func (s *Service) GetItem(ctx context.Context, serverURL, apiKey, userID, itemID string) (*jellyfin.BaseItemDto, error) {
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)
	item, _, err := c.Library.GetItem(ctx, userID, itemID)
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: get item metadata: %w", err)
	}
	return item, nil
}

// GetAncestors retrieves the authoritative parent chain for an item. Jellyfin
// can omit ParentId from episode metadata even when the item belongs to a view.
func (s *Service) GetAncestors(ctx context.Context, serverURL, apiKey, userID, itemID string) ([]jellyfin.BaseItemDto, error) {
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)
	items, _, err := c.Library.GetAncestors(ctx, itemID, userID)
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: get item ancestors: %w", err)
	}
	return items, nil
}

// GetPlayedItems returns a page of watched episodes and movies for the
// connection's selected Jellyfin profile.
func (s *Service) GetPlayedItems(ctx context.Context, serverURL, apiKey, userID string, start, limit int) (*jellyfin.QueryResult, error) {
	opts := append([]jellyfin.ClientOption{
		jellyfin.WithClientInfo(s.clientName, "daemon", "dango-1", "1.0.0"),
	}, s.opts...)
	c := jellyfin.NewClient(serverURL, apiKey, opts...)
	items, _, err := c.Library.GetPlayedItems(ctx, userID,
		jellyfin.WithSort("DatePlayed,SortName", "Ascending"),
		jellyfin.WithStartIndex(start), jellyfin.WithLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: get played items: %w", err)
	}
	return items, nil
}

// ParseWebhook decodes the incoming JSON payload delivered by jellyfin-plugin-webhook.
func (s *Service) ParseWebhook(r *http.Request) (*jellyfin.WebhookPayload, error) {
	payload, err := jellyfin.ParseWebhook(r)
	if err != nil {
		return nil, fmt.Errorf("jellyfin service: parse webhook: %w", err)
	}
	return payload, nil
}

// NormalizeWebhook transforms a Jellyfin webhook payload into a normalized ScrobbleEvent.
func NormalizeWebhook(payload *jellyfin.WebhookPayload, targetUser string) (*plexconn.ScrobbleEvent, error) {
	if payload == nil {
		return nil, errors.New("jellyfin: webhook payload is nil")
	}

	// 1. Account Filtering
	if targetUser != "" {
		if !strings.EqualFold(payload.Username, targetUser) {
			return nil, fmt.Errorf("%w: event user %q != target %q", ErrUserMismatch, payload.Username, targetUser)
		}
	}
	if payload.ItemType != "" && !strings.EqualFold(payload.ItemType, "Episode") && !strings.EqualFold(payload.ItemType, "Movie") {
		return nil, ErrNotScrobbable
	}

	// 2. Playback Completion Check
	// Dango checks the user's completion threshold against live position after
	// loading the connection's rules. Do not hardcode the SDK's 90% threshold.
	if !payload.IsPlaybackStop() && !payload.IsUserDataSaved() && !payload.IsPlaybackProgress() {
		return nil, ErrNotScrobbable
	}

	// 3. Media Type Determination
	mediaType := "show"
	seriesTitle := payload.SeriesName
	if seriesTitle == "" {
		seriesTitle = payload.Name
	}

	seasonNum := payload.Season()
	if seasonNum < 0 {
		seasonNum = 1
	}
	epNum := payload.Episode()

	if strings.EqualFold(payload.ItemType, "movie") {
		mediaType = "movie"
		seriesTitle = payload.Name
		seasonNum = 1
		epNum = 1
	} else if strings.Contains(strings.ToLower(payload.SeriesName), "anime") || strings.Contains(strings.ToLower(payload.Name), "anime") {
		mediaType = "anime"
	}

	ev := &plexconn.ScrobbleEvent{
		Event:         payload.NotificationType,
		MediaType:     mediaType,
		SeriesTitle:   seriesTitle,
		EpisodeTitle:  payload.Name,
		SeasonNumber:  seasonNum,
		EpisodeNumber: epNum,
		RatingKey:     payload.ItemID,
		AniDB:         payload.ProviderIds.AniDB(),
		AniList:       payload.ProviderIds.AniList(),
		MAL:           payload.ProviderIds.MAL(),
		TVDB:          payload.ProviderIds.TVDB(),
		TMDB:          payload.ProviderIds.TMDB(),
		IMDb:          payload.ProviderIds.IMDb(),
		ServerTitle:   payload.ServerName,
		PlayerTitle:   payload.DeviceName,
		AccountTitle:  payload.Username,
	}

	return ev, nil
}
