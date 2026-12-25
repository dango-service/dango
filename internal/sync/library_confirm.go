package sync

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

func (m *MultiDispatcher) syncConfirmedLibraryEntry(ctx context.Context, item *model.OutboxItem, result contracts.SyncResult) {
	if m == nil || m.db == nil || item == nil || item.UserID == "" || strings.TrimSpace(item.SeriesTitle) == "" {
		return
	}
	if strings.HasPrefix(item.MediaType, "rate_") || strings.HasPrefix(item.MediaType, "plan_") || strings.HasPrefix(item.MediaType, "edit_") {
		return
	}

	mediaType := strings.TrimSpace(item.MediaType)
	if mediaType == "" {
		return
	}

	progress := item.EpisodeNumber
	status := ""
	plan, _ := m.db.GetPlaybackPlan(ctx, item.ID)
	if plan != nil {
		if plan.Progress > 0 {
			progress = plan.Progress
		}
		if st := normalizeConfirmedLibraryStatus(plan.Status); st != "" {
			status = st
		}
	}
	if result.RemoteState != nil {
		if result.RemoteState.Progress > progress && (plan == nil || plan.Progress == 0) {
			progress = result.RemoteState.Progress
		}
		if status == "" {
			status = normalizeConfirmedLibraryStatus(result.RemoteState.Status)
		}
	}
	if status == "" {
		if strings.EqualFold(mediaType, "movie") {
			status = "COMPLETED"
		} else if progress > 0 {
			status = "CURRENT"
		}
	}

	now := time.Now().UTC()
	lastWatched := &now
	if obs, err := m.db.GetPlaybackObservation(ctx, item.ID); err == nil && obs != nil && obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
		t := obs.WatchedAt.UTC()
		lastWatched = &t
	} else if !item.CreatedAt.IsZero() {
		t := item.CreatedAt.UTC()
		lastWatched = &t
	}

	entry := &model.LibraryEntry{
		UserID:            item.UserID,
		MediaType:         mediaType,
		Title:             item.SeriesTitle,
		SourceVideoFormat: item.VideoFormat,
		Progress:          progress,
		Status:            status,
		LastWatchedAt:     lastWatched,
	}
	if item.Year > 0 {
		y := item.Year
		entry.Year = &y
	}

	assignIDToken := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "unmapped" {
			return
		}
		if ani, mal, ok := model.ReadingPair(raw); ok {
			if ani > 0 && entry.AniListID == nil {
				entry.AniListID = &ani
			}
			if mal > 0 && entry.MALID == nil {
				entry.MALID = &mal
			}
			return
		}
		parts := strings.SplitN(raw, ":", 2)
		if len(parts) != 2 {
			return
		}
		ns, val := strings.ToLower(strings.TrimSpace(parts[0])), strings.TrimSpace(parts[1])
		if val == "" || val == "0" {
			return
		}
		switch ns {
		case "tvdb":
			if entry.TVDBID == nil {
				entry.TVDBID = &val
			}
		case "tmdb":
			if entry.TMDBID == nil {
				entry.TMDBID = &val
			}
		case "imdb":
			if entry.IMDBID == nil {
				entry.IMDBID = &val
			}
		case "anilist":
			if id, err := strconv.Atoi(val); err == nil && id > 0 && entry.AniListID == nil {
				entry.AniListID = &id
			}
		case "mal", "myanimelist":
			if id, err := strconv.Atoi(val); err == nil && id > 0 && entry.MALID == nil {
				entry.MALID = &id
			}
		}
	}

	assignIDToken(item.MediaItemID)
	assignIDToken(item.TargetMediaID)
	assignIDToken(result.RemoteID)

	// Unify entries confirmed by the exact same request (user + idempotency key +
	// compatible media family + season + episode) so separate trackers update the
	// same sheet instead of creating split cards. Never pull parent IDs across
	// seasons or merge conflicting catalog IDs.
	isReading := model.IsReadingMediaType(mediaType)
	peerConfirmed := false
	if (isReading || strings.EqualFold(mediaType, "anime")) && (entry.AniListID == nil || entry.MALID == nil) {
		if peerAni, peerMAL, err := m.db.ResolveSameRequestPeerIDs(ctx, item.UserID, item.IdempotencyKey, mediaType, item.SeasonNumber, item.EpisodeNumber); err == nil {
			aniConflict := entry.AniListID != nil && *entry.AniListID > 0 && peerAni > 0 && *entry.AniListID != peerAni
			malConflict := entry.MALID != nil && *entry.MALID > 0 && peerMAL > 0 && *entry.MALID != peerMAL
			if !aniConflict && !malConflict {
				if entry.AniListID == nil && peerAni > 0 {
					id := peerAni
					entry.AniListID = &id
				}
				if entry.MALID == nil && peerMAL > 0 {
					id := peerMAL
					entry.MALID = &id
				}
				if peerAni > 0 && peerMAL > 0 {
					peerConfirmed = true
				}
			}
		}
		if isReading {
			if entry.AniListID != nil && *entry.AniListID > 0 && entry.MALID == nil {
				if linkedMAL, err := m.db.ReadingMALID(ctx, item.UserID, mediaType, *entry.AniListID); err == nil && linkedMAL > 0 {
					id := linkedMAL
					entry.MALID = &id
				}
			} else if entry.MALID != nil && *entry.MALID > 0 && entry.AniListID == nil {
				if linkedAni, err := m.db.ReadingAniListID(ctx, item.UserID, mediaType, *entry.MALID); err == nil && linkedAni > 0 {
					id := linkedAni
					entry.AniListID = &id
				}
			}
		}
	}
	if isReading && peerConfirmed && entry.AniListID != nil && *entry.AniListID > 0 && entry.MALID != nil && *entry.MALID > 0 {
		_ = m.db.ConfirmReadingIDPair(ctx, item.UserID, mediaType, *entry.AniListID, *entry.MALID)
	}

	var mapped *mappings.Entry
	if m.builtins != nil && item.MediaType == "anime" {
		// Enrich missing cross-IDs from local mappings when available.
		_ = m.builtins
	}
	if mapped == nil && entry.TVDBID != nil && m.mappingsSvc != nil && m.mappingsSvc.IsLoaded() {
		mapped = m.mappingsSvc.FindByTVDB(*entry.TVDBID, item.SeasonNumber)
	}
	if mapped == nil && entry.TMDBID != nil && m.mappingsSvc != nil && m.mappingsSvc.IsLoaded() {
		mapped = m.mappingsSvc.FindByTMDB(*entry.TMDBID, item.SeasonNumber)
	}
	// Season 0 often mixes movies, OVAs, and unrelated shorts under the same TVDB ID.
	// Never enrich a confirmed tracker entry with IDs from a different catalog work.
	if mapped != nil {
		if entry.AniListID != nil && mapped.AniListID > 0 && mapped.AniListID != *entry.AniListID {
			mapped = nil
		} else if entry.MALID != nil && mapped.MALID > 0 && mapped.MALID != *entry.MALID {
			mapped = nil
		} else if item.SeasonNumber == 0 && (entry.AniListID == nil && entry.MALID == nil) {
			mapped = nil
		}
	}
	if mapped != nil {
		if entry.AniListID == nil && mapped.AniListID > 0 {
			id := mapped.AniListID
			entry.AniListID = &id
		}
		if entry.MALID == nil && mapped.MALID > 0 {
			id := mapped.MALID
			entry.MALID = &id
		}
		if entry.TVDBID == nil && mapped.TVDBID != "" {
			v := mapped.TVDBID
			entry.TVDBID = &v
		}
		if entry.TMDBID == nil && mapped.TMDBID != "" {
			v := mapped.TMDBID
			entry.TMDBID = &v
		}
		if entry.IMDBID == nil && mapped.IMDbID != "" {
			v := mapped.IMDbID
			entry.IMDBID = &v
		}
		if entry.MediaType == "anime" && entry.TotalEpisodes <= 0 {
			if mapped.MALID > 0 {
				entry.TotalEpisodes = mapped.TargetEpisodeCount("mal", strconv.Itoa(mapped.MALID))
			} else if mapped.AniListID > 0 {
				entry.TotalEpisodes = mapped.TargetEpisodeCount("anilist", strconv.Itoa(mapped.AniListID))
			}
		}
	}

	if err := m.db.UpsertLibraryEntry(ctx, entry); err == nil && entry.ID != "" {
		_ = m.db.ApplyLibraryPlaybackPlan(ctx, item.UserID, entry.ID, item.ID)
	}
}

func normalizeConfirmedLibraryStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "completed", "finished":
		return "COMPLETED"
	case "current", "watching", "reading", "repeating", "rewatching":
		return "CURRENT"
	case "paused", "on_hold":
		return "PAUSED"
	case "dropped":
		return "DROPPED"
	case "planning", "plan_to_watch", "plan_to_read":
		return "PLANNING"
	default:
		return ""
	}
}
