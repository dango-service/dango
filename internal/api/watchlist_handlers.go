package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/google/uuid"
)

type watchlistSyncResult struct {
	Checked int  `json:"items_checked"`
	Queued  int  `json:"tasks_queued"`
	Skipped int  `json:"items_skipped"`
	Created int  `json:"local_created"`
	Reviews int  `json:"reviews_created"`
	HasMore bool `json:"has_more"`
}

type scanWatchlistKey string

// A Plex poll also reads recent history through the full-scan handler. Keep
// the source marked on the request so that nested pass shares this refresh.
func (s *Server) refreshScanWatchlist(r *http.Request, source string) *http.Request {
	mod, ok := s.ProviderRegistry().GetLibrary(source)
	if !ok || !mod.Describe().Capabilities.SupportsWatchlist {
		return r
	}
	key := scanWatchlistKey(source)
	if done, _ := r.Context().Value(key).(bool); done {
		return r
	}
	r = r.WithContext(context.WithValue(r.Context(), key, true))
	user := UserFromContext(r.Context())
	if user == nil || !user.Enabled {
		return r
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	result, err := s.syncRegisteredWatchlists(ctx, user, source, "")
	if err != nil {
		s.Log("WARN", "SCAN", fmt.Sprintf("%s watchlist refresh failed for user %s: %v", source, user.ID, err))
	}
	if result.Created > 0 || result.Queued > 0 || result.Reviews > 0 {
		level := "INFO"
		if ScanTriggerFromContext(r.Context()) == TriggerScheduled {
			level = "DEBUG"
		}
		s.Log(level, "SCAN", fmt.Sprintf("%s watchlist refresh checked %d items, created %d local entries and %d reviews, queued %d tracker updates for user %s", source, result.Checked, result.Created, result.Reviews, result.Queued, user.ID))
	}
	return r
}

// Read the caller's connected watchlists; accept no manually supplied titles,
// credentials, catalog IDs, or account selection in the request body.
func (s *Server) handleWatchlistSync(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4096))
	}
	user := UserFromContext(r.Context())
	if user == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	var result watchlistSyncResult
	var err error
	if connectionID := r.URL.Query().Get("connection_id"); connectionID != "" {
		conn, readErr := s.db.GetConnectionByID(r.Context(), connectionID, user.ID)
		if readErr != nil {
			writeError(w, 500, readErr.Error())
			return
		}
		if conn == nil || !conn.IsActive {
			writeError(w, 404, "Connection not found")
			return
		}
		mod, ok := s.ProviderRegistry().GetLibrary(conn.ServerType)
		if !ok || !mod.Describe().Capabilities.SupportsWatchlist {
			writeError(w, 400, "Source has no watchlist reader")
			return
		}
		result, err = s.syncRegisteredWatchlists(r.Context(), user, conn.ServerType, conn.ID)
	} else {
		result, err = s.syncWatchlists(r.Context(), user)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) syncPlexWatchlist(ctx context.Context, user *model.User) (watchlistSyncResult, error) {
	return s.syncRegisteredWatchlists(ctx, user, "plex", "")
}

// syncWatchlistReader consumes only the public source contract. It intentionally
// preserves the existing anime planning policy; new local-only and media-type
// policies belong to the next functional phase, not this reader migration.
func (s *Server) syncWatchlistReader(ctx context.Context, user *model.User, reader contracts.WatchlistReader, source string) (watchlistSyncResult, error) {
	result := watchlistSyncResult{}
	if user == nil || !user.Enabled {
		return result, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rules, err := s.db.GetSyncRules(ctx, user.ID)
	if err != nil {
		return result, err
	}
	seenItems, seenCursors := map[string]bool{}, map[string]bool{"": true}
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		page, err := reader.ReadWatchlist(ctx, contracts.WatchlistRequest{Cursor: cursor, Limit: 100})
		if err != nil {
			return result, err
		}
		if page.IncompleteCoverage || len(page.Warnings) > 0 {
			return result, fmt.Errorf("Watchlist source reported incomplete coverage")
		}
		result.Checked += page.SkippedEntries
		result.Skipped += page.SkippedEntries
		newItems := 0
		for _, item := range page.Entries {
			key := item.SourceEntryID
			if key == "" {
				key = item.SourceItemID
			}
			if key == "" || seenItems[key] {
				continue
			}
			seenItems[key] = true
			newItems++
			result.Checked++
			if item.State == contracts.WatchlistNeedsReview || item.State == contracts.WatchlistRemoved || item.Title == "" || (item.MediaType != contracts.MediaTypeShow && item.MediaType != contracts.MediaTypeMovie && item.MediaType != contracts.MediaTypeAnime) || syncExclusionReason(rules, item.Collections, item.Tags, item.Genres) != "" || item.HasPlayback {
				result.Skipped++
				continue
			}
			ids, err := s.watchlistEntryAnimeIDs(item)
			if err != nil || (ids.AniList == 0 && ids.MAL == 0) {
				result.Skipped++
				continue
			}
			queued, err := s.enqueuePlannedAnime(ctx, user.ID, item, ids, source, nil)
			if err != nil {
				return result, err
			}
			result.Queued += queued
			if queued == 0 {
				result.Skipped++
			}
		}
		if !page.HasMore {
			return result, nil
		}
		if page.NextCursor == "" || seenCursors[page.NextCursor] {
			return result, fmt.Errorf("Watchlist source repeated a cursor")
		}
		if newItems == 0 && len(page.Entries) > 0 {
			return result, fmt.Errorf("Watchlist source repeated a page")
		}
		cursor = page.NextCursor
		seenCursors[cursor] = true
	}
}

