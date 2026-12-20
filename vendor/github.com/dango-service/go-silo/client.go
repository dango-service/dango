// Package silo implements native Silo v2 reads without application policy.
package silo

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	Accounts       *AccountsService
	Library        *LibraryService
	Playback       *PlaybackService
	Catalog        *CatalogService
	Lists          *ListService
	base           string
	token, profile string
	http           *http.Client
}

// NewClient uses a durable Silo API key (Authorization: Bearer sa_...). Profile keys
// and account keys are both accepted, but a profile is always selected explicitly.
func NewClient(base, token string, options ...ClientOption) (*Client, error) {
	var opts clientOptions
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("Silo requires an HTTP(S) server base URL without credentials, query or fragment")
	}
	if strings.HasSuffix(u.Path, "/api/v2") {
		u.Path = strings.TrimSuffix(u.Path, "/api/v2")
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("Silo API key is required")
	}
	if !strings.HasPrefix(strings.TrimSpace(token), "sa_") {
		return nil, fmt.Errorf("use a durable Silo API key (sa_...), not a temporary login token")
	}
	h := http.Client{Timeout: 15 * time.Second}
	if opts.http != nil {
		h = *opts.http
	}
	if h.Timeout <= 0 {
		h.Timeout = 15 * time.Second
	}
	// Never forward a key to a reverse proxy's login page or another origin.
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client := &Client{base: u.String(), token: strings.TrimSpace(token), profile: strings.TrimSpace(opts.profile), http: &h}
	client.Accounts = &AccountsService{client: client}
	client.Library = &LibraryService{client: client}
	client.Playback = &PlaybackService{client: client}
	client.Catalog = &CatalogService{client: client}
	client.Lists = &ListService{client: client}
	return client, nil
}
