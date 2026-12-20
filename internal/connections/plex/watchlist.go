package plex

import (
	"context"
	goplex "github.com/dango-service/go-plex"
	"net/http"
	"time"
)

// WatchlistPage is retained for existing callers; the SDK owns its wire contract.
type WatchlistPage = goplex.WatchlistPage

func (s *Service) GetWatchlist(ctx context.Context, httpClient *http.Client, token string, start, limit int) (*WatchlistPage, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	client := goplex.NewClient("", token, goplex.WithHTTPClient(httpClient), goplex.WithClientIdentifier(s.clientID), goplex.WithProduct("dango"), goplex.WithMaxBodyBytes(8<<20))
	return client.Watchlist.Get(ctx, start, limit)
}
