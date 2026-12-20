package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/dango-service/go-plex"
)

var (
	// ErrUserMismatch is returned when the webhook account does not match the configured user.
	ErrUserMismatch = errors.New("plex: webhook user account does not match connection")

	// ErrLibraryIgnored is returned when the media item is from an unmonitored library section.
	ErrLibraryIgnored = errors.New("plex: media item is from an untracked library section")

	// ErrNotScrobbable is returned when the event is not a scrobble or playback event.
	ErrNotScrobbable = errors.New("plex: event type is not scrobbable")
)

// ScrobbleEvent is the normalized scrobble data extracted from a Plex webhook event.
type ScrobbleEvent struct {
	Event         string   `json:"event"`
	MediaType     string   `json:"media_type"`
	SeriesTitle   string   `json:"series_title"`
	EpisodeTitle  string   `json:"episode_title"`
	SeasonNumber  int      `json:"season_number"`
	EpisodeNumber int      `json:"episode_number"`
	RatingKey     string   `json:"rating_key"`
	Guid          string   `json:"guid"`
	AniDB         string   `json:"anidb,omitempty"`
	AniList       string   `json:"anilist,omitempty"`
	MAL           string   `json:"mal,omitempty"`
	TVDB          string   `json:"tvdb,omitempty"`
	TMDB          string   `json:"tmdb,omitempty"`
	IMDb          string   `json:"imdb,omitempty"`
	Year          int      `json:"year,omitempty"`
	ServerTitle   string   `json:"server_title"`
	PlayerTitle   string   `json:"player_title"`
	AccountTitle  string   `json:"account_title"`
	UserRating    *float64 `json:"user_rating,omitempty"`
	LibraryTitle  string   `json:"library_title,omitempty"`
	LibraryID     string   `json:"library_id,omitempty"`
}

// Service provides methods to interact with Plex Media Server and Plex.tv.
type Service struct {
	clientID string
	client   *plex.Client
}

// NewService creates a new Plex connection service.
func NewService(clientID string, opts ...plex.ClientOption) *Service {
	if clientID == "" {
		clientID = "dango-sync-daemon"
	}
	allOpts := append([]plex.ClientOption{plex.WithClientIdentifier(clientID), plex.WithProduct("dango")}, opts...)
	c := plex.NewClient("", "", allOpts...)
	return &Service{
		clientID: clientID,
		client:   c,
	}
}

// CreatePIN generates a new Plex OAuth PIN on plex.tv.
func (s *Service) CreatePIN(ctx context.Context) (*plex.PIN, error) {
	pin, err := s.client.Auth.CreatePIN(ctx)
	if err != nil {
		return nil, fmt.Errorf("plex service: create pin: %w", err)
	}
	return pin, nil
}

// CheckPIN polls plex.tv for the authorization status of a PIN.
func (s *Service) CheckPIN(ctx context.Context, pinID int64) (*plex.PIN, error) {
	pin, err := s.client.Auth.CheckPIN(ctx, pinID)
	if err != nil {
		return nil, fmt.Errorf("plex service: check pin: %w", err)
	}
	return pin, nil
}

// DiscoverServers queries plex.tv to discover all available PMS server devices for a token.
func (s *Service) DiscoverServers(ctx context.Context, token string) ([]plex.ServerDevice, error) {
	devices, err := s.client.Discovery.DiscoverServers(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("plex service: discover servers: %w", err)
	}
	return devices, nil
}

// Client creates and returns an authenticated Plex client for the given server URL and token.
func (s *Service) Client(serverURL, token string) *plex.Client {
	return plex.NewClient(serverURL, token,
		plex.WithClientIdentifier(s.clientID),
		plex.WithProduct("dango"),
	)
}

// GetLibraries connects to a specific Plex Media Server and retrieves its library sections.
func (s *Service) GetLibraries(ctx context.Context, serverURL, token string) ([]plex.Section, error) {
	c := plex.NewClient(serverURL, token,
		plex.WithClientIdentifier(s.clientID),
		plex.WithProduct("dango"),
	)
	sections, _, err := c.Library.GetSections(ctx)
	if err != nil {
		return nil, fmt.Errorf("plex service: get libraries from %s: %w", serverURL, err)
	}
	return sections, nil
}

// ParseWebhook decodes an incoming Plex webhook multipart HTTP request.
func (s *Service) ParseWebhook(r *http.Request) (*plex.WebhookPayload, error) {
	payload, err := plex.ParseWebhook(r)
	if err != nil {
		return nil, fmt.Errorf("plex service: parse webhook: %w", err)
	}
	return payload, nil
}

