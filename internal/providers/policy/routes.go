// Package policy holds routing decisions shared by task producers and workers.
package policy

import (
	"context"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

type ReadingRoutes interface {
	ReadingTrackerEnabled(context.Context, string, string) (bool, error)
}

// RouteEnabled checks account and media routing without opening credentials or
// making network requests. Reader progress and manual corrections use the same
// visible route, including tasks persisted before that route replaced SyncManga.
func RouteEnabled(ctx context.Context, routes ReadingRoutes, auth *model.TrackerAuth, tracker, operation, mediaType string) (bool, error) {
	if auth == nil || !auth.IsEnabled {
		return false, nil
	}
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "mal" {
		tracker = "myanimelist"
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if (operation == "progress" || operation == "edit") && model.IsReadingMediaType(mediaType) && (tracker == "anilist" || tracker == "myanimelist") {
		return routes.ReadingTrackerEnabled(ctx, auth.UserID, tracker)
	}
	switch mediaType {
	case "":
		return true, nil
	case "anime":
		return auth.SyncAnime, nil
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return auth.SyncManga, nil
	case "show", "series", "movie":
		return auth.SyncShows, nil
	default:
		return false, nil
	}
}
