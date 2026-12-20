package api

import (
	"context"
	"github.com/dango-service/dango/internal/providers/libraries/plex"
	plexsdk "github.com/dango-service/go-plex"
)

// These bridges preserve the legacy Jellyfin policy and existing callers while
// the production Plex coordinator consumes only neutral watchlist entries.
func (s *Server) watchlistAnimeIDs(item plexsdk.MetadataItem) (watchlistAnimeIDs, error) {
	return s.watchlistEntryAnimeIDs(plex.NormalizeWatchlistEntry(item))
}
func (s *Server) enqueuePlexWatchlistAnime(ctx context.Context, userID string, item plexsdk.MetadataItem, ids watchlistAnimeIDs) (int, error) {
	return s.enqueuePlannedAnime(ctx, userID, plex.NormalizeWatchlistEntry(item), ids, "plex-watchlist", nil)
}
func (s *Server) enqueueWatchlistAnime(ctx context.Context, userID string, item plexsdk.MetadataItem, ids watchlistAnimeIDs, source string, routed []string) (int, error) {
	return s.enqueuePlannedAnime(ctx, userID, plex.NormalizeWatchlistEntry(item), ids, source, routed)
}
