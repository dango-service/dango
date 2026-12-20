package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	jfconn "github.com/dango-service/dango/internal/connections/jellyfin"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-jellyfin"
	"github.com/dango-service/go-plex"
)

func (s *Server) syncJellyfinWatchlist(ctx context.Context, user *model.User) (watchlistSyncResult, error) {
	result := watchlistSyncResult{}
	if user == nil || !user.Enabled {
		return result, nil
	}
	connections, err := s.db.GetConnectionsByUserID(ctx, user.ID)
	if err != nil {
		return result, err
	}
	rules, err := s.db.GetSyncRules(ctx, user.ID)
	if err != nil {
		return result, err
	}
	trackers, err := s.db.GetTrackersByUserID(ctx, user.ID)
	if err != nil {
		return result, err
	}
	enabled, _ := s.enabledTrackerNames(trackers, "anime")
	if len(enabled) == 0 {
		return result, nil
	}
	service := jfconn.NewService("dango-sync-daemon", jellyfin.WithHTTPClient(s.httpClient))
	for _, connection := range connections {
		if !connection.IsActive || connection.ServerType != "jellyfin" {
			continue
		}
		if connection.RemoteUserID == "" || connection.RemoteUsername == "" {
			return result, errors.New("select the Jellyfin profile before synchronizing Favorites")
		}
		key, err := crypto.Decrypt(connection.ServerToken, s.encKey)
		if err != nil || key == "" {
			return result, errors.New("could not read the connected Jellyfin credentials")
		}
		seen := make(map[string]bool)
		for start := 0; ; {
			page, err := service.GetFavoriteItems(ctx, connection.ServerURL, key, connection.RemoteUserID, start, 100)
			if err != nil {
				return result, err
			}
			if page == nil {
				return result, errors.New("Jellyfin omitted the Favorites response")
			}
			if len(page.Items) == 0 {
				if page.TotalRecordCount > start {
					return result, errors.New("Jellyfin returned an incomplete Favorites page")
				}
				break
			}
			newItems := 0
			for _, favorite := range page.Items {
				if favorite.ID == "" || seen[favorite.ID] {
					continue
				}
				seen[favorite.ID] = true
				newItems++
				result.Checked++
				if favorite.UserData == nil || !favorite.UserData.IsFavorite || favorite.Name == "" ||
					(!strings.EqualFold(favorite.Type, "Series") && !strings.EqualFold(favorite.Type, "Movie")) ||
					syncExclusionReason(rules, favorite.Tags, favorite.Tags, favorite.Genres) != "" {
					result.Skipped++
					continue
				}
				item := favoriteMetadata(favorite)
				ids, err := s.watchlistAnimeIDs(item)
				if err != nil || (ids.AniList == 0 && ids.MAL == 0) {
					result.Skipped++
					continue
				}
				// Resolve the library so existing connection allowlists and routing
				// apply to Favorites exactly as they do to playback ingestion.
				ancestors, err := service.GetAncestors(ctx, connection.ServerURL, key, connection.RemoteUserID, favorite.ID)
				if err != nil {
					return result, fmt.Errorf("resolve favorite library: %w", err)
				}
				libraryID, libraryName := "", ""
				for _, ancestor := range ancestors {
					if strings.EqualFold(ancestor.Type, "CollectionFolder") {
						libraryID, libraryName = ancestor.ID, ancestor.Name
						break
					}
				}
				allowed, err := plexLibraryAllowed(connection.AllowedLibs, libraryID, libraryName)
				if err != nil {
					return result, err
				}
				routed := s.FilterTrackersForConnection(ctx, &connection, libraryName, libraryID, true, enabled)
				if libraryID == "" || !allowed || len(routed) == 0 {
					result.Skipped++
					continue
				}
				started, err := service.HasWatchActivity(ctx, connection.ServerURL, key, connection.RemoteUserID, &favorite)
				if err != nil {
					return result, fmt.Errorf("check favorite watch activity: %w", err)
				}
				if started {
					result.Skipped++
					continue
				}
				queued, err := s.enqueueWatchlistAnime(ctx, user.ID, item, ids, "jellyfin-watchlist", routed)
				if err != nil {
					return result, err
				}
				result.Queued += queued
				if queued == 0 {
					result.Skipped++
				}
			}
			next := start + len(page.Items)
			if (page.TotalRecordCount > 0 && next >= page.TotalRecordCount) || (page.TotalRecordCount == 0 && len(page.Items) < 100) {
				break
			}
			if newItems == 0 {
				return result, errors.New("Jellyfin repeated a Favorites page")
			}
			start = next
		}
	}
	return result, nil
}

func favoriteMetadata(item jellyfin.BaseItemDto) plex.MetadataItem {
	metadata := plex.MetadataItem{Title: item.Name, Year: item.ProductionYear, Type: "show"}
	if strings.EqualFold(item.Type, "Movie") {
		metadata.Type = "movie"
	}
	for _, source := range []struct{ provider, id string }{
		{"anilist", item.ProviderIds.AniList()}, {"mal", item.ProviderIds.MAL()},
		{"anidb", item.ProviderIds.AniDB()}, {"tvdb", item.ProviderIds.TVDB()},
		{"tmdb", item.ProviderIds.TMDB()}, {"imdb", item.ProviderIds.IMDb()},
	} {
		if source.id != "" {
			metadata.Guids = append(metadata.Guids, plex.Guid{ID: source.provider + "://" + source.id})
		}
	}
	return metadata
}
