package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-jellyfin"
	"github.com/dango-service/go-plex"
	"github.com/google/uuid"
)

type serverRatingContextKey string

// A poll's nested history pass shares the same ratings refresh. Keep the
// timeout on a child context so an unavailable source cannot cancel playback.
func (s *Server) refreshScanServerRatings(r *http.Request, source string) *http.Request {
	if source != "plex" && source != "jellyfin" {
		return r
	}
	key := serverRatingContextKey(source)
	if done, _ := r.Context().Value(key).(bool); done {
		return r
	}
	r = r.WithContext(context.WithValue(r.Context(), key, true))
	u := UserFromContext(r.Context())
	if u == nil || !u.Enabled {
		return r
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil || rules == nil || !rules.UserRating {
		return r
	}
	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		s.Log("WARN", fmt.Sprintf("%s ratings refresh could not load trackers: %v", source, err))
		return r
	}
	if enabled, _ := s.enabledTrackerNames(trackers); len(enabled) == 0 {
		return r
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	connections, err := s.db.GetConnectionsByUserID(ctx, u.ID)
	if err != nil {
		s.Log("WARN", fmt.Sprintf("%s ratings refresh: %v", source, err))
		return r
	}
	for _, conn := range connections {
		if !conn.IsActive || conn.ServerType != source {
			continue
		}
		if source == "plex" {
			err = s.pullPlexRatings(ctx, u, &conn, rules)
		} else if source == "jellyfin" {
			err = s.pullJellyfinRatings(ctx, &conn, rules)
		}
		if err != nil {
			s.Log("WARN", fmt.Sprintf("%s ratings refresh for user %s: %v", source, u.ID, err))
		}
	}
	return r
}

func (s *Server) pullPlexRatings(ctx context.Context, user *model.User, conn *model.MediaConnection, rules *model.SyncRules) error {
	token, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil || token == "" {
		return errors.New("could not read Plex rating credentials")
	}
	profile := configuredPlexUsername(conn, user)
	if profile == "" {
		return errors.New("select a Plex profile before importing ratings")
	}
	identity := s.boundPlexIdentity(ctx, token, conn, profile)
	if matches, _ := s.plexTokenMatchesProfile(ctx, token, identity); !matches {
		return errors.New("Plex rating token does not belong to the selected profile")
	}
	c := plex.NewClient(conn.ServerURL, token, plex.WithHTTPClient(s.httpClient), plex.WithClientIdentifier("dango-sync-daemon"))
	sections, _, err := c.Library.GetSections(ctx)
	if err != nil {
		return err
	}
	for _, section := range sections {
		if section.Type != "show" && section.Type != "movie" {
			continue
		}
		allowed, err := plexLibraryAllowed(conn.AllowedLibs, section.Key, section.Title)
		if err != nil {
			return err
		}
		if !allowed {
			continue
		}
		items, _, err := c.Library.GetSectionItems(ctx, section.Key)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.UserRating == nil || *item.UserRating <= 0 {
				continue
			}
			item.LibrarySectionID, item.LibrarySectionTitle = plex.FlexibleID(section.Key), section.Title
			if _, err := s.syncPlexRating(ctx, conn, item, *item.UserRating, false, rules); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) pullJellyfinRatings(ctx context.Context, conn *model.MediaConnection, rules *model.SyncRules) error {
	key, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil || key == "" || conn.RemoteUserID == "" || conn.RemoteUsername == "" {
		return errors.New("Jellyfin ratings require the selected profile and credentials")
	}
	c := jellyfin.NewClient(conn.ServerURL, key, jellyfin.WithHTTPClient(s.httpClient))
	seen := make(map[string]bool)
	for start := 0; ; {
		page, _, err := c.Library.GetItems(ctx, conn.RemoteUserID,
			jellyfin.WithRecursive(true), jellyfin.WithIncludeItemTypes("Series", "Movie"),
			jellyfin.WithStartIndex(start), jellyfin.WithLimit(100))
		if err != nil {
			return err
		}
		if page == nil || len(page.Items) == 0 {
			if page != nil && page.TotalRecordCount > start {
				return errors.New("Jellyfin returned an incomplete ratings page")
			}
			return nil
		}
		for _, item := range page.Items {
			if item.ID == "" || seen[item.ID] {
				return errors.New("Jellyfin repeated a ratings page")
			}
			seen[item.ID] = true
			// Rating is the user's numeric 0â€“10 score. Likes and
			// CommunityRating are never converted into personal scores.
			if item.UserData == nil || item.UserData.Rating <= 0 {
				continue
			}
			if _, err := s.syncJellyfinRating(ctx, conn, &item, rules); err != nil {
				return err
			}
		}
		start += len(page.Items)
		if (page.TotalRecordCount > 0 && start >= page.TotalRecordCount) || (page.TotalRecordCount == 0 && len(page.Items) < 100) {
			return nil
		}
	}
}

func (s *Server) syncPlexRating(ctx context.Context, conn *model.MediaConnection, item plex.MetadataItem, score float64, explicit bool, rules *model.SyncRules) ([]string, error) {
	if rules == nil || !rules.UserRating {
		return nil, nil
	}
	if item.Type != "show" && item.Type != "movie" {
		return nil, nil // An episode's score is not the score of its parent series.
	}
	allowed, err := plexLibraryAllowed(conn.AllowedLibs, item.LibrarySectionID.String(), item.LibrarySectionTitle)
	if err != nil || !allowed {
		return nil, err
	}
	if syncExclusionReason(rules, item.CollectionNames(), item.TagNames(), item.GenreNames()) != "" {
		return nil, nil
	}
	entry, err := s.serverRatingEntry(ctx, conn.UserID, item)
	if err != nil || entry == nil {
		return nil, err
	}
	trackers, err := s.db.GetTrackersByUserID(ctx, conn.UserID)
	if err != nil {
		return nil, err
	}
	enabled, _ := s.enabledTrackerNames(trackers, entry.MediaType)
	routed := s.FilterTrackersForConnection(ctx, conn, item.LibrarySectionTitle, item.LibrarySectionID.String(), entry.MediaType == "anime", enabled)
	return s.syncServerRating(ctx, conn, item.RatingKey.String(), entry, score, explicit, rules, routed)
}

func (s *Server) syncJellyfinRating(ctx context.Context, conn *model.MediaConnection, item *jellyfin.BaseItemDto, rules *model.SyncRules) ([]string, error) {
	if rules == nil || !rules.UserRating || item == nil || item.UserData == nil || item.UserData.Rating <= 0 ||
		(!strings.EqualFold(item.Type, "Series") && !strings.EqualFold(item.Type, "Movie")) {
		return nil, nil
	}
	key, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil || key == "" || conn.RemoteUserID == "" {
		return nil, errors.New("Jellyfin ratings require the selected profile and credentials")
	}
	c := jellyfin.NewClient(conn.ServerURL, key, jellyfin.WithHTTPClient(s.httpClient))
	ancestors, _, err := c.Library.GetAncestors(ctx, item.ID, conn.RemoteUserID)
	if err != nil {
		return nil, err
	}
	meta := favoriteMetadata(*item)
	meta.RatingKey = plex.FlexibleID(item.ID)
	for _, ancestor := range ancestors {
		if strings.EqualFold(ancestor.Type, "CollectionFolder") {
			meta.LibrarySectionID, meta.LibrarySectionTitle = plex.FlexibleID(ancestor.ID), ancestor.Name
			break
		}
	}
	if meta.LibrarySectionID == "" {
		return nil, errors.New("could not identify the rated Jellyfin item's library")
	}
	for _, tag := range item.Tags {
		meta.Tag = append(meta.Tag, plex.TagItem{Tag: tag})
		meta.Collection = append(meta.Collection, plex.TagItem{Tag: tag})
	}
	for _, genre := range item.Genres {
		meta.Genre = append(meta.Genre, plex.TagItem{Tag: genre})
	}
	return s.syncPlexRating(ctx, conn, meta, item.UserData.Rating, false, rules)
}

// serverRatingEntry resolves only catalog/provider IDs. A personal score must
// never be attached to a same-title result from fuzzy matching.
func (s *Server) serverRatingEntry(ctx context.Context, userID string, item plex.MetadataItem) (*model.LibraryEntry, error) {
	entry := &model.LibraryEntry{UserID: userID, Title: item.Title, MediaType: "show"}
	if item.Type == "movie" {
		entry.MediaType = "movie"
	}
	if item.Year > 0 {
		entry.Year = &item.Year
	}
	if value := item.TVDB(); value != "" {
		entry.TVDBID = &value
	}
	if value := item.TMDB(); value != "" {
		entry.TMDBID = &value
	}
	if value := item.IMDb(); value != "" {
		entry.IMDBID = &value
	}
	ids, err := s.watchlistAnimeIDs(item)
	if err != nil {
		return nil, err
	}
	if ids.AniList > 0 || ids.MAL > 0 {
		entry.MediaType = "anime"
		if ids.AniList > 0 {
			entry.AniListID = &ids.AniList
		}
		if ids.MAL > 0 {
			entry.MALID = &ids.MAL
		}
	} else if plexLibraryIsAnime(item.LibrarySectionTitle, item.GenreNames()) {
		return nil, nil // Anime needs an exact seasonal catalog identity.
	}
	var localID string
	err = s.db.SQLDB().QueryRowContext(ctx, `SELECT id FROM library_entries WHERE user_id = ? AND media_type = ? AND (
		(? = 'anime' AND ((? IS NOT NULL AND anilist_id = ?) OR (? IS NOT NULL AND mal_id = ?))) OR
		(? != 'anime' AND ((? IS NOT NULL AND tvdb_id = ?) OR (? IS NOT NULL AND tmdb_id = ?) OR (? IS NOT NULL AND imdb_id = ?))))
		ORDER BY progress DESC LIMIT 1`, userID, entry.MediaType,
		entry.MediaType, entry.AniListID, entry.AniListID, entry.MALID, entry.MALID, entry.MediaType, entry.TVDBID, entry.TVDBID,
		entry.TMDBID, entry.TMDBID, entry.IMDBID, entry.IMDBID).Scan(&localID)
	if errors.Is(err, sql.ErrNoRows) {
		return entry, nil
	}
	if err != nil {
		return nil, err
	}
	return s.db.GetLibraryEntryByID(ctx, userID, localID)
}

func (s *Server) syncServerRating(ctx context.Context, conn *model.MediaConnection, itemID string, entry *model.LibraryEntry, score float64, explicit bool, rules *model.SyncRules, routed []string) ([]string, error) {
	if conn == nil || rules == nil || !rules.UserRating || entry == nil || itemID == "" || len(routed) == 0 ||
		math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 10 || (!explicit && score == 0) {
		return nil, nil
	}
	rounded := math.Round(score*10) / 10
	if score > 0 && rounded == 0 {
		rounded = 0.1
	}
	score = rounded
	s.ratingsMu.Lock()
	defer s.ratingsMu.Unlock()
	hash := sha256.Sum256([]byte(conn.UserID + ":" + conn.ServerType + ":" + conn.ID + ":" + itemID))
	baselineKey := "source_rating_" + hex.EncodeToString(hash[:])
	encoded := strconv.FormatFloat(score, 'f', -1, 64)
	if entry.ID != "" {
		current, err := s.db.GetLibraryEntryByID(ctx, conn.UserID, entry.ID)
		if err != nil {
			return nil, err
		}
		if current == nil {
			return nil, errors.New("rated library item no longer exists")
		}
		if !sameServerRatingScore(entry.Score, current.Score) {
			// Metadata was resolved before a newer local edit acquired this
			// lock. Record what the source said without replacing that edit.
			return nil, s.db.SetSetting(ctx, baselineKey, encoded)
		}
		entry = current
		owner, err := s.db.LibraryRatingSource(ctx, conn.UserID, entry.ID)
		if err != nil {
			return nil, err
		}
		if owner == "dango" {
			return nil, s.db.SetSetting(ctx, baselineKey, encoded)
		}
	}
	previous, err := s.db.GetSetting(ctx, baselineKey)
	if err != nil {
		return nil, err
	}
	if previous != "" {
		old, err := strconv.ParseFloat(previous, 64)
		if err != nil {
			return nil, errors.New("could not read the saved server rating baseline")
		}
		if old == score && !explicit {
			// The first source import can precede playback creating the local
			// row. Attach that known score when the row becomes available, so
			// later trackers also receive it without changing the source rating.
			if entry.ID != "" && entry.Score == nil && (!rules.RatingRequiresCompleted || entry.Status == "COMPLETED") {
				owner, err := s.db.LibraryRatingSource(ctx, conn.UserID, entry.ID)
				if err != nil {
					return nil, err
				}
				if owner == "" {
					prefix := conn.ServerType + "-rating:" + conn.ID + ":" + itemID + ":"
					if _, err := s.db.AdoptSourceRating(ctx, conn.UserID, entry, prefix, score, conn.ServerType); err != nil {
						return nil, err
					}
				}
			}
			return nil, nil
		}
	} else if !explicit && entry.Score != nil {
		// First observation establishes a baseline without replacing a score
		// the user already set in Dango or another connected source.
		return nil, s.db.SetSetting(ctx, baselineKey, encoded)
	}
	// A completed-only source must remain eligible for a later pull after
	// playback reconciliation finishes. Do not consume its baseline early.
	if rules.RatingRequiresCompleted && (entry.ID == "" || entry.Status != "COMPLETED") {
		return nil, nil
	}
	source := conn.ServerType + "-rating:" + conn.ID + ":" + itemID + ":" + uuid.NewString()
	if explicit {
		ctx = context.WithValue(ctx, explicitSourceRatingKey{}, true)
	}
	queued, err := s.enqueueLibraryRating(ctx, conn.UserID, entry, score, source, rules.RatingRequiresCompleted, routed)
	if err != nil {
		return nil, err
	}
	if len(queued) == 0 {
		return queued, nil
	}
	if entry.ID != "" {
		if err := s.db.UpdateLibraryEntryScore(ctx, conn.UserID, entry.ID, score, conn.ServerType); err != nil {
			return queued, err
		}
	}
	return queued, s.db.SetSetting(ctx, baselineKey, encoded)
}

func sameServerRatingScore(left, right *float64) bool {
	l, r := 0.0, 0.0
	if left != nil {
		l = *left
	}
	if right != nil {
		r = *right
	}
	return l == r
}

func (s *Server) handlePlexRatingEvent(w http.ResponseWriter, r *http.Request, conn *model.MediaConnection, payload *plex.WebhookPayload) {
	rules, err := s.db.GetSyncRules(r.Context(), conn.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load rating preferences")
		return
	}
	if rules == nil || !rules.UserRating {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Rating synchronization is disabled"})
		return
	}
	score := payload.Rating
	if score == nil {
		score = payload.Metadata.UserRating
	}
	if score == nil || math.IsNaN(*score) || math.IsInf(*score, 0) || *score < 0 || *score > 10 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Plex did not provide a valid personal rating"})
		return
	}
	queued, err := s.syncPlexRating(r.Context(), conn, payload.Metadata, *score, true, rules)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not synchronize Plex rating: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "rating", "queued_tasks": len(queued), "trackers": queued})
}

