package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	ReadingRoutingKey  = "__manga_reading__"
	AnimeAPIRoutingKey = "__api_anime__"
	VideoAPIRoutingKey = "__api_video__"
)

func VideoAPIRoute(mediaType string) string {
	if mediaType == "anime" {
		return AnimeAPIRoutingKey
	}
	return VideoAPIRoutingKey
}

func APITokenRouteKey(tokenHash, kind string) string {
	return "api:" + tokenHash + ":" + kind
}

func (d *DB) SaveScrobbleTokenEvent(ctx context.Context, eventID, tokenHash string) error {
	if strings.TrimSpace(eventID) == "" || strings.TrimSpace(tokenHash) == "" {
		return nil
	}
	_, err := d.db.ExecContext(ctx, `INSERT OR REPLACE INTO scrobble_token_events(event_id, token_hash) VALUES(?, ?)`, eventID, tokenHash)
	return err
}

func (d *DB) ScrobbleEventTokenHash(ctx context.Context, eventID string) (string, error) {
	if strings.TrimSpace(eventID) == "" {
		return "", nil
	}
	var tokenHash string
	err := d.db.QueryRowContext(ctx, `SELECT token_hash FROM scrobble_token_events WHERE event_id = ?`, eventID).Scan(&tokenHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tokenHash, err
}

func (d *DB) GetAPITokenScopes(ctx context.Context, userID string) (map[string]map[string]bool, error) {
	raw, err := d.GetSetting(ctx, "api_token_scopes_"+userID)
	if err != nil {
		return nil, err
	}
	scopes := map[string]map[string]bool{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &scopes); err != nil {
			return nil, fmt.Errorf("decode api token scopes: %w", err)
		}
	}
	return scopes, nil
}

func (d *DB) APITokenScopeEnabled(ctx context.Context, userID, tokenHash, scope string) (bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return true, nil
	}
	scopes, err := d.GetAPITokenScopes(ctx, userID)
	if err != nil {
		return false, err
	}
	entry, ok := scopes[tokenHash]
	if !ok {
		return true, nil
	}
	enabled, hasScope := entry[scope]
	if !hasScope {
		return true, nil
	}
	return enabled, nil
}

func (d *DB) APITokenRouteEnabled(ctx context.Context, userID, tokenHash, mediaType, tracker string) (bool, error) {
	isReading := modelReadingKind(mediaType)
	scope := "video"
	kind := "video"
	fallbackKey := VideoAPIRoute(mediaType)
	if isReading {
		scope = "reading"
		kind = "reading"
		fallbackKey = ReadingRoutingKey
		canon := canonicalRouteTracker(tracker)
		if canon != "anilist" && canon != "myanimelist" {
			return false, nil
		}
	} else if strings.EqualFold(strings.TrimSpace(mediaType), "anime") {
		kind = "anime"
	}

	if strings.TrimSpace(tokenHash) != "" {
		scopeOK, err := d.APITokenScopeEnabled(ctx, userID, tokenHash, scope)
		if err != nil {
			return false, err
		}
		if !scopeOK {
			return false, nil
		}
		raw, err := d.GetSetting(ctx, "sync_routing_"+userID)
		if err != nil {
			return false, err
		}
		var routing map[string][]string
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &routing); err != nil {
				return false, fmt.Errorf("decode profile routes: %w", err)
			}
		}
		tokenKey := APITokenRouteKey(tokenHash, kind)
		if allowed, configured := routing[tokenKey]; configured {
			for _, target := range allowed {
				if canonicalRouteTracker(target) == canonicalRouteTracker(tracker) {
					return true, nil
				}
			}
			return false, nil
		}
	}
	return d.ProfileRouteEnabled(ctx, userID, fallbackKey, tracker)
}

func (d *DB) EventAPIRouteEnabled(ctx context.Context, itemID, userID, mediaType, tracker string) (bool, error) {
	tokenHash, err := d.ScrobbleEventTokenHash(ctx, itemID)
	if err != nil {
		return false, err
	}
	return d.APITokenRouteEnabled(ctx, userID, tokenHash, mediaType, tracker)
}

func modelReadingKind(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return true
	}
	return false
}

// ReadingTrackerEnabled is the route used by reader chapter updates. The old
// per-account SyncManga flag does not represent the dedicated reader route.
// A missing route retains the same defaults shown in the routing UI; an
// explicitly empty route disables all reader destinations.
func (d *DB) ReadingTrackerEnabled(ctx context.Context, userID, tracker string) (bool, error) {
	tracker = canonicalRouteTracker(tracker)
	if tracker != "anilist" && tracker != "myanimelist" {
		return false, nil
	}
	return d.ProfileRouteEnabled(ctx, userID, ReadingRoutingKey, tracker)
}

func canonicalRouteTracker(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "mal" {
		return "myanimelist"
	}
	return name
}

func (d *DB) ProfileRouteEnabled(ctx context.Context, userID, key, tracker string) (bool, error) {
	raw, err := d.GetSetting(ctx, "sync_routing_"+userID)
	if err != nil {
		return false, err
	}
	var routing map[string][]string
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &routing); err != nil {
			return false, fmt.Errorf("decode profile routes: %w", err)
		}
	}
	allowed, configured := routing[key]
	if !configured {
		return true, nil
	}
	for _, target := range allowed {
		if canonicalRouteTracker(target) == canonicalRouteTracker(tracker) {
			return true, nil
		}
	}
	return false, nil
}

// InferVideoMediaTypeByIdentifiers looks up an unambiguous previously synced
// video category ("anime", "show", or "movie") in library_entries for external IDs.
func (d *DB) InferVideoMediaTypeByIdentifiers(ctx context.Context, userID, tvdbID, tmdbID, imdbID string) (string, error) {
	if strings.TrimSpace(userID) == "" {
		return "", nil
	}
	clauses := []string{}
	args := []any{userID}
	if v := strings.TrimSpace(tvdbID); v != "" {
		clauses = append(clauses, "tvdb_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(tmdbID); v != "" {
		clauses = append(clauses, "tmdb_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(imdbID); v != "" {
		clauses = append(clauses, "imdb_id = ?")
		args = append(args, strings.ToLower(v))
	}
	if len(clauses) == 0 {
		return "", nil
	}
	query := `SELECT DISTINCT media_type FROM library_entries WHERE user_id = ? AND media_type IN ('anime', 'show', 'movie') AND (` + strings.Join(clauses, " OR ") + `)`
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	found := ""
	for rows.Next() {
		var kind string
		if scanErr := rows.Scan(&kind); scanErr != nil {
			return "", scanErr
		}
		if found != "" && found != kind {
			return "", nil
		}
		found = kind
	}
	return found, rows.Err()
}
