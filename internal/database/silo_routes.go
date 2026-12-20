package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

// SiloPosterSource finds a source occurrence for an exact catalog identity.
func (d *DB) SiloPosterSource(ctx context.Context, userID, mediaID string) (string, error) {
	var key string
	err := d.db.QueryRowContext(ctx, `SELECT p.source_key FROM sync_playback_observations p JOIN (
		SELECT id,user_id,media_item_id,created_at FROM sync_outbox
		UNION ALL SELECT id,user_id,media_item_id,created_at FROM sync_timeline
	) e ON e.id=p.event_id WHERE e.user_id=? AND e.media_item_id=? AND p.source_key LIKE 'silo:%'
	ORDER BY e.created_at DESC LIMIT 1`, userID, mediaID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// JellyfinPosterSource finds a Jellyfin source occurrence for an exact catalog identity.
func (d *DB) JellyfinPosterSource(ctx context.Context, userID, mediaID string) (string, error) {
	var key string
	err := d.db.QueryRowContext(ctx, `SELECT p.source_key FROM sync_playback_observations p JOIN (
		SELECT id,user_id,media_item_id,created_at FROM sync_outbox
		UNION ALL SELECT id,user_id,media_item_id,created_at FROM sync_timeline
	) e ON e.id=p.event_id WHERE e.user_id=? AND e.media_item_id=? AND p.source_key LIKE 'jellyfin:%'
	ORDER BY e.created_at DESC LIMIT 1`, userID, mediaID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// SiloEventRouteEnabled rechecks the exact source binding before the worker
// writes. Removing a source, changing its profile or disabling a library route
// must also suspend work that was queued earlier.
func (d *DB) SiloEventRouteEnabled(ctx context.Context, item *model.OutboxItem) (bool, error) {
	obs, err := d.GetPlaybackObservation(ctx, item.ID)
	if err != nil {
		return false, err
	}
	if obs == nil || !strings.HasPrefix(obs.SourceKey, "silo:") {
		return true, nil
	}
	parts := strings.SplitN(obs.SourceKey, ":", 5)
	if len(parts) != 5 {
		return false, fmt.Errorf("invalid Silo observation source")
	}
	profile, e := url.QueryUnescape(parts[2])
	if e != nil {
		return false, e
	}
	library, e := url.QueryUnescape(parts[3])
	if e != nil {
		return false, e
	}
	conn, err := d.GetConnectionByID(ctx, parts[1], item.UserID)
	if err != nil {
		return false, err
	}
	if conn == nil || !conn.IsActive || conn.ServerType != "silo" || conn.RemoteUserID != profile {
		return false, nil
	}
	raw, err := d.GetSetting(ctx, "sync_routing_"+item.UserID)
	if err != nil {
		return false, err
	}
	var routes map[string][]string
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &routes); err != nil {
			return false, err
		}
	}
	for _, tracker := range routes[model.LibraryRouteKey("silo", conn.ID, library)] {
		if canonicalReadingTracker(tracker) == canonicalReadingTracker(item.Tracker) {
			return true, nil
		}
	}
	return false, nil
}

func canonicalReadingTracker(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "mal" {
		return "myanimelist"
	}
	return s
}