type watchlistAnimeIDs struct {
	AniList, MAL, Simkl, Trakt int
}

// The first mapped episode selects the initial anime entry for a whole Plex
// series. This identifies a planned title and never marks an episode watched.
// Titles or Animation genres alone do not establish anime catalog identity.
func (s *Server) watchlistEntryAnimeIDs(item contracts.WatchlistEntry) (watchlistAnimeIDs, error) {
	ids := watchlistAnimeIDs{}
	merge := func(destination *int, raw string) error {
		if raw == "" {
			return nil
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id <= 0 || (*destination > 0 && *destination != id) {
			return errors.New("Watchlist has conflicting anime identifiers")
		}
		*destination = id
		return nil
	}
	external := make(map[string]string)
	for _, identifier := range item.ProviderIDs {
		provider := strings.ToLower(strings.TrimSpace(identifier.Provider))
		var target *int
		switch provider {
		case "tvdb", "tmdb", "anidb", "imdb":
			if previous := external[provider]; previous != "" && previous != identifier.ID {
				return ids, errors.New("Watchlist has conflicting external identifiers")
			}
			external[provider] = identifier.ID
		case "anilist":
			target = &ids.AniList
		case "mal", "myanimelist":
			target = &ids.MAL
		case "simkl":
			target = &ids.Simkl
		case "trakt":
			target = &ids.Trakt
		}
		if target != nil {
			if err := merge(target, identifier.ID); err != nil {
				return ids, err
			}
		}
	}
	if s.mappingsSvc == nil || !s.mappingsSvc.IsLoaded() {
		return ids, nil
	}
	var entries []*mappings.Entry
	if ids.AniList > 0 {
		entries = append(entries, s.mappingsSvc.FindByAniListForType(ids.AniList, "anime"))
	} else if ids.MAL > 0 {
		entries = append(entries, s.mappingsSvc.FindByMALForType(ids.MAL, "anime"))
	} else {
		for _, source := range []struct{ provider, id string }{{"tvdb", external["tvdb"]}, {"tmdb", external["tmdb"]}, {"anidb", external["anidb"]}, {"imdb", external["imdb"]}} {
			if source.id == "" {
				continue
			}
			// Movie and TV TMDB IDs share a numeric namespace. For movies use
			// globally unique IMDb or anime IDs, never a possibly unrelated show.
			if item.MediaType == contracts.MediaTypeMovie && (source.provider == "tvdb" || source.provider == "tmdb") {
				continue
			}
			entry, _, season, _, review := s.mappingsSvc.ResolveEpisodeMappingByProvider(source.provider, source.id, "", 1, 1)
			if source.provider == "imdb" && item.MediaType == contracts.MediaTypeShow && entry != nil && entry.Season > 1 {
				continue
			}
			if entry != nil && !review && season > 0 {
				entries = append(entries, entry)
			}
		}
	}
	for _, entry := range entries {
		if entry == nil || model.IsReadingMediaType(entry.Type) {
			continue
		}
		for _, target := range []struct {
			tracker string
			id      *int
		}{{"anilist", &ids.AniList}, {"mal", &ids.MAL}, {"simkl", &ids.Simkl}, {"trakt", &ids.Trakt}} {
			if id, _, ok := entry.FindTarget(target.tracker, 1); ok {
				if err := merge(target.id, id); err != nil {
					return ids, err
				}
			}
		}
	}
	return ids, nil
}

// Planning imports only create missing entries. A favorite cannot express an
// intention to resume, pause, drop, reset or otherwise change an existing list.
func (s *Server) enqueuePlannedAnime(ctx context.Context, userID string, item contracts.WatchlistEntry, ids watchlistAnimeIDs, source string, routed []string) (int, error) {
	var existingID, status string
	var progress int
	err := s.db.SQLDB().QueryRowContext(ctx, `SELECT id, status, progress FROM library_entries
		WHERE user_id = ? AND media_type = 'anime' AND ((? > 0 AND anilist_id = ?) OR (? > 0 AND mal_id = ?) OR LOWER(title) = LOWER(?))
		ORDER BY progress DESC LIMIT 1`, userID, ids.AniList, ids.AniList, ids.MAL, ids.MAL, item.Title).Scan(&existingID, &status, &progress)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if progress > 0 || (existingID != "" && status != "PLANNING") {
		return 0, nil
	}
	trackers, err := s.db.GetTrackersByUserID(ctx, userID)
	if err != nil {
		return 0, err
	}
	enabled, _ := s.enabledTrackerNames(trackers, "anime")
	if routed != nil {
		enabled = routed
	}
	sourceID := fmt.Sprintf("anilist:%d", ids.AniList)
	if ids.AniList == 0 {
		sourceID = fmt.Sprintf("mal:%d", ids.MAL)
	}
	reg := s.ProviderRegistry()
	queued := 0
	for _, tracker := range enabled {
		canonical := strings.ToLower(strings.TrimSpace(tracker))
		if reg != nil {
			if mod, ok := reg.GetTracker(tracker); ok {
				desc := mod.Describe()
				canonical = desc.ID
				if !desc.Capabilities.SupportsWatchlist || !desc.Capabilities.SupportsMediaType(contracts.MediaTypeAnime) {
					continue
				}
			}
		}
		prefix, target, custom := trackerIDPrefix(canonical), 0, false
		switch canonical {
		case "anilist":
			target = ids.AniList
		case "myanimelist", "mal":
			target = ids.MAL
		case "simkl":
			target = ids.Simkl
		case "trakt":
			target = ids.Trakt
		default:
			if reg == nil {
				continue
			}
			if _, ok := reg.GetTracker(tracker); !ok {
				continue
			}
			custom = true
		}
		if !custom && canonical != "simkl" && target == 0 {
			continue
		}
		targetID := "unmapped"
		if custom {
			targetID = sourceID
		} else if target > 0 {
			targetID = fmt.Sprintf("%s:%d", prefix, target)
		}
		key := source + ":" + userID + ":" + sourceID
		var seen int
		err := s.db.SQLDB().QueryRowContext(ctx, `SELECT 1 FROM sync_outbox WHERE user_id = ? AND tracker = ? AND idempotency_key = ?
			UNION ALL SELECT 1 FROM sync_timeline WHERE user_id = ? AND tracker = ? AND idempotency_key = ?
			UNION ALL SELECT 1 FROM sync_undo_suppressions WHERE user_id = ? AND tracker = ? AND idempotency_key = ? LIMIT 1`,
			userID, tracker, key, userID, tracker, key, userID, tracker, key).Scan(&seen)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return queued, err
		}
		task := &model.OutboxItem{IdempotencyKey: key, UserID: userID, Tracker: tracker, MediaType: "plan_anime", MediaItemID: sourceID,
			TargetMediaID: targetID, SeriesTitle: item.Title, Year: item.Year, SeasonNumber: 1, EpisodeNumber: 0}
		if err := s.outboxRepo.Enqueue(ctx, task); err != nil {
			return queued, err
		}
		queued++
	}
	if queued > 0 && existingID == "" {
		// Do not use UpsertLibraryEntry: a concurrently watched title or a
		// matching title with a different ID must never have its state replaced.
		_, err := s.db.SQLDB().ExecContext(ctx, `INSERT INTO library_entries
			(id, user_id, media_type, title, status, progress, anilist_id, mal_id, year)
			SELECT ?, ?, 'anime', ?, 'PLANNING', 0, NULLIF(?, 0), NULLIF(?, 0), NULLIF(?, 0)
			WHERE NOT EXISTS (SELECT 1 FROM library_entries WHERE user_id = ? AND media_type = 'anime'
			AND ((? > 0 AND anilist_id = ?) OR (? > 0 AND mal_id = ?) OR LOWER(title) = LOWER(?)))`,
			uuid.NewString(), userID, item.Title, ids.AniList, ids.MAL, item.Year,
			userID, ids.AniList, ids.AniList, ids.MAL, ids.MAL, item.Title)
		if err != nil {
			return queued, err
		}
	}
	return queued, nil
}

func (s *Server) syncWatchlists(ctx context.Context, user *model.User) (watchlistSyncResult, error) {
	return s.syncRegisteredWatchlists(ctx, user, "", "")
}

func watchlistSourceLabel(key string) string {
	if strings.HasPrefix(key, "silo-watchlist:") {
		return "Silo Watchlist"
	}
	if strings.HasPrefix(key, "plex-watchlist:") {
		return "Plex Watchlist"
	}
	if strings.HasPrefix(key, "jellyfin-watchlist:") {
		return "Jellyfin Favorites"
	}
	return "Dango Watchlist" // Existing events created by the former manual UI.
}
