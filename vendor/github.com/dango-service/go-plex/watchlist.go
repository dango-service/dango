package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultWatchlistURL is the authenticated account's universal cloud list.
const DefaultWatchlistURL = "https://discover.provider.plex.tv/library/sections/watchlist/all"

// WatchlistService reads the token owner's list. The consuming application must
// verify that this account is the profile whose watchlist it intends to read.
type WatchlistService struct{ client *Client }

type WatchlistPage struct {
	Items []MetadataItem
	Total int
	Size  int
}

func (s *WatchlistService) Get(ctx context.Context, start, limit int) (*WatchlistPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("plex: watchlist context: %w", err)
	}
	c := s.client
	if strings.TrimSpace(c.token) == "" || start < 0 || limit <= 0 {
		return nil, fmt.Errorf("plex: watchlist requires an account token, non-negative start and positive limit")
	}
	u, err := url.Parse(c.watchlistURL)
	if err != nil {
		return nil, fmt.Errorf("plex: parse watchlist endpoint: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("plex: invalid watchlist endpoint")
	}
	q := u.Query()
	q.Set("includeGuids", "1")
	q.Set("includeCollections", "1")
	q.Set("includeExternalMedia", "1")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("plex: create watchlist request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", c.token)
	req.Header.Set("X-Plex-Client-Identifier", c.clientID)
	req.Header.Set("X-Plex-Product", c.product)
	req.Header.Set("X-Plex-Container-Start", strconv.Itoa(start))
	req.Header.Set("X-Plex-Container-Size", strconv.Itoa(limit))
	transport := *c.httpClient
	if transport.Timeout <= 0 {
		transport.Timeout = 15 * time.Second
	}
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := transport.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex: get watchlist: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var cause error
		switch resp.StatusCode {
		case 401:
			cause = ErrUnauthorized
		case 404:
			cause = ErrNotFound
		case 400:
			cause = ErrBadRequest
		default:
			cause = fmt.Errorf("plex: HTTP %d", resp.StatusCode)
		}
		return nil, &ErrorResponse{StatusCode: resp.StatusCode, Err: cause}
	}
	var wire struct {
		MediaContainer *struct {
			Metadata  []MetadataItem `json:"Metadata"`
			TotalSize int            `json:"totalSize"`
			Size      int            `json:"size"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, c.maxBodyBytes)).Decode(&wire); err != nil {
		return nil, fmt.Errorf("plex: decode watchlist: %w", err)
	}
	if wire.MediaContainer == nil {
		return nil, fmt.Errorf("plex: watchlist response omitted MediaContainer")
	}
	page := wire.MediaContainer
	if page.TotalSize == 0 && resp.Header.Get("X-Plex-Container-Total-Size") != "" {
		page.TotalSize, err = strconv.Atoi(resp.Header.Get("X-Plex-Container-Total-Size"))
		if err != nil {
			return nil, fmt.Errorf("plex: invalid watchlist pagination: %w", err)
		}
	}
	if page.TotalSize < 0 || page.Size < 0 {
		return nil, fmt.Errorf("plex: watchlist response contains invalid pagination")
	}
	if page.Size == 0 {
		page.Size = len(page.Metadata)
	}
	return &WatchlistPage{Items: page.Metadata, Total: page.TotalSize, Size: page.Size}, nil
}
