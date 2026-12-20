package jellyfin

import (
	"net/http"
	"strings"
)

// ClientOption configures a Client instance.
type ClientOption func(*Client)

// WithHTTPClient overrides the default HTTP client used for requests.
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(c *Client) {
		if httpClient != nil {
			c.httpClient = httpClient
		}
	}
}

// WithClientInfo configures client identification headers used in MediaBrowser authorization.
func WithClientInfo(clientName, deviceName, deviceID, version string) ClientOption {
	return func(c *Client) {
		if trimmed := strings.TrimSpace(clientName); trimmed != "" {
			c.clientName = trimmed
		}
		if trimmed := strings.TrimSpace(deviceName); trimmed != "" {
			c.deviceName = trimmed
		}
		if trimmed := strings.TrimSpace(deviceID); trimmed != "" {
			c.deviceID = trimmed
		}
		if trimmed := strings.TrimSpace(version); trimmed != "" {
			c.version = trimmed
		}
	}
}

// WithMaxBodyBytes sets the maximum allowed response body size (default: 10 MiB).
func WithMaxBodyBytes(maxBytes int64) ClientOption {
	return func(c *Client) {
		if maxBytes > 0 {
			c.maxBodyBytes = maxBytes
		}
	}
}
