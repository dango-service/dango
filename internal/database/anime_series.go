package database

import (
	"context"
	"strconv"
	"strings"
)

// Only a successful video sync with a resolved ID in the destination catalog
// supplies evidence. Numeric IDs in the reading catalogs have a different scope.
const confirmedAnimeSyncs = `(SELECT id, user_id, media_item_id FROM sync_timeline
	WHERE status='completed' AND tracker IN ('anilist','myanimelist','mal')
	AND media_type IN ('anime','show','series','edit_anime','rate_anime','rate_show','plan_anime','plan_show')
	AND ((tracker='anilist' AND target_media_id GLOB 'anilist:[1-9]*')
		OR (tracker IN ('myanimelist','mal') AND target_media_id GLOB 'mal:[1-9]*'))
	AND substr(target_media_id,instr(target_media_id,':')+1) NOT GLOB '*[^0-9]*')`

// Library categories describe the work. Tracker writes continue using the
// source media type and its season coordinates.
const categorizedLibrary = `(SELECT e.*, CASE WHEN e.media_type='show' AND (
	e.anilist_id>0 OR e.mal_id>0 OR EXISTS (
		SELECT 1 FROM anime_series_sources s WHERE s.user_id=e.user_id
		AND s.source_id IN ('tvdb:'||e.tvdb_id, 'tmdb:'||e.tmdb_id, 'imdb:'||e.imdb_id))
	OR EXISTS (SELECT 1 FROM ` + confirmedAnimeSyncs + ` t WHERE t.user_id=e.user_id
		AND t.media_item_id IN ('tvdb:'||NULLIF(e.tvdb_id,''), 'tmdb:'||NULLIF(e.tmdb_id,''), 'imdb:'||NULLIF(e.imdb_id,''), 'library:'||e.id))
	OR EXISTS (SELECT 1 FROM (
		SELECT event_id FROM sync_manual_corrections WHERE library_entry_id=e.id
		UNION ALL SELECT event_id FROM sync_rating_changes WHERE library_entry_id=e.id
		UNION ALL SELECT i.event_id FROM watchlist_works w JOIN watchlist_intents i ON i.work_id=w.id
			WHERE w.user_id=e.user_id AND w.library_entry_id=e.id
	) linked CROSS JOIN ` + confirmedAnimeSyncs + ` t ON t.id=linked.event_id AND t.user_id=e.user_id)
	) THEN 'anime' ELSE e.media_type END AS library_category FROM library_entries e
	WHERE e.media_type <> 'show' OR NOT EXISTS (
		SELECT 1 FROM (
			SELECT mal_id,anilist_id FROM library_entries
			WHERE media_type='anime' AND user_id=e.user_id AND mal_id=e.mal_id AND e.mal_id>0
			UNION ALL SELECT mal_id,anilist_id FROM library_entries
			WHERE media_type='anime' AND user_id=e.user_id AND anilist_id=e.anilist_id AND e.anilist_id>0
			UNION ALL SELECT mal_id,anilist_id FROM library_entries
			WHERE media_type='anime' AND user_id=e.user_id AND tvdb_id=e.tvdb_id AND e.tvdb_id<>''
		) a
		WHERE (COALESCE(e.mal_id,0)=0 OR COALESCE(a.mal_id,0)=0 OR e.mal_id=a.mal_id)
		AND (COALESCE(e.anilist_id,0)=0 OR COALESCE(a.anilist_id,0)=0 OR e.anilist_id=a.anilist_id))
	) AS categorized`

// RecordAnimeSeries retains positive catalog evidence before or after a scan
// creates the local library row. Never match local entries by display title.
func (d *DB) RecordAnimeSeries(ctx context.Context, userID, sourceID string) error {
	provider, id, ok := strings.Cut(sourceID, ":")
	if !ok || userID == "" || (provider != "tvdb" && provider != "tmdb" && provider != "imdb") {
		return nil
	}
	digits := id
	if provider == "imdb" {
		if !strings.HasPrefix(id, "tt") {
			return nil
		}
		digits = strings.TrimPrefix(id, "tt")
	}
	if n, err := strconv.ParseUint(digits, 10, 64); err != nil || n == 0 {
		return nil
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO anime_series_sources(user_id,source_id) VALUES(?,?) ON CONFLICT DO NOTHING`, userID, sourceID)
	return err
}