func (ev *ScrobbleEvent) SeriesProviderIDs() map[string]string {
	return map[string]string{
		"anilist": ev.AniList, "mal": ev.MAL, "anidb": ev.AniDB,
		"tvdb": ev.TVDB, "tmdb": ev.TMDB, "imdb": ev.IMDb,
	}
}

// SeriesAnimeIDs reads catalog IDs from the series itself or the explicit series
// GUID on an episode. Episode and season IDs use different coordinates.
func SeriesAnimeIDs(meta *plex.MetadataItem) (anilist, mal string) {
	if meta == nil {
		return "", ""
	}
	var guids []plex.Guid
	switch strings.ToLower(meta.Type) {
	case "show":
		guids = append(append([]plex.Guid(nil), meta.Guids...), plex.Guid{ID: meta.Guid})
	case "episode":
		guids = []plex.Guid{{ID: meta.GrandparentGuid}}
	}
	for _, guid := range guids {
		n, err := strconv.Atoi(guid.Value())
		if err != nil || n <= 0 {
			continue
		}
		switch guid.Scheme() {
		case "anilist":
			anilist = strconv.Itoa(n)
		case "mal", "myanimelist":
			mal = strconv.Itoa(n)
		}
	}
	return
}

// NormalizeWebhook transforms a Plex webhook payload into a normalized ScrobbleEvent.
// It filters by allowed libraries and remote username if provided.
func NormalizeWebhook(payload *plex.WebhookPayload, allowedLibs []string, targetUser string) (*ScrobbleEvent, error) {
	if payload == nil {
		return nil, errors.New("plex: webhook payload is nil")
	}

	// 1. Account Filtering
	if targetUser != "" {
		if !strings.EqualFold(payload.Account.Title, targetUser) {
			return nil, fmt.Errorf("%w: event user %q != target %q", ErrUserMismatch, payload.Account.Title, targetUser)
		}
	}

	// 2. Library Filtering
	sectionID := payload.Metadata.LibrarySectionID.String()
	if len(allowedLibs) > 0 && sectionID != "" {
		if !slices.Contains(allowedLibs, sectionID) {
			return nil, fmt.Errorf("%w: section id %q not in %v", ErrLibraryIgnored, sectionID, allowedLibs)
		}
	}

	// 3. Media Type Determination
	meta := payload.Metadata
	ani, mal := SeriesAnimeIDs(&meta)
	mediaType := "show"
	seriesTitle := meta.GrandparentTitle
	if seriesTitle == "" {
		seriesTitle = meta.ParentTitle
	}
	if seriesTitle == "" {
		seriesTitle = meta.Title
	}

	seasonNum := meta.ParentIndex
	if meta.Type == "movie" {
		seasonNum = 1
	} else if seasonNum < 0 {
		seasonNum = 1
	}
	// Note: For TV and Anime, seasonNum == 0 is preserved as Plex Season 0 (Specials / OVAs).
	epNum := meta.Index

	// Check if movie
	if meta.Type == "movie" {
		mediaType = "movie"
		seriesTitle = meta.Title
		seasonNum = 1
		epNum = 1
	} else {
		// Detect anime by genre or section title
		isAnime := ani != "" || mal != ""
		if strings.Contains(strings.ToLower(meta.LibrarySectionTitle), "anime") {
			isAnime = true
		}
		for _, g := range meta.Genre {
			if strings.EqualFold(g.Tag, "anime") {
				isAnime = true
				break
			}
		}
		if isAnime {
			mediaType = "anime"
		}
	}

	ev := &ScrobbleEvent{
		Event:         payload.Event,
		MediaType:     mediaType,
		SeriesTitle:   seriesTitle,
		EpisodeTitle:  meta.Title,
		SeasonNumber:  seasonNum,
		EpisodeNumber: epNum,
		RatingKey:     meta.RatingKey.String(),
		Guid:          meta.Guid,
		AniDB:         meta.AniDB(),
		AniList:       ani,
		MAL:           mal,
		TVDB:          meta.TVDB(),
		TMDB:          meta.TMDB(),
		IMDb:          meta.IMDb(),
		Year:          meta.Year,
		ServerTitle:   payload.Server.Title,
		PlayerTitle:   payload.Player.Title,
		AccountTitle:  payload.Account.Title,
		UserRating:    payload.Rating,
		LibraryTitle:  meta.LibrarySectionTitle,
		LibraryID:     sectionID,
	}

	return ev, nil
}
