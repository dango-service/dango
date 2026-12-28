package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// GetPosterURLByTrackerID queries library_entries for a stored poster URL matching tracker & id.
func (d *DB) GetPosterURLByTrackerID(ctx context.Context, tracker, id string) (string, error) {
	var query string
	switch strings.ToLower(tracker) {
	case "anilist":
		query = `SELECT poster_url FROM library_entries WHERE anilist_id = ? AND poster_url != '' LIMIT 1`
	case "mal", "myanimelist":
		query = `SELECT poster_url FROM library_entries WHERE mal_id = ? AND poster_url != '' LIMIT 1`
	case "tvdb":
		query = `SELECT poster_url FROM library_entries WHERE tvdb_id = ? AND poster_url != '' LIMIT 1`
	case "tmdb":
		query = `SELECT poster_url FROM library_entries WHERE tmdb_id = ? AND poster_url != '' LIMIT 1`
	case "imdb":
		query = `SELECT poster_url FROM library_entries WHERE imdb_id = ? AND poster_url != '' LIMIT 1`
	default:
		return "", nil
	}
	var posterURL string
	err := d.db.QueryRowContext(ctx, query, id).Scan(&posterURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return posterURL, nil
}

// GetPosterURLByTitle queries library_entries for a stored poster URL matching title.
func (d *DB) GetPosterURLByTitle(ctx context.Context, title string) (string, error) {
	if strings.TrimSpace(title) == "" {
		return "", nil
	}
	query := `SELECT poster_url FROM library_entries WHERE (LOWER(title) = LOWER(?) OR LOWER(original_title) = LOWER(?)) AND poster_url != '' LIMIT 1`
	var posterURL string
	err := d.db.QueryRowContext(ctx, query, title, title).Scan(&posterURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return posterURL, err
}

// GetLibraryPosterReferenceByTitle finds the user's library entry used by the
// Media Library poster proxy, even when poster_url itself is empty.
func (d *DB) GetLibraryPosterReferenceByTitle(ctx context.Context, userID, title string) (string, string, error) {
	return d.GetLibraryPosterReference(ctx, userID, title, "")
}

// GetSourceTitlesByIdentity returns titles only for an exact, profile-scoped catalog ID.
func (d *DB) GetSourceTitlesByIdentity(ctx context.Context, userID, mediaID, mediaType, format string) (string, string, error) {
	if mediaType == "movie" {
		format = "movie"
	}
	if mediaType == "show" || mediaType == "series" {
		format = "series"
	}
	if format == "movie" || format == "series" {
		var title, original string
		err := d.db.QueryRowContext(ctx, `SELECT title,original_title FROM library_source_titles WHERE user_id=? AND source_id=? AND video_format=?`, userID, mediaID, format).Scan(&title, &original)
		if !errors.Is(err, sql.ErrNoRows) {
			return title, original, err
		}
	}
	prefix, value, ok := strings.Cut(strings.TrimSpace(mediaID), ":")
	if !ok || value == "" || userID == "" {
		return "", "", nil
	}
	column := map[string]string{"tvdb": "tvdb_id", "tmdb": "tmdb_id", "imdb": "imdb_id"}[strings.ToLower(prefix)]
	if column == "" {
		return "", "", nil
	}
	filter := ""
	switch strings.ToLower(mediaType) {
	case "movie":
		filter = " AND media_type = 'movie'"
	case "anime":
		// A legacy category alone cannot establish the numeric ID namespace.
		return "", "", nil
	case "show", "series":
		filter = " AND media_type IN ('show', 'series')"
	default:
		return "", "", nil
	}
	var title, original string
	err := d.db.QueryRowContext(ctx, `SELECT title, COALESCE(original_title, '') FROM library_entries WHERE user_id = ? AND `+column+` = ?`+filter+` ORDER BY updated_at DESC LIMIT 1`, userID, value).Scan(&title, &original)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return title, original, err
}

// GetLibraryPosterReference finds the poster proxy target by title, then by a
// stable external source ID when catalog titles differ from the event title.
func (d *DB) GetLibraryPosterReference(ctx context.Context, userID, title, sourceMediaID string) (string, string, error) {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(title) == "" {
		if strings.TrimSpace(userID) == "" {
			return "", "", nil
		}
	}
	var id, posterURL string
	query := `
		SELECT id, poster_url FROM library_entries
		WHERE user_id = ? AND (LOWER(title) = LOWER(?) OR LOWER(original_title) = LOWER(?)`
	args := []any{userID, title, title}
	if prefix, value, ok := strings.Cut(strings.TrimSpace(sourceMediaID), ":"); ok && value != "" {
		switch strings.ToLower(prefix) {
		case "tvdb":
			query += ` OR tvdb_id = ?`
			args = append(args, value)
		case "tmdb":
			query += ` OR tmdb_id = ?`
			args = append(args, value)
		case "imdb":
			query += ` OR imdb_id = ?`
			args = append(args, value)
		case "anilist":
			query += ` OR anilist_id = ?`
			args = append(args, value)
		case "mal", "myanimelist":
			query += ` OR mal_id = ?`
			args = append(args, value)
		}
	}
	query += `)
		ORDER BY CASE WHEN LOWER(title) = LOWER(?) OR LOWER(original_title) = LOWER(?) THEN 0 ELSE 1 END,
		         CASE WHEN poster_url != '' OR COALESCE(anilist_id, 0) > 0 OR COALESCE(mal_id, 0) > 0 OR COALESCE(tvdb_id, '') != '' OR COALESCE(tmdb_id, '') != '' OR COALESCE(imdb_id, '') != '' THEN 0 ELSE 1 END,
		         last_watched_at DESC NULLS LAST, updated_at DESC LIMIT 1`
	args = append(args, title, title)
	err := d.db.QueryRowContext(ctx, query, args...).Scan(&id, &posterURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, posterURL, err
}

// LibraryFilter configures search, filtering, and pagination for media libraries.
type LibraryFilter struct {
	CatalogCategories   bool
	UserID              string
	MediaType           string // 'anime', 'show', 'series', 'manga', 'novel', 'reading', 'all'
	Status              string // 'CURRENT', 'COMPLETED', 'PAUSED', 'DROPPED', 'PLANNING', 'ALL'
	Search              string // searches title and original_title
	MirrorSeriesInAnime bool   // if true and MediaType == 'anime', also includes 'show'
	SortBy              string // 'last_watched_desc', 'title_asc', 'title_desc', 'progress_desc'
	Limit               int
	Offset              int
}

// LibraryStats provides count summaries for the media library.
type LibraryStats struct {
	TotalAnime     int `json:"total_anime"`
	TotalShows     int `json:"total_shows"`
	TotalReading   int `json:"total_reading"`
	TotalItems     int `json:"total_items"`
	TotalCompleted int `json:"total_completed"`
	TotalCurrent   int `json:"total_current"`
}

func isReadingMediaType(t string) bool {
	switch strings.ToLower(t) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading":
		return true
	default:
		return false
	}
}

type scannable interface {
	Scan(dest ...any) error
}

func scanLibraryEntry(row scannable, e *model.LibraryEntry, extra ...any) error {
	var year sql.NullInt64
	var totalVolumes sql.NullInt64
	var tvdb, tmdb, imdb sql.NullString
	var anilist, mal sql.NullInt64
	var lastWatched sql.NullTime
	var score sql.NullFloat64

	fields := []any{
		&e.ID, &e.UserID, &e.MediaType, &e.Title, &e.OriginalTitle, &year,
		&e.PosterURL, &e.PosterLocalPath, &e.TotalEpisodes, &totalVolumes,
		&e.Progress, &e.Status, &tvdb, &tmdb, &imdb,
		&anilist, &mal, &lastWatched, &e.CreatedAt, &e.UpdatedAt, &score,
	}
	err := row.Scan(append(fields, extra...)...)
	if err != nil {
		return err
	}

	if year.Valid {
		y := int(year.Int64)
		e.Year = &y
	}
	if totalVolumes.Valid {
		v := int(totalVolumes.Int64)
		e.TotalVolumes = &v
	}
	if tvdb.Valid {
		e.TVDBID = &tvdb.String
	}
	if tmdb.Valid {
		e.TMDBID = &tmdb.String
	}
	if imdb.Valid {
		e.IMDBID = &imdb.String
	}
	if anilist.Valid {
		a := int(anilist.Int64)
		e.AniListID = &a
	}
	if mal.Valid {
		m := int(mal.Int64)
		e.MALID = &m
	}
	if lastWatched.Valid {
		t := lastWatched.Time
		e.LastWatchedAt = &t
	}
	if score.Valid && score.Float64 > 0 {
		e.Score = &score.Float64
	}
	return nil
}

// UpsertLibrarySourceTitle records canonical source-level title metadata without
// optimistically creating or advancing a library_entries row before tracker sync.
func (d *DB) UpsertLibrarySourceTitle(ctx context.Context, userID, videoFormat, title, originalTitle string, tvdbID, tmdbID, imdbID *string, malID, aniID *int) error {
	if d == nil || d.db == nil || userID == "" || title == "" || (videoFormat != "movie" && videoFormat != "series") {
		return nil
	}
	for prefix, id := range map[string]*string{"tmdb": tmdbID, "tvdb": tvdbID, "imdb": imdbID} {
		if id == nil || *id == "" {
			continue
		}
		if _, err := d.db.ExecContext(ctx, `INSERT INTO library_source_titles(user_id,source_id,video_format,title,original_title,mal_id,anilist_id)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(user_id,source_id,video_format) DO UPDATE SET title=excluded.title,
			original_title=excluded.original_title,mal_id=excluded.mal_id,anilist_id=excluded.anilist_id`,
			userID, prefix+":"+*id, videoFormat, title, originalTitle, malID, aniID); err != nil {
			return err
		}
	}
	return nil
}

// UpsertLibraryEntry inserts a new entry or updates an existing one for the user.
func (d *DB) UpsertLibraryEntry(ctx context.Context, entry *model.LibraryEntry) error {
	if entry == nil || entry.UserID == "" || entry.Title == "" {
		return errors.New("dango: invalid library entry payload")
	}
	scoreSpecified := entry.Score != nil
	if entry.Score != nil {
		if err := ValidateScore(*entry.Score); err != nil {
			return err
		}
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if entry.SourceVideoFormat == "movie" || entry.SourceVideoFormat == "series" {
		for prefix, id := range map[string]*string{"tmdb": entry.TMDBID, "tvdb": entry.TVDBID, "imdb": entry.IMDBID} {
			if id == nil || *id == "" {
				continue
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO library_source_titles(user_id,source_id,video_format,title,original_title,mal_id,anilist_id)
				VALUES(?,?,?,?,?,?,?) ON CONFLICT(user_id,source_id,video_format) DO UPDATE SET title=excluded.title,
				original_title=excluded.original_title,mal_id=excluded.mal_id,anilist_id=excluded.anilist_id`,
				entry.UserID, prefix+":"+*id, entry.SourceVideoFormat, entry.Title, entry.OriginalTitle, entry.MALID, entry.AniListID)
			if err != nil {
				return err
			}
		}
	}

	// Part-level anime IDs take precedence over shared whole-show IDs.
	hasPartID := entry.MediaType == "anime" && (entry.AniListID != nil && *entry.AniListID > 0 || entry.MALID != nil && *entry.MALID > 0)
	partGuard := ""
	partArgs := []any{}
	if hasPartID || isReadingMediaType(entry.MediaType) {
		if entry.AniListID != nil && *entry.AniListID > 0 {
			partGuard += " AND (anilist_id IS NULL OR anilist_id=0 OR anilist_id=?)"
			partArgs = append(partArgs, *entry.AniListID)
		}
		if entry.MALID != nil && *entry.MALID > 0 {
			partGuard += " AND (mal_id IS NULL OR mal_id=0 OR mal_id=?)"
			partArgs = append(partArgs, *entry.MALID)
		}
	}
	var existing model.LibraryEntry
	var found bool

	// Match by ID if specified
	if entry.ID != "" {
		existingEntry, err := getLibraryEntryByID(ctx, tx, entry.UserID, entry.ID)
		if err != nil {
			return err
		}
		if existingEntry != nil {
			existing = *existingEntry
			found = true
		}
	}

	// Match by Tracker ID if provided
	if !found {
		var args []any
		args = append(args, entry.UserID)

		var idClauses []string
		if entry.AniListID != nil && *entry.AniListID > 0 {
			idClauses = append(idClauses, "anilist_id = ?")
			args = append(args, *entry.AniListID)
		}
		if entry.MALID != nil && *entry.MALID > 0 {
			idClauses = append(idClauses, "mal_id = ?")
			args = append(args, *entry.MALID)
		}
		if !hasPartID && entry.TVDBID != nil && *entry.TVDBID != "" {
			idClauses = append(idClauses, "tvdb_id = ?")
			args = append(args, *entry.TVDBID)
		}
		if !hasPartID && entry.TMDBID != nil && *entry.TMDBID != "" {
			idClauses = append(idClauses, "tmdb_id = ?")
			args = append(args, *entry.TMDBID)
		}

		if len(idClauses) > 0 {
			familySQL := "media_type = ?"
			if isReadingMediaType(entry.MediaType) {
				familySQL = readingLibraryClassSQL(entry.MediaType)
			}
			idArgs := args[1:]
			mergedExisting, mergedFound, err := mergeMatchingLibraryRowsTx(ctx, tx, entry, familySQL, idClauses, idArgs, partGuard, partArgs)
			if err != nil {
				return err
			}
			if mergedFound {
				existing = mergedExisting
				found = true
			} else {
				query := `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
				                 total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
				                 anilist_id, mal_id, last_watched_at, created_at, updated_at, score
				          FROM library_entries
				          WHERE NOT EXISTS(SELECT 1 FROM rating_local_parts rp WHERE rp.library_id=library_entries.id)
				            AND user_id = ? AND ` + familySQL + ` AND (` + strings.Join(idClauses, " OR ") + `)` + partGuard + ` LIMIT 1`
				args = []any{entry.UserID}
				if !isReadingMediaType(entry.MediaType) {
					args = append(args, entry.MediaType)
				}
				args = append(args, idArgs...)
				args = append(args, partArgs...)
				row := tx.QueryRowContext(ctx, query, args...)
				if err := scanLibraryEntry(row, &existing); err == nil {
					found = true
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
		}
	}

	// A provisional reading title can only match another unidentified entry.
	if !found && !(isReadingMediaType(entry.MediaType) && len(partArgs) > 0) {
		isReading := isReadingMediaType(entry.MediaType)
		var query string
		var row *sql.Row
		if isReading {
			query = `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
			                total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
			                anilist_id, mal_id, last_watched_at, created_at, updated_at, score
			         FROM library_entries
			         WHERE NOT EXISTS(SELECT 1 FROM rating_local_parts rp WHERE rp.library_id=library_entries.id) AND user_id = ? AND LOWER(title) = LOWER(?) AND ` + readingLibraryClassSQL(entry.MediaType) + `
                        AND COALESCE(anilist_id,0)=0 AND COALESCE(mal_id,0)=0 AND COALESCE(year,0)=COALESCE(?,0) LIMIT 1`
			row = tx.QueryRowContext(ctx, query, entry.UserID, entry.Title, entry.Year)
		} else {
			query = `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
			                total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
			                anilist_id, mal_id, last_watched_at, created_at, updated_at, score
			         FROM library_entries
			         WHERE NOT EXISTS(SELECT 1 FROM rating_local_parts rp WHERE rp.library_id=library_entries.id) AND user_id = ? AND LOWER(title) = LOWER(?) AND media_type = ?` + partGuard + ` LIMIT 1`
			args := append([]any{entry.UserID, entry.Title, entry.MediaType}, partArgs...)
			row = tx.QueryRowContext(ctx, query, args...)
		}
		if err := scanLibraryEntry(row, &existing); err == nil {
			found = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	now := time.Now().UTC()
	if entry.LastWatchedAt == nil {
		entry.LastWatchedAt = &now
	}

	if found {
		entry.ID = existing.ID
		if entry.Score == nil {
			entry.Score = existing.Score
		}

		if entry.Progress > 0 {
			if entry.Progress < existing.Progress {
				entry.Progress = existing.Progress
			}
		} else if existing.Progress > 0 {
			entry.Progress = existing.Progress
		}

		if entry.TotalEpisodes <= 0 && existing.TotalEpisodes > 0 {
			entry.TotalEpisodes = existing.TotalEpisodes
		}
		if entry.TotalVolumes == nil && existing.TotalVolumes != nil {
			entry.TotalVolumes = existing.TotalVolumes
		}

		if entry.Status == "" {
			if existing.Status != "" {
				entry.Status = existing.Status
			} else if entry.Progress > 0 {
				entry.Status = "CURRENT"
			} else {
				entry.Status = "PLANNING"
			}
		} else if existing.Status == "COMPLETED" && entry.Status == "CURRENT" && entry.Progress <= existing.Progress {
			entry.Status = "COMPLETED"
		}

		if entry.PosterURL == "" && existing.PosterURL != "" {
			entry.PosterURL = existing.PosterURL
		}
		if entry.PosterLocalPath == "" && existing.PosterLocalPath != "" {
			entry.PosterLocalPath = existing.PosterLocalPath
		}
		if entry.OriginalTitle == "" && existing.OriginalTitle != "" {
			entry.OriginalTitle = existing.OriginalTitle
		}
		if entry.Year == nil && existing.Year != nil {
			entry.Year = existing.Year
		}

		if entry.AniListID == nil && existing.AniListID != nil {
			entry.AniListID = existing.AniListID
		}
		if entry.MALID == nil && existing.MALID != nil {
			entry.MALID = existing.MALID
		}
		if entry.TVDBID == nil && existing.TVDBID != nil {
			entry.TVDBID = existing.TVDBID
		}
		if entry.TMDBID == nil && existing.TMDBID != nil {
			entry.TMDBID = existing.TMDBID
		}
		if entry.IMDBID == nil && existing.IMDBID != nil {
			entry.IMDBID = existing.IMDBID
		}

		updateQuery := `
			UPDATE library_entries SET
				media_type = ?, title = ?, original_title = ?, year = ?,
				poster_url = ?, poster_local_path = ?, total_episodes = ?, total_volumes = ?,
				progress = ?, status = ?, tvdb_id = ?, tmdb_id = ?, imdb_id = ?,
				anilist_id = ?, mal_id = ?, last_watched_at = ?, score = CASE WHEN ? THEN ? ELSE score END, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND user_id = ?`
		_, err := tx.ExecContext(ctx, updateQuery,
			entry.MediaType, entry.Title, entry.OriginalTitle, entry.Year,
			entry.PosterURL, entry.PosterLocalPath, entry.TotalEpisodes, entry.TotalVolumes,
			entry.Progress, entry.Status, entry.TVDBID, entry.TMDBID, entry.IMDBID,
			entry.AniListID, entry.MALID, entry.LastWatchedAt, scoreSpecified, nullableScore(entry.Score),
			entry.ID, entry.UserID,
		)
		if err != nil {
			return fmt.Errorf("dango: update library entry: %w", err)
		}
		return tx.Commit()
	}

	if hasPartID {
		var collision bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entries WHERE user_id=? AND media_type=? AND title=? AND year IS ?)`, entry.UserID, entry.MediaType, entry.Title, entry.Year).Scan(&collision); err != nil {
			return err
		}
		if collision {
			if strings.TrimSpace(entry.OriginalTitle) != "" && !strings.EqualFold(entry.Title, entry.OriginalTitle) {
				entry.Title = entry.OriginalTitle
			}
			// A parent show's year cannot establish the release year of another part.
			entry.Year = nil
		}
	}
	// Insert new record
	if entry.ID == "" {
		entry.ID = uuid.NewString()
	}
	if entry.Status == "" {
		if entry.Progress > 0 {
			entry.Status = "CURRENT"
		} else {
			entry.Status = "PLANNING"
		}
	}

	insertQuery := `
		INSERT INTO library_entries (
			id, user_id, media_type, title, original_title, year,
			poster_url, poster_local_path, total_episodes, total_volumes,
			progress, status, tvdb_id, tmdb_id, imdb_id,
			anilist_id, mal_id, last_watched_at, score, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
		)`
	_, err = tx.ExecContext(ctx, insertQuery,
		entry.ID, entry.UserID, entry.MediaType, entry.Title, entry.OriginalTitle, entry.Year,
		entry.PosterURL, entry.PosterLocalPath, entry.TotalEpisodes, entry.TotalVolumes,
		entry.Progress, entry.Status, entry.TVDBID, entry.TMDBID, entry.IMDBID,
		entry.AniListID, entry.MALID, entry.LastWatchedAt, nullableScore(entry.Score),
	)
	if err != nil {
		return fmt.Errorf("dango: insert library entry: %w", err)
	}
	return tx.Commit()
}

// GetLibraryEntries returns matching media library entries with total count.
func (d *DB) GetLibraryEntries(ctx context.Context, filter LibraryFilter) ([]*model.LibraryEntry, int, error) {
	if filter.UserID == "" {
		return nil, 0, errors.New("dango: user_id required for library entries")
	}

	where := []string{"user_id = ?"}
	args := []any{filter.UserID}

	table, category := "library_entries", "media_type"
	if filter.CatalogCategories {
		table, category = categorizedLibrary, "library_category"
	}
	cleanType := strings.ToLower(strings.TrimSpace(filter.MediaType))
	if cleanType == "anime" {
		if filter.MirrorSeriesInAnime {
			where = append(where, category+" IN ('anime', 'show')")
		} else {
			where = append(where, category+" = 'anime'")
		}
	} else if cleanType == "show" || cleanType == "shows" || cleanType == "series" || cleanType == "video" {
		where = append(where, category+" IN ('show', 'movie')")
	} else if cleanType == "tv" {
		where = append(where, category+" = 'show'")
	} else if cleanType == "reading" || cleanType == "manga" {
		where = append(where, category+" IN ('manga', 'manhwa', 'manhua', 'novel', 'oneshot')")
	} else if cleanType == "novel" || cleanType == "novels" {
		where = append(where, category+" = 'novel'")
	} else if cleanType != "" && cleanType != "all" {
		where = append(where, category+" = ?")
		args = append(args, cleanType)
	}

	cleanStatus := strings.ToUpper(strings.TrimSpace(filter.Status))
	if cleanStatus != "" && cleanStatus != "ALL" {
		where = append(where, "status = ?")
		args = append(args, cleanStatus)
	}

	cleanSearch := strings.TrimSpace(filter.Search)
	if cleanSearch != "" {
		where = append(where, "(title LIKE ? OR original_title LIKE ?)")
		pattern := "%" + cleanSearch + "%"
		args = append(args, pattern, pattern)
	}

	whereClause := " WHERE " + strings.Join(where, " AND ")

	countQuery := `SELECT COUNT(*) FROM ` + table + whereClause
	var total int
	if err := d.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("dango: count library entries: %w", err)
	}

	var orderClause string
	switch filter.SortBy {
	case "title_asc":
		orderClause = "ORDER BY title COLLATE NOCASE ASC"
	case "title_desc":
		orderClause = "ORDER BY title COLLATE NOCASE DESC"
	case "progress_desc":
		orderClause = "ORDER BY progress DESC, last_watched_at DESC"
	case "created_desc":
		orderClause = "ORDER BY created_at DESC"
	default:
		orderClause = "ORDER BY last_watched_at DESC NULLS LAST, updated_at DESC"
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	itemsQuery := `
		SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
		       total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
		       anilist_id, mal_id, last_watched_at, created_at, updated_at, score, ` + category + `
		FROM ` + table + whereClause + " " + orderClause + " LIMIT ? OFFSET ?"

	queryArgs := append(args, limit, offset)
	rows, err := d.db.QueryContext(ctx, itemsQuery, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("dango: query library entries: %w", err)
	}
	defer rows.Close()

	items := make([]*model.LibraryEntry, 0, limit)
	for rows.Next() {
		var e model.LibraryEntry
		if err := scanLibraryEntry(rows, &e, &e.LibraryCategory); err != nil {
			return nil, 0, fmt.Errorf("dango: scan library entry: %w", err)
		}
		items = append(items, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("dango: iterate library entries: %w", err)
	}

	return items, total, nil
}

// GetLibraryEntryByID retrieves a single media item by its primary key for a user.
func (d *DB) GetLibraryEntryByID(ctx context.Context, userID, id string) (*model.LibraryEntry, error) {
	return getLibraryEntryByID(ctx, d.db, userID, id)
}

func getLibraryEntryByID(ctx context.Context, conn playbackQuery, userID, id string) (*model.LibraryEntry, error) {
	query := `
		SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
		       total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
		       anilist_id, mal_id, last_watched_at, created_at, updated_at, score
		FROM library_entries
		WHERE user_id = ? AND id = ?
		LIMIT 1`
	var e model.LibraryEntry
	row := conn.QueryRowContext(ctx, query, userID, id)
	if err := scanLibraryEntry(row, &e); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("dango: get library entry by id: %w", err)
	}
	return &e, nil
}

// GetLibraryEntryByIDOnly retrieves a library entry by primary key ID alone (for media poster proxying).
func (d *DB) GetLibraryEntryByIDOnly(ctx context.Context, id string) (*model.LibraryEntry, error) {
	query := `
		SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
		       total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
		       anilist_id, mal_id, last_watched_at, created_at, updated_at, score
		FROM library_entries
		WHERE id = ?
		LIMIT 1`
	var e model.LibraryEntry
	row := d.db.QueryRowContext(ctx, query, id)
	if err := scanLibraryEntry(row, &e); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("dango: get library entry by id only: %w", err)
	}
	return &e, nil
}

// UpdateLibraryEntryProgress updates progress and status for an entry.
func (d *DB) UpdateLibraryEntryProgress(ctx context.Context, userID, id, status string, progress int) error {
	var query string
	var args []any
	if status != "" {
		query = `UPDATE library_entries SET status = ?, progress = ?, last_watched_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE user_id = ? AND id = ?`
		args = []any{strings.ToUpper(status), progress, userID, id}
	} else {
		query = `UPDATE library_entries SET progress = ?, last_watched_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE user_id = ? AND id = ?`
		args = []any{progress, userID, id}
	}
	res, err := d.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("dango: update library entry progress: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: update library entry progress affected rows: %w", err)
	}
	if rows == 0 {
		return errors.New("library entry not found")
	}
	return nil
}

// ClearLibraryEntryTotalVolumes removes stale values when a reading webhook
// previously stored the current volume as the catalog's total volume count.
func (d *DB) ClearLibraryEntryTotalVolumes(ctx context.Context, userID, id string) error {
	if userID == "" || id == "" {
		return errors.New("dango: user_id and library entry id are required")
	}
	_, err := d.db.ExecContext(ctx, `
		UPDATE library_entries
		SET total_volumes = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ? AND id = ? AND total_volumes IS NOT NULL`, userID, id)
	if err != nil {
		return fmt.Errorf("dango: clear library entry total volumes: %w", err)
	}
	return nil
}

// DeleteLibraryEntry removes a library item by ID.
func (d *DB) DeleteLibraryEntry(ctx context.Context, userID, id string) error {
	query := `DELETE FROM library_entries WHERE user_id = ? AND id = ?`
	res, err := d.db.ExecContext(ctx, query, userID, id)
	if err != nil {
		return fmt.Errorf("dango: delete library entry: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: delete library entry rows affected: %w", err)
	}
	if rows == 0 {
		return errors.New("library entry not found")
	}
	return nil
}

// GetLibraryStats summarizes library counts by format and status.
func (d *DB) GetLibraryStats(ctx context.Context, userID string) (*LibraryStats, error) {
	query := `
		SELECT
			COALESCE(SUM(CASE WHEN library_category = 'anime' THEN 1 ELSE 0 END), 0) AS total_anime,
			COALESCE(SUM(CASE WHEN library_category = 'show' THEN 1 ELSE 0 END), 0) AS total_shows,
			COALESCE(SUM(CASE WHEN library_category IN ('manga', 'manhwa', 'manhua', 'novel', 'oneshot') THEN 1 ELSE 0 END), 0) AS total_reading,
			COUNT(*) AS total_items,
			COALESCE(SUM(CASE WHEN status = 'COMPLETED' THEN 1 ELSE 0 END), 0) AS total_completed,
			COALESCE(SUM(CASE WHEN status = 'CURRENT' THEN 1 ELSE 0 END), 0) AS total_current
		FROM ` + categorizedLibrary + `
		WHERE user_id = ?`
	var s LibraryStats
	err := d.db.QueryRowContext(ctx, query, userID).Scan(
		&s.TotalAnime, &s.TotalShows, &s.TotalReading, &s.TotalItems, &s.TotalCompleted, &s.TotalCurrent,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("dango: get library stats: %w", err)
	}
	return &s, nil
}
