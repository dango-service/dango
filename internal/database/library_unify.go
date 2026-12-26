package database

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

// ResolveSameRequestPeerIDs returns unambiguous AniList and MAL IDs confirmed by
// sibling tasks belonging to the exact same source request (user + idempotency
// key + compatible media family + season + episode). Season-0 specials and
// conflicting IDs are never crossed with unrelated entries.
func (d *DB) ResolveSameRequestPeerIDs(ctx context.Context, userID, idempotencyKey, mediaType string, season, episode int) (int, int, error) {
	if userID == "" || strings.TrimSpace(idempotencyKey) == "" || strings.TrimSpace(mediaType) == "" {
		return 0, 0, nil
	}
	isReading := isReadingMediaType(mediaType)
	readingClass := model.ReadingFormatClass(mediaType)

	const query = `
		SELECT media_type, media_item_id, target_media_id
		FROM (
			SELECT media_type, media_item_id, target_media_id, status
			FROM sync_outbox
			WHERE user_id = ? AND idempotency_key = ? AND season_number = ? AND episode_number = ?
			UNION ALL
			SELECT t.media_type, t.media_item_id, t.target_media_id, t.status
			FROM sync_timeline t
			WHERE t.user_id = ? AND t.idempotency_key = ? AND t.season_number = ? AND t.episode_number = ?
			  AND NOT EXISTS (SELECT 1 FROM sync_outbox o WHERE o.id = t.id)
		)
		WHERE status = 'completed'`

	rows, err := d.db.QueryContext(ctx, query,
		userID, idempotencyKey, season, episode,
		userID, idempotencyKey, season, episode,
	)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()

	aniID, malID := 0, 0
	recordAni := func(v int) bool {
		if v <= 0 {
			return true
		}
		if aniID > 0 && aniID != v {
			return false
		}
		aniID = v
		return true
	}
	recordMAL := func(v int) bool {
		if v <= 0 {
			return true
		}
		if malID > 0 && malID != v {
			return false
		}
		malID = v
		return true
	}

	for rows.Next() {
		var rowType, mediaItemID, targetID string
		if err := rows.Scan(&rowType, &mediaItemID, &targetID); err != nil {
			return 0, 0, err
		}
		if isReading {
			if !isReadingMediaType(rowType) || model.ReadingFormatClass(rowType) != readingClass {
				continue
			}
		} else if !strings.EqualFold(rowType, mediaType) {
			continue
		}
		for _, raw := range []string{targetID, mediaItemID} {
			raw = strings.TrimSpace(raw)
			if raw == "" || raw == "unmapped" {
				continue
			}
			if ani, mal, ok := model.ReadingPair(raw); ok {
				if !recordAni(ani) || !recordMAL(mal) {
					return 0, 0, nil
				}
				continue
			}
			ns, val, ok := strings.Cut(raw, ":")
			if !ok {
				continue
			}
			id, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || id <= 0 {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(ns)) {
			case "anilist":
				if !recordAni(id) {
					return 0, 0, nil
				}
			case "mal", "myanimelist":
				if !recordMAL(id) {
					return 0, 0, nil
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	return aniID, malID, nil
}

func isLocalRatingPartTx(ctx context.Context, tx *sql.Tx, libraryID string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rating_local_parts WHERE library_id = ?)`, libraryID).Scan(&exists)
	return exists, err
}

func libraryStatusRank(status string) int {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "COMPLETED":
		return 5
	case "REPEATING":
		return 4
	case "CURRENT":
		return 3
	case "PAUSED":
		return 2
	case "DROPPED":
		return 1
	case "PLANNING":
		return 0
	default:
		return -1
	}
}

func canSafelyMergeLibraryEntries(a, b model.LibraryEntry) bool {
	if a.AniListID != nil && *a.AniListID > 0 && b.AniListID != nil && *b.AniListID > 0 && *a.AniListID != *b.AniListID {
		return false
	}
	if a.MALID != nil && *a.MALID > 0 && b.MALID != nil && *b.MALID > 0 && *a.MALID != *b.MALID {
		return false
	}
	if a.Score != nil && *a.Score > 0 && b.Score != nil && *b.Score > 0 && *a.Score != *b.Score {
		return false
	}
	if !isReadingMediaType(a.MediaType) {
		if a.TVDBID != nil && *a.TVDBID != "" && b.TVDBID != nil && *b.TVDBID != "" && *a.TVDBID != *b.TVDBID {
			return false
		}
		if a.TMDBID != nil && *a.TMDBID != "" && b.TMDBID != nil && *b.TMDBID != "" && *a.TMDBID != *b.TMDBID {
			return false
		}
		if a.IMDBID != nil && *a.IMDBID != "" && b.IMDBID != nil && *b.IMDBID != "" && *a.IMDBID != *b.IMDBID {
			return false
		}
	}
	return true
}

func chooseLibraryMergeWinner(a, b model.LibraryEntry) (winner, loser model.LibraryEntry) {
	aScored := a.Score != nil && *a.Score > 0
	bScored := b.Score != nil && *b.Score > 0
	if aScored != bScored {
		if aScored {
			return a, b
		}
		return b, a
	}
	if a.Progress != b.Progress {
		if a.Progress > b.Progress {
			return a, b
		}
		return b, a
	}
	aBoth := a.AniListID != nil && *a.AniListID > 0 && a.MALID != nil && *a.MALID > 0
	bBoth := b.AniListID != nil && *b.AniListID > 0 && b.MALID != nil && *b.MALID > 0
	if aBoth != bBoth {
		if aBoth {
			return a, b
		}
		return b, a
	}
	if (a.PosterLocalPath != "" || a.PosterURL != "") != (b.PosterLocalPath != "" || b.PosterURL != "") {
		if a.PosterLocalPath != "" || a.PosterURL != "" {
			return a, b
		}
		return b, a
	}
	return a, b
}

// mergeMatchingLibraryRowsTx merges split partial rows (e.g. one holding only
// anilist_id and another holding only mal_id) when an upsert supplies a
// confirmed non-conflicting pair. It never merges rating_local_parts, entries
// with conflicting IDs, or entries with conflicting explicit scores.
func mergeMatchingLibraryRowsTx(ctx context.Context, tx *sql.Tx, entry *model.LibraryEntry, familySQL string, idClauses []string, idArgs []any, partGuard string, partArgs []any) (model.LibraryEntry, bool, error) {
	var empty model.LibraryEntry
	canMerge := (isReadingMediaType(entry.MediaType) || entry.MediaType == "anime") &&
		entry.AniListID != nil && *entry.AniListID > 0 &&
		entry.MALID != nil && *entry.MALID > 0 &&
		len(idClauses) > 0
	if !canMerge {
		return empty, false, nil
	}

	query := `SELECT id, user_id, media_type, title, original_title, year, poster_url, poster_local_path,
	                 total_episodes, total_volumes, progress, status, tvdb_id, tmdb_id, imdb_id,
	                 anilist_id, mal_id, last_watched_at, created_at, updated_at, score
	          FROM library_entries
	          WHERE user_id = ? AND ` + familySQL + ` AND (` + strings.Join(idClauses, " OR ") + `)` + partGuard + `
	          ORDER BY CASE WHEN score IS NOT NULL AND score > 0 THEN 0 ELSE 1 END, progress DESC, updated_at DESC`
	args := []any{entry.UserID}
	if !isReadingMediaType(entry.MediaType) {
		args = append(args, entry.MediaType)
	}
	args = append(args, idArgs...)
	args = append(args, partArgs...)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return empty, false, err
	}
	var candidates []model.LibraryEntry
	for rows.Next() {
		var c model.LibraryEntry
		if err := scanLibraryEntry(rows, &c); err != nil {
			rows.Close()
			return empty, false, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return empty, false, err
	}
	rows.Close()

	if len(candidates) == 0 {
		return empty, false, nil
	}

	// Exclude protected local rating parts up front so they are never selected
	// as the merge winner or prevent eligible duplicate rows from merging.
	eligible := make([]model.LibraryEntry, 0, len(candidates))
	for _, c := range candidates {
		isPart, err := isLocalRatingPartTx(ctx, tx, c.ID)
		if err != nil {
			return empty, false, err
		}
		if !isPart {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return empty, false, nil
	}
	if len(eligible) == 1 {
		return eligible[0], true, nil
	}

	// Select the first eligible candidate as the anchor winner, then absorb
	// compatible partial duplicates without touching conflicting scores.
	winner := eligible[0]
	for _, cand := range eligible[1:] {
		if !canSafelyMergeLibraryEntries(winner, cand) {
			continue
		}
		w, l := chooseLibraryMergeWinner(winner, cand)
		if err := absorbLibraryEntryTx(ctx, tx, entry.UserID, &w, l); err != nil {
			return empty, false, err
		}
		winner = w
	}
	return winner, true, nil
}

func absorbLibraryEntryTx(ctx context.Context, tx *sql.Tx, userID string, winner *model.LibraryEntry, loser model.LibraryEntry) error {
	if winner.Score == nil && loser.Score != nil {
		winner.Score = loser.Score
	}
	if loser.Progress > winner.Progress {
		winner.Progress = loser.Progress
	}
	if libraryStatusRank(loser.Status) > libraryStatusRank(winner.Status) {
		winner.Status = loser.Status
	}
	if winner.TotalEpisodes <= 0 && loser.TotalEpisodes > 0 {
		winner.TotalEpisodes = loser.TotalEpisodes
	}
	if winner.TotalVolumes == nil && loser.TotalVolumes != nil {
		winner.TotalVolumes = loser.TotalVolumes
	}
	if winner.PosterURL == "" && loser.PosterURL != "" {
		winner.PosterURL = loser.PosterURL
	}
	if winner.PosterLocalPath == "" && loser.PosterLocalPath != "" {
		winner.PosterLocalPath = loser.PosterLocalPath
	}
	if winner.OriginalTitle == "" && loser.OriginalTitle != "" {
		winner.OriginalTitle = loser.OriginalTitle
	}
	if winner.Title == "" && loser.Title != "" {
		winner.Title = loser.Title
	}
	if winner.Year == nil && loser.Year != nil {
		winner.Year = loser.Year
	}
	if winner.AniListID == nil && loser.AniListID != nil {
		winner.AniListID = loser.AniListID
	}
	if winner.MALID == nil && loser.MALID != nil {
		winner.MALID = loser.MALID
	}
	if winner.TVDBID == nil && loser.TVDBID != nil {
		winner.TVDBID = loser.TVDBID
	}
	if winner.TMDBID == nil && loser.TMDBID != nil {
		winner.TMDBID = loser.TMDBID
	}
	if winner.IMDBID == nil && loser.IMDBID != nil {
		winner.IMDBID = loser.IMDBID
	}
	if winner.LastWatchedAt == nil || (loser.LastWatchedAt != nil && loser.LastWatchedAt.After(*winner.LastWatchedAt)) {
		winner.LastWatchedAt = loser.LastWatchedAt
	}

	// Re-point references BEFORE deleting the loser row so the watchlist
	// deletion trigger does not mark the work as suppressed.
	if _, err := tx.ExecContext(ctx, `UPDATE watchlist_works SET library_entry_id = ? WHERE user_id = ? AND library_entry_id = ?`, winner.ID, userID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_manual_corrections SET library_entry_id = ? WHERE library_entry_id = ?`, winner.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_rating_changes SET library_entry_id = ? WHERE library_entry_id = ?`, winner.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rating_groups SET selected_library_id = ? WHERE user_id = ? AND selected_library_id = ?`, winner.ID, userID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rating_explicit_edits SET library_id = ? WHERE user_id = ? AND library_id = ?`, winner.ID, userID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rating_group_members(group_id, library_id, weight, explicit)
		SELECT group_id, ?, weight, explicit FROM rating_group_members WHERE library_id = ?
		ON CONFLICT(group_id, library_id) DO UPDATE SET
			explicit = MAX(explicit, excluded.explicit),
			weight = CASE WHEN excluded.explicit THEN excluded.weight ELSE weight END`, winner.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rating_group_members WHERE library_id = ?`, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO library_rating_sources(library_entry_id, source, updated_at)
		SELECT ?, source, updated_at FROM library_rating_sources WHERE library_entry_id = ?`, winner.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_rating_sources WHERE library_entry_id = ?`, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE library_entries SET
		media_type = ?, title = ?, original_title = ?, year = ?,
		poster_url = ?, poster_local_path = ?, total_episodes = ?, total_volumes = ?,
		progress = ?, status = ?, tvdb_id = ?, tmdb_id = ?, imdb_id = ?,
		anilist_id = ?, mal_id = ?, last_watched_at = ?, score = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND user_id = ?`,
		winner.MediaType, winner.Title, winner.OriginalTitle, winner.Year,
		winner.PosterURL, winner.PosterLocalPath, winner.TotalEpisodes, winner.TotalVolumes,
		winner.Progress, winner.Status, winner.TVDBID, winner.TMDBID, winner.IMDBID,
		winner.AniListID, winner.MALID, winner.LastWatchedAt, nullableScore(winner.Score),
		winner.ID, userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM library_entries WHERE id = ? AND user_id = ?`, loser.ID, userID)
	return err
}
