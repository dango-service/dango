package silo

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// PlaybackService exposes native reads; compatibility methods on Client delegate here.
type PlaybackService struct{ client *Client }

func (s *PlaybackService) CompletedProgress(ctx context.Context, library, cursor string, limit int) (Collection[Progress], error) {
	var result Collection[Progress]
	if s.client.profile == "" || strings.TrimSpace(library) == "" || limit < 1 || limit > 200 {
		return result, fmt.Errorf("Silo completed progress requires an explicit profile, library and a limit between 1 and 200")
	}
	q := url.Values{"status": {"completed"}, "library_id": {library}, "limit": {fmt.Sprint(limit)}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	err := s.client.get(ctx, "progress", q, &result)
	return result, err
}

// CompletedProgress preserves the original Client API.
func (c *Client) CompletedProgress(ctx context.Context, library, cursor string, limit int) (Collection[Progress], error) {
	return c.Playback.CompletedProgress(ctx, library, cursor, limit)
}
