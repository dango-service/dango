package api

import (
	"context"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

// readingCatalogTitle uses exact, family-scoped IDs, never a fuzzy title match.
// OriginalTitle retains the catalog title even if a client later supplied a
// damaged display title. Do not reject short titles: they can be legitimate.
func (s *Server) readingCatalogTitle(ctx context.Context, userID, mediaID, mediaType string) string {
	storedTitle := ""
	if s.db != nil {
		if entry, err := s.db.GetReadingLibraryEntryByTrackerID(ctx, userID, mediaID, mediaType); err == nil && entry != nil {
			if title := strings.TrimSpace(entry.OriginalTitle); title != "" {
				return title
			}
			if title := strings.TrimSpace(entry.Title); title != "" {
				storedTitle = title
			}
		}
	}
	if s.mappingsSvc != nil {
		prefix, value, _ := strings.Cut(mediaID, ":")
		id, _ := strconv.Atoi(value)
		if id > 0 {
			ids := map[string]any{}
			switch strings.ToLower(prefix) {
			case "mal", "myanimelist":
				ids["mal_id"] = id
			case "anilist":
				ids["anilist_id"] = id
			}
			if mapped := s.mappingsSvc.ResolveForType("", mediaType, ids); mapped != nil && model.ReadingFormatsCompatible(mediaType, mapped.Type) {
				return strings.TrimSpace(mapped.Title)
			}
		}
	}
	return storedTitle
}

func eventSourceType(server string) string {
	switch server {
	case "Plex":
		return "plex_webhook"
	case "Jellyfin":
		return "jellyfin_webhook"
	case "Silo":
		return "silo"
	case "Reading Webhook", "Reader API":
		return "reading_api"
	case "Scrobble API", "Video API":
		return "scrobble_api"
	case "Dango Library":
		return "dango_library"
	case "Dango Watchlist":
		return "dango_watchlist"
	case "Plex Watchlist":
		return "plex_watchlist"
	case "Silo Watchlist":
		return "silo_watchlist"
	case "Jellyfin Favorites":
		return "jellyfin_favorites"
	default:
		return "unknown"
	}
}
