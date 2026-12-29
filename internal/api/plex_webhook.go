package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/go-plex"
	"github.com/google/uuid"
)

// handlePlexWebhook processes incoming Plex webhook multipart requests.
func (s *Server) handlePlexWebhook(w http.ResponseWriter, r *http.Request) {
	secret := r.PathValue("secret")
	if secret == "" {
		writeError(w, http.StatusBadRequest, "Missing webhook secret")
		return
	}

	conn, err := s.db.GetConnectionByWebhookSecret(r.Context(), secret)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Database error verifying webhook secret")
		return
	}
	if conn == nil {
		writeError(w, http.StatusNotFound, "Unknown or inactive Plex webhook destination")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)

	payload, err := s.plexSvc.ParseWebhook(r)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "Plex webhook body exceeds the 10 MB limit")
			return
		}
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not be parsed: %v", err))
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid Plex webhook payload: %v", err))
		return
	}
	s.Log("INFO", fmt.Sprintf("Plex webhook received: event=%s item=%q series=%q source=S%02dE%02d IDs tvdb=%q tmdb=%q anidb=%q imdb=%q library=%q user=%q",
		payload.Event, payload.Metadata.Title, payload.Metadata.GrandparentTitle, payload.Metadata.ParentIndex,
		payload.Metadata.Index, payload.Metadata.TVDB(), payload.Metadata.TMDB(), payload.Metadata.AniDB(), payload.Metadata.IMDb(), payload.Metadata.LibrarySectionTitle, payload.Account.Title))

	// Parse and enforce the saved library selection before normalization. Empty
	// means the user selected no libraries; malformed config must fail closed.
	libraryAllowed, libraryErr := plexLibraryAllowed(conn.AllowedLibs, payload.Metadata.LibrarySectionID.String(), payload.Metadata.LibrarySectionTitle)
	if libraryErr != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook ignored because the saved library selection is invalid: %v", libraryErr))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Invalid Plex library selection"})
		return
	}
	if !libraryAllowed {
		s.Log("INFO", fmt.Sprintf("Plex webhook ignored: library %q is not selected for syncing", payload.Metadata.LibrarySectionTitle))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Plex library is not selected for syncing"})
		return
	}

	// NormalizeWebhook also checks the selected library when non-empty.
	var allowedLibs []string
	if raw := strings.TrimSpace(conn.AllowedLibs); raw != "" {
		if err := json.Unmarshal([]byte(raw), &allowedLibs); err != nil {
			s.Log("ERROR", fmt.Sprintf("Plex webhook ignored because the saved library selection is invalid: %v", err))
			writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Invalid Plex library selection"})
			return
		}
	}

	linkedUser, userErr := s.db.GetUserByID(r.Context(), conn.UserID)
	if userErr != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not load its linked Dango user %q: %v", conn.UserID, userErr))
		writeError(w, http.StatusInternalServerError, "Unable to verify the Plex connection owner")
		return
	}
	expectedPlexUser := configuredPlexUsername(conn, linkedUser)
	if expectedPlexUser == "" {
		s.Log("WARN", fmt.Sprintf("Plex webhook ignored for Dango user %q: no Plex profile is configured", linkedUser.Username))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Select the Plex profile that belongs to this Dango user"})
		return
	}
	if managedID, err := strconv.Atoi(conn.RemoteUserID); err == nil && managedID > 0 && payload.Account.ID > 0 && payload.Account.ID != managedID {
		writeJSON(w, 200, map[string]string{"status": "ignored", "reason": "Plex account did not match the linked managed user"})
		return
	}
	profileIdentity := plexProfileIdentity{Aliases: []string{expectedPlexUser}}
	if managedID, err := strconv.Atoi(conn.RemoteUserID); err == nil && managedID > 0 {
		profileIdentity.AccountIDs = []int{managedID}
	}
	if !plexUsernameMatches(payload.Account.Title, profileIdentity.Aliases...) && !plexAccountIDMatches(payload.Account.ID, profileIdentity.AccountIDs) {
		if rawToken, decryptErr := crypto.Decrypt(conn.ServerToken, s.encKey); decryptErr == nil && rawToken != "" {
			profileIdentity = s.plexProfileIdentity(r.Context(), rawToken, expectedPlexUser)
		}
	}
	if !plexAccountIDMatches(payload.Account.ID, profileIdentity.AccountIDs) && !plexUsernameMatches(payload.Account.Title, profileIdentity.Aliases...) {
		s.Log("WARN", fmt.Sprintf("Plex webhook ignored: event user %q/account_id=%d did not match configured Plex identity aliases=%q account_ids=%v", payload.Account.Title, payload.Account.ID, profileIdentity.Aliases, profileIdentity.AccountIDs))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Plex account did not match the profile selected for this Dango user"})
		return
	}
	if payload.Event == plex.EventMediaRate {
		s.handlePlexRatingEvent(w, r, conn, payload)
		return
	}
	ev, err := plexconn.NormalizeWebhook(payload, allowedLibs, payload.Account.Title)
	if err != nil {
		if errors.Is(err, plexconn.ErrUserMismatch) || errors.Is(err, plexconn.ErrLibraryIgnored) {
			s.Log("WARN", fmt.Sprintf("Plex webhook ignored: %v (event user=%q, configured Plex profile=%q)", err, payload.Account.Title, expectedPlexUser))
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ignored",
				"reason": err.Error(),
			})
			return
		}
		s.Log("INFO", fmt.Sprintf("Plex webhook event ignored: %s (media=%s)", payload.Event, payload.Metadata.Title))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"event":  payload.Event,
		})
		return
	}
	// Episode GUIDs can identify the episode itself. Anime mappings use show
	// IDs, so never promote episode IDs into a series source identity.
	if strings.EqualFold(payload.Metadata.Type, "episode") {
		ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb = "", "", "", ""
	}

	// A personal rating is handled separately and never becomes playback.
	if payload.Event != plex.EventMediaScrobble {
		s.Log("INFO", fmt.Sprintf("Plex playback notification: event=%s, user=%s, title=%q (no scrobble needed)", payload.Event, payload.Account.Title, payload.Metadata.Title))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"event":  payload.Event,
			"reason": "Event is not a scrobble action",
		})
		return
	}

	// Filter by Excluded Collections, Tags, and Genres configured in user SyncRules
	rules, err := s.db.GetSyncRules(r.Context(), conn.UserID)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not load sync exclusion rules: %v", err))
		writeError(w, http.StatusInternalServerError, "Could not load sync exclusion rules")
		return
	}
	if payload.Metadata.Duration > 0 && payload.Metadata.ViewOffset > 0 && !reachedPlaybackThreshold(payload.Metadata.ViewOffset, payload.Metadata.Duration, playbackThreshold(rules)) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Playback has not reached the configured completion threshold"})
		return
	}
	seriesYear := 0
	if rules != nil {
		collections := payload.Metadata.CollectionNames()
		tags := payload.Metadata.TagNames()
		genres := payload.Metadata.GenreNames()

		// Excluded markers commonly live on the show rather than the played episode.
		// Always merge parent metadata; episode metadata may have unrelated collections.
		needsParentMetadata := syncRulesHaveExclusions(rules)
		parentKey := payload.Metadata.GrandparentRatingKey.String()
		if parentKey == "" {
			parentKey = payload.Metadata.ParentRatingKey.String()
		}
		parentMetadataFound := !needsParentMetadata || strings.EqualFold(payload.Metadata.Type, "movie")
		if needsParentMetadata && parentKey != "" && conn.ServerToken != "" && conn.ServerURL != "" {
			if decToken, decErr := crypto.Decrypt(conn.ServerToken, s.encKey); decErr == nil && decToken != "" {
				plexClient := s.plexSvc.Client(conn.ServerURL, decToken)
				showMeta, _, showErr := plexClient.Library.GetMetadata(r.Context(), parentKey)
				if showErr == nil && showMeta != nil {
					parentMetadataFound = true
					if strings.EqualFold(showMeta.Type, "show") {
						mergePlexExternalIDs(ev, showMeta)
						seriesYear = showMeta.Year
					}
					collections = appendUniqueValues(collections, showMeta.CollectionNames()...)
					tags = appendUniqueValues(tags, showMeta.TagNames()...)
					genres = appendUniqueValues(genres, showMeta.GenreNames()...)
					if !strings.EqualFold(showMeta.Type, "show") {
						seriesKey := showMeta.GrandparentRatingKey.String()
						if seriesKey == "" || seriesKey == parentKey {
							parentMetadataFound = false
						} else if seriesMeta, _, seriesErr := plexClient.Library.GetMetadata(r.Context(), seriesKey); seriesErr == nil && seriesMeta != nil {
							mergePlexExternalIDs(ev, seriesMeta)
							seriesYear = seriesMeta.Year
							collections = appendUniqueValues(collections, seriesMeta.CollectionNames()...)
							tags = appendUniqueValues(tags, seriesMeta.TagNames()...)
							genres = appendUniqueValues(genres, seriesMeta.GenreNames()...)
						} else {
							parentMetadataFound = false
						}
					}
				}
			}
		}
		if needsParentMetadata && !parentMetadataFound {
			s.Log("WARN", fmt.Sprintf("Plex event for %q ignored because exclusion metadata could not be verified", ev.SeriesTitle))
			writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Could not verify configured exclusion rules"})
			return
		}
		if reason := syncExclusionReason(rules, collections, tags, genres); reason != "" {
			s.Log("INFO", fmt.Sprintf("Plex scrobble dropped: %q (%s)", ev.SeriesTitle, reason))
			isAnime := (ev.MediaType == "anime") || strings.Contains(strings.ToLower(payload.Metadata.LibrarySectionTitle), "anime")
			targetTrackers := s.routedTrackersForConnection(r.Context(), conn, conn.UserID, payload.Metadata.LibrarySectionTitle, payload.Metadata.LibrarySectionID.String(), ev.MediaType, isAnime)
			var obs *model.PlaybackObservation
			if payload.Metadata.LastViewedAt > 0 {
				t := time.Unix(payload.Metadata.LastViewedAt, 0).UTC()
				obs = &model.PlaybackObservation{SourceKey: fmt.Sprintf("plex:%s:%s:%d", conn.ID, ev.RatingKey, t.Unix()), WatchedAt: &t}
			} else {
				obs = &model.PlaybackObservation{SourceKey: fmt.Sprintf("plex:%s:%s", conn.ID, ev.RatingKey)}
			}
			sourceMediaID := ev.RatingKey
			if ev.TVDB != "" {
				sourceMediaID = "tvdb:" + ev.TVDB
			} else if ev.TMDB != "" {
				sourceMediaID = "tmdb:" + ev.TMDB
			} else if ev.IMDb != "" {
				sourceMediaID = "imdb:" + ev.IMDb
			}
			s.recordExcludedTimelineEvents(r.Context(), conn.UserID, targetTrackers, ev.MediaType, sourceMediaID, ev.SeriesTitle, seriesYear, ev.SeasonNumber, ev.EpisodeNumber, sourceVideoFormat(payload.Metadata.Type), reason, obs.SourceKey, obs)
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ignored",
				"reason": "Item excluded: " + reason,
			})
			return
		}
	}
	if strings.EqualFold(payload.Metadata.Type, "episode") && seriesYear == 0 {
		// Episode metadata may carry its air year. Prefer the parent show's
		// premiere year when resolving same-title candidates on trackers.
		seriesKey := payload.Metadata.GrandparentRatingKey.String()
		if seriesKey == "" {
			seriesKey = payload.Metadata.ParentRatingKey.String()
		}
		if seriesKey != "" && conn.ServerToken != "" && conn.ServerURL != "" {
			if decToken, decErr := crypto.Decrypt(conn.ServerToken, s.encKey); decErr == nil && decToken != "" {
				plexClient := s.plexSvc.Client(conn.ServerURL, decToken)
				parentMeta, _, parentErr := plexClient.Library.GetMetadata(r.Context(), seriesKey)
				if parentErr == nil && parentMeta != nil {
					if strings.EqualFold(parentMeta.Type, "show") {
						mergePlexExternalIDs(ev, parentMeta)
						seriesYear = parentMeta.Year
					} else if parentMeta.GrandparentRatingKey.String() != "" && parentMeta.GrandparentRatingKey.String() != seriesKey {
						if seriesMeta, _, seriesErr := plexClient.Library.GetMetadata(r.Context(), parentMeta.GrandparentRatingKey.String()); seriesErr == nil && seriesMeta != nil {
							mergePlexExternalIDs(ev, seriesMeta)
							seriesYear = seriesMeta.Year
						}
					}
				}
			}
		}
	}
	if seriesYear > 0 {
		ev.Year = seriesYear
	}

	// Enqueue tasks into the transactional outbox for all user-enabled trackers routed to this library
	trackers, err := s.db.GetTrackersByUserID(r.Context(), conn.UserID)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("Plex webhook could not load tracker configuration for %q: %v", linkedUser.Username, err))
		writeError(w, http.StatusInternalServerError, "Could not load tracker configuration")
		return
	}
	if s.isCatalogAnimeSeries(ev.MediaType, ev.SeriesProviderIDs(), ev.SeasonNumber, ev.EpisodeNumber) {
		ev.MediaType = "anime"
	}
	enabledTrackers, missingClientID := s.enabledTrackerNames(trackers, ev.MediaType)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_configured", "message": "No enabled tracker supports this media type with valid credentials", "media_type": ev.MediaType, "missing_client_id": missingClientID})
		return
	}

	isAnime := (ev.MediaType == "anime") || strings.Contains(strings.ToLower(payload.Metadata.LibrarySectionTitle), "anime")
	targetTrackers := s.FilterTrackersForConnection(r.Context(), conn, payload.Metadata.LibrarySectionTitle, payload.Metadata.LibrarySectionID.String(), isAnime, enabledTrackers)

	if len(targetTrackers) == 0 {
		s.Log("WARN", fmt.Sprintf("Plex scrobble dropped: library %q is not routed to any enabled tracker", ev.LibraryTitle))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "Library not routed to any enabled tracker",
		})
		return
	}

	var mapped *mappings.Entry
	mappingSource := ""
	reportedSeason, reportedEpisode := ev.SeasonNumber, ev.EpisodeNumber
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		mapped, ev.SeasonNumber, mappingSource = resolvePlaybackMapping(s.mappingsSvc, ev.MediaType, ev.SeriesProviderIDs(), ev.SeriesTitle, "", ev.SeasonNumber, ev.EpisodeNumber)
	} else if ev.MediaType == "anime" {
		s.Log("WARN", fmt.Sprintf("AniBridge mapping index unavailable for %q; Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q; retaining S%02dE%02d (data dir %q)", ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.SeasonNumber, ev.EpisodeNumber, s.cfg.DataDir))
	}
	if mapped != nil {
		if ev.TVDB == "" {
			ev.TVDB = mapped.TVDBID
		}
		if ev.TMDB == "" {
			ev.TMDB = mapped.TMDBID
		}
		if ev.AniDB == "" {
			ev.AniDB = mapped.AniDBID
		}
		if ev.IMDb == "" {
			ev.IMDb = mapped.IMDbID
		}
	}
	if strings.EqualFold(ev.MediaType, "anime") && mapped != nil {
		s.Log("INFO", fmt.Sprintf("AniBridge Plex match via %s: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q -> mapped TVDB=%q MAL=%d AniList=%d TMDB=%q S%02dE%02d", mappingSource, ev.SeriesTitle, payload.Metadata.TVDB(), payload.Metadata.TMDB(), payload.Metadata.AniDB(), payload.Metadata.IMDb(), ev.TVDB, mapped.MALID, mapped.AniListID, ev.TMDB, ev.SeasonNumber, ev.EpisodeNumber))
	} else if strings.EqualFold(ev.MediaType, "anime") {
		s.Log("WARN", fmt.Sprintf("AniBridge Plex miss: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q S%02dE%02d", ev.SeriesTitle, ev.TVDB, ev.TMDB, ev.AniDB, ev.IMDb, ev.SeasonNumber, ev.EpisodeNumber))
	}
	if ev.SeasonNumber != reportedSeason {
		s.Log("INFO", fmt.Sprintf("Plex season normalized from reported S%02dE%02d to catalog S%02dE%02d for %q (tvdb:%s)",
			reportedSeason, reportedEpisode, ev.SeasonNumber, reportedEpisode, ev.SeriesTitle, ev.TVDB))
	}
	if mapped != nil && strings.TrimSpace(mapped.Title) != "" {
		ev.SeriesTitle = mapped.Title
	}

	queuedCount := 0
	reviewCount := 0
	var queueFailures []string
	skippedTrackers := make([]string, 0, len(missingClientID))
	for _, tracker := range missingClientID {
		skippedTrackers = append(skippedTrackers, tracker+": missing Client ID; enter it in Connections and authorize again")
		s.Log("WARN", fmt.Sprintf("Plex sync skipped %s for %q: enter the Client ID in Connections and authorize again", tracker, ev.SeriesTitle))
	}
	var observation *model.PlaybackObservation
	if payload.Metadata.LastViewedAt > 0 {
		t := time.Unix(payload.Metadata.LastViewedAt, 0).UTC()
		observation, err = s.db.ObserveSourcePlayback(r.Context(), "plex", conn.UserID, conn.ID, ev.RatingKey, "", t, t.Unix(), playbackMatchingWindow(payload.Metadata.Duration))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not record the Plex playback occurrence")
			return
		}
	}
	sourceKey := ""
	if observation != nil {
		sourceKey = observation.SourceKey
	}

	for _, trk := range targetTrackers {
		idempotencyKey := outbox.GenerateObservedIdempotencyKey(conn.UserID, ev.MediaType, ev.RatingKey, ev.SeasonNumber, ev.EpisodeNumber, sourceKey)

		sourceMediaID := firstSeasonCatalogSource("plex:"+ev.RatingKey, ev.MediaType, reportedSeason, ev.SeriesProviderIDs())
		if ev.TVDB != "" {
			sourceMediaID = "tvdb:" + ev.TVDB
		} else if ev.TMDB != "" {
			sourceMediaID = "tmdb:" + ev.TMDB
		} else if ev.IMDb != "" {
			sourceMediaID = "imdb:" + ev.IMDb
		} else if ev.AniDB != "" {
			sourceMediaID = "anidb:" + ev.AniDB
		}
		targetMediaID := ""
		targetEp := ev.EpisodeNumber
		specialEpisode := ev.MediaType == "anime" && ev.SeasonNumber == 0
		mappedEpisode := false
		if mapped != nil {
			var targetID string
			var remappedEp int
			var ok bool
			if specialEpisode {
				targetID, remappedEp, ok = mapped.FindTargetEpisode(trk, ev.EpisodeNumber)
			} else {
				targetID, remappedEp, ok = mapped.FindTarget(trk, ev.EpisodeNumber)
			}
			if ok && targetID != "" {
				targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
				targetEp = remappedEp
				mappedEpisode = true
				if ev.MediaType == "anime" && (ev.SeasonNumber != reportedSeason || targetEp != reportedEpisode) {
					s.Log("INFO", fmt.Sprintf("Plex episode mapped: %q source S%02dE%02d -> catalog S%02dE%02d -> tracker=%s id=%s episode=%d",
						ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, targetMediaID, targetEp))
				}
			}
		}
		needsManualMapping := needsPreDispatchEpisodeReview(mapped, ev.MediaType, trk, ev.SeasonNumber, ev.EpisodeNumber, mappedEpisode)
		if needsManualMapping {
			reviewEvent := &model.OutboxItem{
				UserID: conn.UserID, Tracker: trk, MediaType: ev.MediaType,
				MediaItemID: sourceMediaID, SeriesTitle: ev.SeriesTitle, Year: ev.Year,
				SeasonNumber: ev.SeasonNumber, EpisodeNumber: ev.EpisodeNumber,
				IdempotencyKey: idempotencyKey,
			}
			if err := createEpisodeMappingReview(r.Context(), s.db, reviewEvent, trk); err != nil {
				queueFailures = append(queueFailures, fmt.Sprintf("%s review: %v", trk, err))
				s.Log("ERROR", fmt.Sprintf("Plex episode mapping review failed for %q (%s): %v", ev.SeriesTitle, trk, err))
			} else {
				reviewCount++
				skippedTrackers = append(skippedTrackers, trk+": episode mapping required; sent to review")
				s.Log("WARN", fmt.Sprintf("Plex episode awaits manual mapping: %q reported S%02dE%02d, catalog S%02dE%02d, tracker=%s, source=%s",
					ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, sourceMediaID))
			}
			continue
		}
		if s.cfg.Debug && targetMediaID != "" {
			s.Log("DEBUG", fmt.Sprintf("Plex tracker mapping: %q reported S%02dE%02d -> catalog S%02dE%02d -> %s ID %s E%02d",
				ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, trk, targetMediaID, targetEp))
		}
		if targetMediaID == "" {
			switch trk {
			case "myanimelist", "mal":
				if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "anilist":
				if mapped != nil && mapped.AniListID > 0 {
					targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
				} else if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "trakt":
				if ev.TMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", ev.TMDB)
				} else if mapped != nil && mapped.TMDBID != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", mapped.TMDBID)
				} else if ev.IMDb != "" {
					targetMediaID = fmt.Sprintf("imdb:%s", ev.IMDb)
				} else if ev.TVDB != "" {
					targetMediaID = fmt.Sprintf("tvdb:%s", ev.TVDB)
				}
			case "simkl":
				if mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if ev.TMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", ev.TMDB)
				} else if mapped != nil && mapped.TMDBID != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", mapped.TMDBID)
				} else if ev.TVDB != "" {
					targetMediaID = fmt.Sprintf("tvdb:%s", ev.TVDB)
				}
			}
		}

		item := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: idempotencyKey,
			UserID:         conn.UserID,
			Tracker:        trk,
			MediaType:      ev.MediaType,
			VideoFormat:    sourceVideoFormat(payload.Metadata.Type),
			MediaItemID:    sourceMediaID,
			TargetMediaID:  targetMediaID,
			SeriesTitle:    ev.SeriesTitle,
			Year:           ev.Year,
			SeasonNumber:   ev.SeasonNumber,
			EpisodeNumber:  targetEp,
			Status:         "pending",
			MaxRetries:     5,
		}
		if strings.EqualFold(ev.MediaType, "anime") {
			// Dispatchers own the one-time source-to-tracker remap. Keeping the
			// source episode here prevents a special such as TVDB S00E20 being
			// translated twice before it reaches the tracker.
			item.EpisodeNumber = ev.EpisodeNumber
		}
		if queued, err := s.enqueuePlayback(r.Context(), item, observation); err == nil {
			if queued {
				queuedCount++
			}
			if resolveErr := s.db.ResolvePendingEpisodeReview(r.Context(), conn.UserID, trk, idempotencyKey); resolveErr != nil {
				s.Log("WARN", fmt.Sprintf("Could not resolve stale %s episode review for %q: %v", trk, ev.SeriesTitle, resolveErr))
			}
		} else {
			queueFailures = append(queueFailures, fmt.Sprintf("%s: %v", trk, err))
			s.Log("ERROR", fmt.Sprintf("Plex outbox enqueue failed for %q (%s): %v", ev.SeriesTitle, trk, err))
		}
	}
	if queuedCount == 0 && len(queueFailures) > 0 {
		writeError(w, http.StatusInternalServerError, "Could not queue any tracker sync: "+strings.Join(queueFailures, "; "))
		return
	}

	if queuedCount == 0 && reviewCount > 0 && len(queueFailures) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "needs_review", "reason": "Episode mapping is missing; tracker updates were held for manual review", "reviews_created": reviewCount, "queue_skips": skippedTrackers})
		return
	}
	if queuedCount == 0 && len(skippedTrackers) > 0 && len(queueFailures) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "Special episode has no safe mapping for the selected trackers", "queue_skips": skippedTrackers})
		return
	}
	s.Log("INFO", "WEBHOOK", fmt.Sprintf("Plex scrobble handled: %q reported S%02dE%02d, catalog S%02dE%02d for user %q (%d queued, %d awaiting review; trackers %v)",
		ev.SeriesTitle, reportedSeason, reportedEpisode, ev.SeasonNumber, ev.EpisodeNumber, payload.Account.Title, queuedCount, reviewCount, targetTrackers))

	// Save source-level title metadata without optimistically creating/advancing Library
	// entries; Library updates happen once >= 1 tracker confirms the sync.
	libEntry := &model.LibraryEntry{
		UserID:            conn.UserID,
		MediaType:         ev.MediaType,
		SourceVideoFormat: sourceVideoFormat(payload.Metadata.Type),
		Title:             ev.SeriesTitle,
	}
	if ev.TVDB != "" {
		libEntry.TVDBID = &ev.TVDB
	}
	if ev.TMDB != "" {
		libEntry.TMDBID = &ev.TMDB
	}
	if ev.IMDb != "" {
		libEntry.IMDBID = &ev.IMDb
	}
	setLibraryCatalogIDs(libEntry, mapped, ev.AniList, ev.MAL, reportedSeason)
	if queuedCount > 0 && !(ev.MediaType == "anime" && ev.SeasonNumber == 0) {
		_ = s.db.UpsertLibrarySourceTitle(r.Context(), conn.UserID, libEntry.SourceVideoFormat, libEntry.Title, libEntry.OriginalTitle, libEntry.TVDBID, libEntry.TMDBID, libEntry.IMDBID, libEntry.MALID, libEntry.AniListID)
	}

	// Save the show poster so Timeline can reuse it after a restart.
	if conn.ServerURL != "" && conn.ServerToken != "" {
		gpThumb := payload.Metadata.GrandparentThumb
		if gpThumb == "" {
			gpThumb = payload.Metadata.Thumb
		}
		if gpThumb != "" {
			go func(serverURL, token, thumbPath, title, tvdbID, ratingKey string) {
				decToken, err := crypto.Decrypt(token, s.encKey)
				if err != nil || decToken == "" {
					return
				}
				thumbURL, urlErr := plexThumbURL(serverURL, thumbPath, decToken)
				if urlErr != nil {
					s.Log("WARN", fmt.Sprintf("Could not cache Plex poster for %q: %v", title, urlErr))
					return
				}
				req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, thumbURL, nil)
				if reqErr != nil {
					return
				}
				client := s.httpClient
				if client == nil {
					client = http.DefaultClient
				}
				resp, err := client.Do(req)
				if err != nil || resp.StatusCode != http.StatusOK {
					if resp != nil {
						_ = resp.Body.Close()
					}
					return
				}
				defer resp.Body.Close()
				data, contentType, err := readPosterBody(resp)
				if err != nil {
					return
				}
				if tvdbID != "" {
					_ = s.putPosterImage(context.Background(), fmt.Sprintf("tvdb_%s.jpg", tvdbID), contentType, data)
				}
				if ratingKey != "" {
					_ = s.putPosterImage(context.Background(), fmt.Sprintf("plex_%s.jpg", ratingKey), contentType, data)
				}
			}(conn.ServerURL, conn.ServerToken, gpThumb, ev.SeriesTitle, ev.TVDB, payload.Metadata.GrandparentRatingKey.String())
		}
	}

	status := "queued"
	if len(queueFailures) > 0 || len(skippedTrackers) > 0 || reviewCount > 0 {
		status = "partially_queued"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          status,
		"event":           ev.Event,
		"series":          ev.SeriesTitle,
		"episode":         ev.EpisodeNumber,
		"media_type":      ev.MediaType,
		"queued_tasks":    queuedCount,
		"reviews_created": reviewCount,
		"queue_errors":    queueFailures,
		"queue_skips":     skippedTrackers,
	})
}

func mergePlexExternalIDs(event *plexconn.ScrobbleEvent, metadata *plex.MetadataItem) {
	if event == nil || metadata == nil {
		return
	}
	if strings.EqualFold(event.MediaType, "anime") || strings.EqualFold(event.MediaType, "show") {
		if !strings.EqualFold(metadata.Type, "show") {
			return
		}
	}
	// The fetched ancestor is the show (or, when resolved recursively, the
	// series) metadata. Its IDs must take precedence over GUIDs copied onto an
	// episode, which may identify a single episode rather than the show used by
	// AniBridge and tracker catalogs.
	if metadata.Type == "show" && plexLibraryIsAnime(metadata.LibrarySectionTitle, metadata.GenreNames()) {
		event.MediaType = "anime"
	}
	if ani, mal := plexconn.SeriesAnimeIDs(metadata); ani != "" || mal != "" {
		event.AniList, event.MAL = ani, mal
	}
	if id := metadata.TVDB(); id != "" {
		event.TVDB = id
	}
	if id := metadata.TMDB(); id != "" {
		event.TMDB = id
	}
	if id := metadata.IMDb(); id != "" {
		event.IMDb = id
	}
	if id := metadata.AniDB(); id != "" {
		event.AniDB = id
	}
}
