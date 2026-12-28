package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	resp := map[string]any{
		"current_user": u,
		"plex": map[string]any{
			"connected": false,
		},
		"jellyfin": map[string]any{
			"connected": false,
		},
		"anilist": map[string]any{
			"connected": false,
		},
		"mal": map[string]any{
			"connected": false,
		},
		"trakt": map[string]any{
			"connected": false,
		},
		"simkl": map[string]any{
			"connected": false,
		},
	}

	profileOAuthMode, err := s.db.GetSetting(r.Context(), "profile_oauth_mode")
	if err != nil || profileOAuthMode == "" {
		profileOAuthMode = "shared"
	}
	resp["profile_oauth_mode"] = profileOAuthMode

	if conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID); err == nil {
		proto := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			proto = "https"
		}
		baseURL := fmt.Sprintf("%s://%s", proto, r.Host)
		for _, c := range conns {
			var allowedLibs []string
			if c.AllowedLibs != "" {
				_ = json.Unmarshal([]byte(c.AllowedLibs), &allowedLibs)
			}

			if c.ServerType == "plex" {
				fullWebhookURL := fmt.Sprintf("%s/api/v1/webhooks/plex/%s", baseURL, c.WebhookSecret)
				pUsername := c.RemoteUsername
				if pUsername == "" {
					pUsername = u.PlexUser
				}
				resp["plex"] = map[string]any{
					"configured":        c.IsActive,
					"connected":         c.IsActive,
					"url":               c.ServerURL,
					"server_url":        c.ServerURL,
					"server_name":       c.ServerName,
					"username":          pUsername,
					"webhook_url":       fullWebhookURL,
					"webhook_secret":    c.WebhookSecret,
					"allowed_libraries": allowedLibs,
					"token_configured":  c.ServerToken != "",
				}
				resp["webhook_url"] = fullWebhookURL
			}
			if c.ServerType == "jellyfin" {
				fullWebhookURL := fmt.Sprintf("%s/api/v1/webhooks/jellyfin/%s", baseURL, c.WebhookSecret)
				resp["jellyfin"] = map[string]any{
					"configured":        c.IsActive,
					"connected":         c.IsActive,
					"url":               c.ServerURL,
					"server_url":        c.ServerURL,
					"server_name":       c.ServerName,
					"username":          c.RemoteUsername,
					"webhook_url":       fullWebhookURL,
					"webhook_secret":    c.WebhookSecret,
					"allowed_libraries": allowedLibs,
					"token_configured":  c.ServerToken != "",
				}
			}
		}
	}
	if trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID); err == nil {
		for _, t := range trackers {
			var refreshErr error
			if (t.Tracker == "trakt" || t.Tracker == "simkl") && t.IsEnabled && t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt) &&
				strings.TrimSpace(t.AuthError) == "" && strings.TrimSpace(t.RefreshToken) != "" && strings.TrimSpace(t.ClientID) != "" {
				if mod, ok := s.ProviderRegistry().GetTracker(t.Tracker); ok {
					if binding, bindErr := s.buildTrackerAccountBinding(r.Context(), t.Tracker, t.Tracker, u.ID); bindErr == nil {
						refreshCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
						_, refreshErr = mod.OpenAccount(refreshCtx, binding)
						cancel()
						if fresh, loadErr := s.db.GetTrackerAuth(r.Context(), u.ID, t.Tracker); loadErr == nil && fresh != nil {
							t = *fresh
						}
					}
				}
			}

			tUsername := t.TrackerUsername
			if tUsername == "authenticated" {
				tUsername = ""
			}
			expired := t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt)
			authErr := strings.TrimSpace(t.AuthError)
			needsReauth := t.IsEnabled && (authErr != "" || (expired && strings.TrimSpace(t.RefreshToken) == ""))
			if !needsReauth && refreshErr != nil && expired {
				needsReauth = true
				authErr = refreshErr.Error()
			}
			connected := t.IsEnabled && !needsReauth
			status := "disconnected"
			if needsReauth {
				status = "expired"
			} else if connected {
				status = "connected"
			}

			trackerInfo := map[string]any{
				"connected":    connected,
				"needs_reauth": needsReauth,
				"status":       status,
				"username":     tUsername,
				"client_id":    t.ClientID,
				"sync_ready":   connected && ((t.Tracker != "simkl" && t.Tracker != "trakt") || strings.TrimSpace(t.ClientID) != ""),
			}
			if t.ExpiresAt != nil {
				trackerInfo["expires_at"] = t.ExpiresAt.UTC().Format(time.RFC3339)
			}
			if needsReauth {
				msg := authErr
				if msg == "" {
					msg = "Session expired — reconnect required"
				}
				trackerInfo["last_error"] = msg
				trackerInfo["sync_warning"] = msg
			} else if connected && (t.Tracker == "simkl" || t.Tracker == "trakt") && strings.TrimSpace(t.ClientID) == "" {
				trackerInfo["sync_warning"] = "Client ID missing; enter it in Connections and authorize again"
			}
			resp[t.Tracker] = trackerInfo
			if t.Tracker == "myanimelist" {
				resp["mal"] = trackerInfo
			} else if t.Tracker == "mal" {
				resp["myanimelist"] = trackerInfo
			}
		}
	}

	syncData := map[string]any{
		"dry_run":                     s.isDryRun.Load(),
		"excluded_collections":        []string{},
		"excluded_tags":               []string{},
		"excluded_genres":             []string{},
		"cache_posters_on_disk":       true,
		"poster_cache_retention_days": s.posterCacheRetentionDays(r.Context()),
		"trakt_episode_suggestions":   false,
	}
	triggers := s.loadSyncTriggerSettings(r.Context(), u.ID)
	syncData["scan_modes"] = triggers.ScanModes
	syncData["poll_interval"] = triggers.PollInterval
	syncData["scan_interval"] = triggers.ScanInterval
	maintenance := s.loadSyncMaintenanceSettings(r.Context(), u.ID)
	refresh := s.loadMappingRefreshSettings(r.Context())
	syncData["completed_retention"] = maintenance.CompletedRetention
	syncData["dead_retention"] = maintenance.DeadRetention
	syncData["backup_retention_days"] = maintenance.BackupRetentionDays
	syncData["rebuild_schedule"] = refresh.Schedule
	syncData["anime_mappings_url"] = refresh.AnimeURL
	syncData["manga_mappings_url"] = refresh.MangaURL
	syncData["mappings_url"] = refresh.MangaURL
	if settings, err := s.db.GetSyncSettings(r.Context(), u.ID); err == nil && settings != nil {
		syncData["auto_complete"] = settings.AutoComplete
		syncData["auto_rewatch"] = settings.AutoRewatch
		syncData["auto_resume_abandoned"] = settings.AutoResumeAbandoned
		syncData["allow_rollback"] = false
		syncData["mirror_series_in_anime"] = false
		syncData["cache_posters_on_disk"] = true
		syncData["backfill_previous_episodes"] = settings.BackfillPreviousEpisodes
		syncData["trakt_episode_suggestions"] = settings.TraktEpisodeSuggestions
	}
	if rules, err := s.db.GetSyncRules(r.Context(), u.ID); err == nil && rules != nil {
		if rules.ExcludedCollections != nil {
			syncData["excluded_collections"] = rules.ExcludedCollections
		}
		if rules.ExcludedTags != nil {
			syncData["excluded_tags"] = rules.ExcludedTags
		}
		if rules.ExcludedGenres != nil {
			syncData["excluded_genres"] = rules.ExcludedGenres
		}
		syncData["search_fallback_threshold"] = rules.SearchFallbackThreshold
		syncData["novel_catalog_lookup"] = rules.NovelCatalogLookup
		syncData["novel_skip_missing_review"] = rules.NovelSkipMissingReview
		syncData["private_adult_anime"] = rules.PrivateAdultAnime
		syncData["private_adult_reading"] = rules.PrivateAdultReading
		syncData["rule_progress"] = rules.ProgressEnabled()
		syncData["rule_status"] = rules.StatusEnabled()
		syncData["watchlist_sync"], _ = s.db.WatchlistSyncEnabled(r.Context(), u.ID, rules)
		syncData["rule_user_rating"] = rules.UserRating
		syncData["rule_rating_requires_completed"] = rules.RatingRequiresCompleted
		syncData["rule_started_at"] = rules.StartedAt
		syncData["rule_finished_at"] = rules.FinishedAt
		syncData["rule_update_dates_on_rewatch"] = rules.UpdateDatesOnRewatch
		syncData["rule_update_dates_on_reread"] = rules.UpdateDatesOnReread
		syncData["rule_repeats"] = rules.Repeats
		syncData["scrobble_threshold"] = rules.ScrobbleThreshold
	}
	resp["sync"] = syncData

	writeJSON(w, http.StatusOK, resp)
}
