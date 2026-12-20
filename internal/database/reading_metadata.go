package database

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

// GetReadingLibraryEntryByTrackerID deliberately has no title fallback. Catalog
// numbers overlap between anime and reading, and entries belong to one user.
func (d *DB) GetReadingLibraryEntryByTrackerID(ctx context.Context, userID, mediaID string, kinds ...string) (*model.LibraryEntry, error) {
	prefix, value, ok := strings.Cut(strings.TrimSpace(mediaID), ":")
	id, err := strconv.Atoi(value)
	if !ok || err != nil || id <= 0 || userID == "" {
		return nil, nil
	}
	column := ""
	switch strings.ToLower(prefix) {
	case "mal", "myanimelist":
		column = "mal_id"
	case "anilist":
		column = "anilist_id"
	default:
		return nil, nil
	}
	family := "media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')"
	if len(kinds) > 0 {
		family = readingLibraryClassSQL(kinds[0])
	}
	row := d.db.QueryRowContext(ctx, `SELECT id, user_id, media_type, title, original_title, year,
		poster_url, poster_local_path, total_episodes, total_volumes, progress, status,
		tvdb_id, tmdb_id, imdb_id, anilist_id, mal_id, last_watched_at, created_at, updated_at, score
		FROM library_entries WHERE user_id = ? AND `+column+` = ?
		AND `+family+`
		ORDER BY updated_at DESC LIMIT 1`, userID, id)
	var entry model.LibraryEntry
	if err := scanLibraryEntry(row, &entry); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &entry, nil
}

func readingLibraryClassSQL(kind string) string {
	switch model.ReadingFormatClass(kind) {
	case "novel":
		return "media_type='novel'"
	case "comic":
		return "media_type IN ('manga','manhwa','manhua','oneshot')"
	default:
		return "media_type IN ('reading','chapter')"
	}
}
