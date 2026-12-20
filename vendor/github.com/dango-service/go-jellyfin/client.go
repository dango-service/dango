package jellyfin

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultClientName is sent in the MediaBrowser authorization header.
	DefaultClientName = "go-jellyfin"

	// DefaultDeviceName is sent in the MediaBrowser authorization header.
	DefaultDeviceName = "dango"

	// DefaultDeviceID is sent in the MediaBrowser authorization header.
	DefaultDeviceID = "dango-jellyfin-client"

	// DefaultVersion is sent in the MediaBrowser authorization header.
	DefaultVersion = "0.1.0"

	// DefaultMaxBodyBytes limits incoming JSON payloads to 10 MiB.
	DefaultMaxBodyBytes = 10 * 1024 * 1024
)

// Client is the Jellyfin Media Server REST API client.
type Client struct {
	httpClient   *http.Client
	baseURL      string
	token        string
	clientName   string
	deviceName   string
	deviceID     string
	version      string
	maxBodyBytes int64

	Users    *UsersService
	Library  *LibraryService
	Playback *PlaybackService
}

// NewClient creates a new Jellyfin Media Server client.
func NewClient(baseURL, token string, opts ...ClientOption) *Client {
	c := &Client{
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		baseURL:      strings.TrimRight(baseURL, "/"),
		token:        strings.TrimSpace(token),
		clientName:   DefaultClientName,
		deviceName:   DefaultDeviceName,
		deviceID:     DefaultDeviceID,
		version:      DefaultVersion,
		maxBodyBytes: DefaultMaxBodyBytes,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	c.Users = &UsersService{client: c}
	c.Library = &LibraryService{client: c}
	c.Playback = &PlaybackService{client: c}

	return c
}

// MediaBrowserAuthHeader generates the standard MediaBrowser authorization header.
func (c *Client) MediaBrowserAuthHeader() string {
	return fmt.Sprintf(`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s", Token="%s"`,
		c.clientName, c.deviceName, c.deviceID, c.version, c.token)
}

// UsersService provides access to Jellyfin user profiles and accounts.
type UsersService struct {
	client *Client
}

// LibraryService provides access to library views, items, and episodes.
type LibraryService struct {
	client *Client
}

// PlaybackService provides access to active playback sessions and watched state mutations.
type PlaybackService struct {
	client *Client
}