// pushDangoRatingsToTrackers sends the Dango-local score for every library
// entry that has one to all currently active trackers. It is called only during
// a Full Scan (never a Poll Scan). Trackers are write-only destinations; their
// existing scores are never read back.
func (s *Server) pushDangoRatingsToTrackers(ctx context.Context, userID string) error {
	trackers, err := s.db.GetTrackersByUserID(ctx, userID)
	if err != nil {
		return fmt.Errorf("full scan ratings: load trackers: %w", err)
	}
	enabled, _ := s.enabledTrackerNames(trackers)
	if len(enabled) == 0 {
		return nil
	}
	const pageSize = 500
	var firstErr error
	for offset := 0; ; {
		entries, total, err := s.db.GetLibraryEntries(ctx, database.LibraryFilter{
			UserID: userID, Limit: pageSize, Offset: offset,
		})
		if err != nil {
			return fmt.Errorf("full scan ratings: list library: %w", err)
		}
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			if err := s.pushEntryRatingToMissingTrackers(ctx, userID, entry); err != nil {
				s.Log("WARN", fmt.Sprintf("full scan ratings: enqueue %q: %v", entry.Title, err))
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		offset += len(entries)
		if offset >= total || len(entries) == 0 {
			break
		}
	}
	return firstErr
}

// pushEntryRatingToMissingTrackers checks whether the library entry has a score
// and ensures that any active tracker that has not yet received this score
// is sent a rating task. This ensures that when a new tracker is added and an
// episode is synced (via webhook, poll scan, or scrobble), the series rating is
// also propagated to the new tracker.
func (s *Server) pushEntryRatingToMissingTrackers(ctx context.Context, userID string, entry *model.LibraryEntry) error {
	if entry == nil || userID == "" || entry.ID == "" {
		return nil
	}
	if collector, _ := ctx.Value(scanHistoryBatchKey{}).(*scanHistoryCollector); collector != nil && !collector.flushed {
		collector.ratings[[2]string{userID, entry.ID}] = true
		return nil
	}
	s.ratingsMu.Lock()
	defer s.ratingsMu.Unlock()
	entry, err := s.db.GetLibraryEntryByID(ctx, userID, entry.ID)
	if err != nil || entry == nil {
		return err
	}
	owner, err := s.db.LibraryRatingSource(ctx, userID, entry.ID)
	if err != nil {
		return err
	}
	if entry.Score == nil && owner == "" {
		return nil
	}
	rules, err := s.db.GetSyncRules(ctx, userID)
	if err != nil {
		return err
	}
	if owner != "dango" && (rules == nil || !rules.UserRating || rules.RatingRequiresCompleted && entry.Status != "COMPLETED") {
		return nil
	}
	score := 0.0
	if entry.Score != nil {
		score = *entry.Score
	}
	trackers, err := s.db.GetTrackersByUserID(ctx, userID)
	if err != nil {
		return err
	}
	enabled, _ := s.enabledTrackerNames(trackers)
	if len(enabled) == 0 {
		return nil
	}
	neededTrackers := make([]string, 0, len(enabled))
	for _, tracker := range enabled {
		if tracker == "trakt" && entry.MediaType == "anime" && owner != "dango" {
			// Server-authored anime scores reach Trakt through their explicit
			// library route. This generic backfill has no library scope and
			// must not add a destination the original import did not authorize.
			continue
		}
		has, err := s.db.HasLibraryRating(ctx, userID, entry.ID, tracker, score)
		if err != nil {
			s.Log("WARN", fmt.Sprintf("playback rating: check tracker %s for %q: %v", tracker, entry.Title, err))
			continue
		}
		if !has {
			neededTrackers = append(neededTrackers, tracker)
		}
	}
	if len(neededTrackers) == 0 {
		return nil
	}
	source := "dango-playback-rating:" + entry.ID + ":" + userID
	_, err = s.enqueueLibraryRating(ctx, userID, entry, score, source, false, neededTrackers)
	return err
}

func (s *Server) handleJellyfinSeriesRating(w http.ResponseWriter, r *http.Request, conn *model.MediaConnection, itemID string) {
	rules, err := s.db.GetSyncRules(r.Context(), conn.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load rating preferences")
		return
	}
	if rules == nil || !rules.UserRating {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Rating synchronization is disabled"})
		return
	}
	key, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not read Jellyfin credentials")
		return
	}
	c := jellyfin.NewClient(conn.ServerURL, key, jellyfin.WithHTTPClient(s.httpClient))
	item, _, err := c.Library.GetItem(r.Context(), conn.RemoteUserID, itemID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not read Jellyfin personal rating")
		return
	}
	queued, err := s.syncJellyfinRating(r.Context(), conn, item, rules)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not synchronize Jellyfin rating: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "rating", "queued_tasks": len(queued), "trackers": queued})
}
