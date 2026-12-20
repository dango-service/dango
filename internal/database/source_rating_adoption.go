package database

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

// AdoptSourceRating attaches a previously imported source rating to the library
// row playback created later. Its evidence, local score, and authority are
// committed together, so Undo cannot race a separate hydration write.
func (d *DB) AdoptSourceRating(ctx context.Context, userID string, entry *model.LibraryEntry, sourcePrefix string, score float64, provider string) (bool, error) {
	if entry == nil || entry.ID == "" || userID == "" || provider != "plex" && provider != "jellyfin" || !strings.HasPrefix(sourcePrefix, provider+"-rating:") || !strings.HasSuffix(sourcePrefix, ":") {
		return false, nil
	}
	identity := strings.Split(strings.TrimSuffix(strings.TrimPrefix(sourcePrefix, provider+"-rating:"), ":"), ":")
	if len(identity) != 2 || identity[0] == "" || identity[1] == "" {
		return false, nil
	}
	if err := ValidateScore(score); err != nil {
		return false, err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var kind string
	var aniID, malID sql.NullInt64
	var tvdbID, tmdbID, imdbID sql.NullString
	var current sql.NullFloat64
	err = tx.QueryRowContext(ctx, `SELECT media_type,anilist_id,mal_id,tvdb_id,tmdb_id,imdb_id,score FROM library_entries WHERE id=? AND user_id=?`, entry.ID, userID).
		Scan(&kind, &aniID, &malID, &tvdbID, &tmdbID, &imdbID, &current)
	if err != nil {
		return false, err
	}
	owner, err := libraryRatingSource(ctx, tx, userID, entry.ID)
	if err != nil {
		return false, err
	}
	if current.Valid || owner != "" {
		return false, nil
	}
	kind = strings.ToLower(kind)
	sources := []string{}
	if kind == "anime" || model.IsReadingMediaType(kind) {
		if aniID.Valid && aniID.Int64 > 0 {
			sources = append(sources, "anilist:"+strconv.FormatInt(aniID.Int64, 10))
		}
		if malID.Valid && malID.Int64 > 0 {
			sources = append(sources, "mal:"+strconv.FormatInt(malID.Int64, 10))
		}
		if model.IsReadingMediaType(kind) {
			kind = "manga"
		}
	} else if kind == "show" || kind == "series" || kind == "movie" {
		if kind == "series" {
			kind = "show"
		}
		for _, catalog := range []struct {
			prefix string
			id     sql.NullString
		}{{"tvdb", tvdbID}, {"tmdb", tmdbID}, {"imdb", imdbID}} {
			if catalog.id.Valid && catalog.id.String != "" {
				sources = append(sources, catalog.prefix+":"+catalog.id.String)
			}
		}
	}
	if len(sources) == 0 {
		return false, nil
	}
	// The prefix is literal, not LIKE: wildcard characters in a server/item ID
	// must not adopt another connection's rating. Source IDs never use titles.
	const events = `WITH events AS (
		SELECT id,idempotency_key,user_id,media_type,media_item_id,status FROM sync_outbox
		UNION ALL SELECT t.id,t.idempotency_key,t.user_id,t.media_type,t.media_item_id,t.status FROM sync_timeline t
		WHERE NOT EXISTS(SELECT 1 FROM sync_outbox o WHERE o.id=t.id)) `
	match := `e.user_id=? AND e.media_type=? AND substr(e.idempotency_key,1,length(?))=? AND c.score=? AND e.media_item_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(sources)), ",") + `)`
	args := []any{userID, "rate_" + kind, sourcePrefix, sourcePrefix, score}
	for _, source := range sources {
		args = append(args, source)
	}
	var group string
	err = tx.QueryRowContext(ctx, events+`SELECT e.idempotency_key FROM events e JOIN sync_rating_changes c ON c.event_id=e.id WHERE `+match+` ORDER BY c.rowid DESC LIMIT 1`, args...).Scan(&group)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	groupArgs := append(append([]any{}, args...), group)
	rows, err := tx.QueryContext(ctx, events+`SELECT c.event_id,e.status,c.library_entry_id FROM events e JOIN sync_rating_changes c ON c.event_id=e.id WHERE `+match+` AND e.idempotency_key=?`, groupArgs...)
	if err != nil {
		return false, err
	}
	ids := []string{}
	for rows.Next() {
		var id, status, libraryID string
		if err := rows.Scan(&id, &status, &libraryID); err != nil {
			rows.Close()
			return false, err
		}
		if status == "undone" || libraryID != "" {
			rows.Close()
			return false, nil
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ids) == 0 {
		return false, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_rating_changes SET library_entry_id=?,correction_group_id=?,before_score=NULL WHERE event_id=? AND library_entry_id=''`, entry.ID, group, id); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_rating_sources(event_id,before_source,after_source) VALUES(?,'',?)
			ON CONFLICT(event_id) DO UPDATE SET before_source='',after_source=excluded.after_source`, id, provider); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE library_entries SET score=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND user_id=?`, nullableScore(&score), entry.ID, userID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO library_rating_sources(library_entry_id,source,updated_at) VALUES(?,?,?)`, entry.ID, provider, time.Now().UTC()); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
