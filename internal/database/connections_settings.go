package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dango-service/dango/internal/model"
	_ "modernc.org/sqlite"
)

// GetConnectionsByUserID returns all media server connections for a user.
func (d *DB) GetConnectionsByUserID(ctx context.Context, userID string) ([]model.MediaConnection, error) {
	query := `
		SELECT id, user_id, server_type, server_name, server_url, server_token,
		       remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
		       created_at, updated_at
		FROM user_connections
		WHERE user_id = ?
	`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: query connections: %w", err)
	}
	defer rows.Close()

	var conns []model.MediaConnection
	for rows.Next() {
		var c model.MediaConnection
		var activeInt int
		if err := rows.Scan(
			&c.ID, &c.UserID, &c.ServerType, &c.ServerName, &c.ServerURL, &c.ServerToken,
			&c.RemoteUserID, &c.RemoteUsername, &c.WebhookSecret, &c.AllowedLibs, &activeInt,
			&c.CreatedAt, &c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan connection: %w", err)
		}
		c.IsActive = activeInt == 1
		conns = append(conns, c)
	}
	return conns, rows.Err()
}

// UpsertConnection inserts or updates a media server connection.
func (d *DB) UpsertConnection(ctx context.Context, c *model.MediaConnection) error {
	query := `
		INSERT INTO user_connections (
			id, user_id, server_type, server_name, server_url, server_token,
			remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, server_type, remote_user_id) DO UPDATE SET
			server_name = excluded.server_name,
			server_url = excluded.server_url,
			server_token = excluded.server_token,
			remote_username = excluded.remote_username,
			webhook_secret = excluded.webhook_secret,
			allowed_libs = excluded.allowed_libs,
			is_active = excluded.is_active,
			updated_at = excluded.updated_at
	`
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	activeInt := 0
	if c.IsActive {
		activeInt = 1
	}
	if c.AllowedLibs == "" {
		c.AllowedLibs = "[]"
	}

	_, err := d.db.ExecContext(ctx, query,
		c.ID, c.UserID, c.ServerType, c.ServerName, c.ServerURL, c.ServerToken,
		c.RemoteUserID, c.RemoteUsername, c.WebhookSecret, c.AllowedLibs, activeInt,
		c.CreatedAt, c.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: upsert connection: %w", err)
	}
	return nil
}

// GetConnectionByWebhookSecret finds an active connection matching the given webhook secret.
func (d *DB) GetConnectionByWebhookSecret(ctx context.Context, secret string) (*model.MediaConnection, error) {
	query := `
		SELECT id, user_id, server_type, server_name, server_url, server_token,
		       remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
		       created_at, updated_at
		FROM user_connections
		WHERE webhook_secret = ? AND is_active = 1
	`
	c := &model.MediaConnection{}
	var activeInt int
	err := d.db.QueryRowContext(ctx, query, secret).Scan(
		&c.ID, &c.UserID, &c.ServerType, &c.ServerName, &c.ServerURL, &c.ServerToken,
		&c.RemoteUserID, &c.RemoteUsername, &c.WebhookSecret, &c.AllowedLibs, &activeInt,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get connection by webhook secret: %w", err)
	}
	c.IsActive = activeInt == 1
	return c, nil
}

// GetConnectionByID finds a connection by its ID and user ID.
func (d *DB) GetConnectionByID(ctx context.Context, id, userID string) (*model.MediaConnection, error) {
	query := `
		SELECT id, user_id, server_type, server_name, server_url, server_token,
		       remote_user_id, remote_username, webhook_secret, allowed_libs, is_active,
		       created_at, updated_at
		FROM user_connections
		WHERE id = ? AND user_id = ?
	`
	c := &model.MediaConnection{}
	var activeInt int
	err := d.db.QueryRowContext(ctx, query, id, userID).Scan(
		&c.ID, &c.UserID, &c.ServerType, &c.ServerName, &c.ServerURL, &c.ServerToken,
		&c.RemoteUserID, &c.RemoteUsername, &c.WebhookSecret, &c.AllowedLibs, &activeInt,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get connection by id: %w", err)
	}
	c.IsActive = activeInt == 1
	return c, nil
}

// DeleteConnection removes a media connection for a given user.
func (d *DB) DeleteConnection(ctx context.Context, id, userID string) error {
	query := `DELETE FROM user_connections WHERE id = ? AND user_id = ?`
	_, err := d.db.ExecContext(ctx, query, id, userID)
	if err != nil {
		return fmt.Errorf("dango: delete connection: %w", err)
	}
	return nil
}

// GetTrackersByUserID returns all configured trackers for a user.
func (d *DB) GetTrackersByUserID(ctx context.Context, userID string) ([]model.TrackerAuth, error) {
	query := `
		SELECT id, user_id, tracker, tracker_username, access_token, refresh_token, client_id, client_secret,
		       redirect_uri, auth_error, token_type, expires_at, is_enabled, sync_anime, sync_shows, sync_manga,
		       created_at, updated_at
		FROM user_tracker_auth
		WHERE user_id = ?
	`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: query trackers: %w", err)
	}
	defer rows.Close()

	var trackers []model.TrackerAuth
	for rows.Next() {
		var t model.TrackerAuth
		var enabledInt, animeInt, showsInt, mangaInt int
		var refToken, clientID, clientSecret, redirectURI, authError sql.NullString
		var expAt sql.NullTime

		if err := rows.Scan(
			&t.ID, &t.UserID, &t.Tracker, &t.TrackerUsername, &t.AccessToken, &refToken, &clientID, &clientSecret,
			&redirectURI, &authError, &t.TokenType, &expAt, &enabledInt, &animeInt, &showsInt, &mangaInt,
			&t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan tracker: %w", err)
		}
		if refToken.Valid {
			t.RefreshToken = refToken.String
		}
		if clientID.Valid {
			t.ClientID = clientID.String
		}
		if clientSecret.Valid {
			t.ClientSecret = clientSecret.String
		}
		if redirectURI.Valid {
			t.RedirectURI = redirectURI.String
		}
		if authError.Valid {
			t.AuthError = authError.String
		}
		if expAt.Valid {
			t.ExpiresAt = &expAt.Time
		}
		t.IsEnabled = enabledInt == 1
		t.SyncAnime = animeInt == 1
		t.SyncShows = showsInt == 1
		t.SyncManga = mangaInt == 1
		trackers = append(trackers, t)
	}
	return trackers, rows.Err()
}

// GetTrackerAuth retrieves a single tracker configuration for a user.
func (d *DB) GetTrackerAuth(ctx context.Context, userID, tracker string) (*model.TrackerAuth, error) {
	query := `
		SELECT id, user_id, tracker, tracker_username, access_token, refresh_token, client_id, client_secret,
		       redirect_uri, auth_error, token_type, expires_at, is_enabled, sync_anime, sync_shows, sync_manga,
		       created_at, updated_at
		FROM user_tracker_auth
		WHERE user_id = ? AND tracker = ?
	`
	t := &model.TrackerAuth{}
	var enabledInt, animeInt, showsInt, mangaInt int
	var refToken, clientID, clientSecret, redirectURI, authError sql.NullString
	var expAt sql.NullTime

	err := d.db.QueryRowContext(ctx, query, userID, tracker).Scan(
		&t.ID, &t.UserID, &t.Tracker, &t.TrackerUsername, &t.AccessToken, &refToken, &clientID, &clientSecret,
		&redirectURI, &authError, &t.TokenType, &expAt, &enabledInt, &animeInt, &showsInt, &mangaInt,
		&t.CreatedAt, &t.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get tracker auth: %w", err)
	}
	if refToken.Valid {
		t.RefreshToken = refToken.String
	}
	if clientID.Valid {
		t.ClientID = clientID.String
	}
	if clientSecret.Valid {
		t.ClientSecret = clientSecret.String
	}
	if redirectURI.Valid {
		t.RedirectURI = redirectURI.String
	}
	if authError.Valid {
		t.AuthError = authError.String
	}
	if expAt.Valid {
		t.ExpiresAt = &expAt.Time
	}
	t.IsEnabled = enabledInt == 1
	t.SyncAnime = animeInt == 1
	t.SyncShows = showsInt == 1
	t.SyncManga = mangaInt == 1
	return t, nil
}

// UpsertTrackerAuth persists or updates tracker credentials for a user.
func (d *DB) UpsertTrackerAuth(ctx context.Context, t *model.TrackerAuth) error {
	query := `
		INSERT INTO user_tracker_auth (
			id, user_id, tracker, tracker_username, access_token, refresh_token, client_id, client_secret,
			redirect_uri, auth_error, token_type, expires_at, is_enabled, sync_anime, sync_shows, sync_manga,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, tracker) DO UPDATE SET
			tracker_username = excluded.tracker_username,
			access_token = excluded.access_token,
			refresh_token = excluded.refresh_token,
			client_id = CASE WHEN excluded.client_id <> '' THEN excluded.client_id ELSE user_tracker_auth.client_id END,
			client_secret = CASE WHEN excluded.client_secret <> '' THEN excluded.client_secret ELSE user_tracker_auth.client_secret END,
			redirect_uri = CASE WHEN excluded.redirect_uri <> '' THEN excluded.redirect_uri ELSE user_tracker_auth.redirect_uri END,
			auth_error = excluded.auth_error,
			token_type = excluded.token_type,
			expires_at = excluded.expires_at,
			is_enabled = excluded.is_enabled,
			sync_anime = excluded.sync_anime,
			sync_shows = excluded.sync_shows,
			sync_manga = excluded.sync_manga,
			updated_at = excluded.updated_at
	`
	now := time.Now().UTC()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	_, err := d.db.ExecContext(ctx, query,
		t.ID, t.UserID, t.Tracker, t.TrackerUsername, t.AccessToken, t.RefreshToken, t.ClientID, t.ClientSecret,
		t.RedirectURI, t.AuthError, t.TokenType, t.ExpiresAt, b2i(t.IsEnabled), b2i(t.SyncAnime), b2i(t.SyncShows), b2i(t.SyncManga),
		t.CreatedAt, t.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: upsert tracker auth: %w", err)
	}
	return nil
}

// UpdateTrackerAuthError records or clears the latest OAuth refresh/verification error for a tracker.
func (d *DB) UpdateTrackerAuthError(ctx context.Context, userID, tracker, authError string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE user_tracker_auth SET auth_error = ?, updated_at = ? WHERE user_id = ? AND tracker = ?`,
		authError, time.Now().UTC(), userID, tracker)
	if err != nil {
		return fmt.Errorf("dango: update tracker auth error: %w", err)
	}
	return nil
}

// DeleteTrackerAuth removes tracker credentials for a user.
func (d *DB) DeleteTrackerAuth(ctx context.Context, userID, tracker string) error {
	query := `DELETE FROM user_tracker_auth WHERE user_id = ? AND tracker = ?`
	_, err := d.db.ExecContext(ctx, query, userID, tracker)
	if err != nil {
		return fmt.Errorf("dango: delete tracker auth: %w", err)
	}
	return nil
}

// GetSyncSettings returns the automation rules for a given user, or defaults.
func (d *DB) GetSyncSettings(ctx context.Context, userID string) (*model.SyncSettings, error) {
	query := `
		SELECT user_id, auto_complete, auto_rewatch, auto_resume_abandoned,
		       allow_rollback, mirror_series_in_anime, cache_posters_on_disk,
		       backfill_previous_episodes, trakt_episode_suggestions, updated_at
		FROM user_sync_settings
		WHERE user_id = ?
	`
	s := &model.SyncSettings{
		UserID:              userID,
		AutoComplete:        true,
		AutoRewatch:         true,
		AutoResumeAbandoned: true,
		AllowRollback:       false,
		MirrorSeriesInAnime: false,
		CachePostersOnDisk:  true,
		UpdatedAt:           time.Now().UTC(),
	}

	var autoComp, autoRe, autoRes, rollback, mirror, cache, backfill, traktEpisodeSuggestions int
	err := d.db.QueryRowContext(ctx, query, userID).Scan(
		&s.UserID, &autoComp, &autoRe, &autoRes, &rollback, &mirror, &cache, &backfill, &traktEpisodeSuggestions, &s.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get sync settings: %w", err)
	}

	s.AutoComplete = autoComp == 1
	s.AutoRewatch = autoRe == 1
	s.AutoResumeAbandoned = autoRes == 1
	s.AllowRollback = rollback == 1
	s.MirrorSeriesInAnime = mirror == 1
	s.CachePostersOnDisk = cache == 1
	s.BackfillPreviousEpisodes = backfill == 1
	s.TraktEpisodeSuggestions = traktEpisodeSuggestions == 1
	return s, nil
}

// UpsertSyncSettings persists sync settings for a user.
func (d *DB) UpsertSyncSettings(ctx context.Context, s *model.SyncSettings) error {
	return upsertSyncSettings(ctx, d.db, s)
}

type syncPreferencesExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func upsertSyncSettings(ctx context.Context, executor syncPreferencesExecutor, s *model.SyncSettings) error {
	query := `
		INSERT INTO user_sync_settings (
			user_id, auto_complete, auto_rewatch, auto_resume_abandoned,
			allow_rollback, mirror_series_in_anime, cache_posters_on_disk,
			backfill_previous_episodes, trakt_episode_suggestions, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			auto_complete = excluded.auto_complete,
			auto_rewatch = excluded.auto_rewatch,
			auto_resume_abandoned = excluded.auto_resume_abandoned,
			allow_rollback = excluded.allow_rollback,
			mirror_series_in_anime = excluded.mirror_series_in_anime,
			cache_posters_on_disk = excluded.cache_posters_on_disk,
			backfill_previous_episodes = excluded.backfill_previous_episodes,
			trakt_episode_suggestions = excluded.trakt_episode_suggestions,
			updated_at = excluded.updated_at
	`
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	s.UpdatedAt = time.Now().UTC()
	_, err := executor.ExecContext(ctx, query,
		s.UserID, b2i(s.AutoComplete), b2i(s.AutoRewatch), b2i(s.AutoResumeAbandoned),
		b2i(s.AllowRollback), b2i(s.MirrorSeriesInAnime), b2i(s.CachePostersOnDisk),
		b2i(s.BackfillPreviousEpisodes), b2i(s.TraktEpisodeSuggestions), s.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("dango: upsert sync settings: %w", err)
	}
	return nil
}

// GetSyncRules retrieves the media filtering and exclusion rules for a user.
func (d *DB) GetSyncRules(ctx context.Context, userID string) (*model.SyncRules, error) {
	val, err := d.GetSetting(ctx, "sync_rules_"+userID)
	if err != nil || val == "" {
		return &model.SyncRules{
			UserRating:              true,
			RatingRequiresCompleted: true,
			StartedAt:               true,
			FinishedAt:              true,
			Repeats:                 true,
			ScrobbleThreshold:       0.85,
			ExcludedCollections:     []string{},
			ExcludedTags:            []string{},
			ExcludedGenres:          []string{},
			SearchFallbackThreshold: 85,
			NovelCatalogLookup:      true,
		}, nil
	}
	var rules model.SyncRules
	if err := json.Unmarshal([]byte(val), &rules); err != nil {
		return &model.SyncRules{
			UserRating:              true,
			RatingRequiresCompleted: true,
			StartedAt:               true,
			FinishedAt:              true,
			Repeats:                 true,
			ScrobbleThreshold:       0.85,
			ExcludedCollections:     []string{},
			ExcludedTags:            []string{},
			ExcludedGenres:          []string{},
			SearchFallbackThreshold: 85,
			NovelCatalogLookup:      true,
		}, nil
	}
	var stored map[string]json.RawMessage
	_ = json.Unmarshal([]byte(val), &stored)
	if _, exists := stored["rule_user_rating"]; !exists {
		rules.UserRating = true
	}
	if _, exists := stored["rule_rating_requires_completed"]; !exists {
		rules.RatingRequiresCompleted = true
	}
	if _, exists := stored["rule_started_at"]; !exists {
		rules.StartedAt = true
	}
	if _, exists := stored["rule_finished_at"]; !exists {
		rules.FinishedAt = true
	}
	if _, exists := stored["rule_repeats"]; !exists {
		rules.Repeats = true
	}
	if rules.ScrobbleThreshold <= 0 || rules.ScrobbleThreshold > 1 {
		rules.ScrobbleThreshold = 0.85
	}
	if _, exists := stored["search_fallback_threshold"]; !exists {
		rules.SearchFallbackThreshold = 85
	}
	if _, exists := stored["novel_catalog_lookup"]; !exists {
		rules.NovelCatalogLookup = true
	}
	return &rules, nil
}

// SaveSyncRules saves the media filtering and exclusion rules for a user.
func (d *DB) SaveSyncRules(ctx context.Context, userID string, rules *model.SyncRules) error {
	if rules == nil {
		return nil
	}
	bytes, err := json.Marshal(rules)
	if err != nil {
		return fmt.Errorf("dango: marshal sync rules: %w", err)
	}
	return d.SetSetting(ctx, "sync_rules_"+userID, string(bytes))
}

// GetSetting retrieves a configuration value from system_settings.
func (d *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var val string
	err := d.db.QueryRowContext(ctx, "SELECT value FROM system_settings WHERE key = ?", key).Scan(&val)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("dango: get setting %q: %w", key, err)
	}
	return val, nil
}

// SetSetting stores or updates a configuration value in system_settings.
func (d *DB) SetSetting(ctx context.Context, key, val string) error {
	query := `
		INSERT INTO system_settings (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`
	now := time.Now().UTC()
	_, err := d.db.ExecContext(ctx, query, key, val, now)
	if err != nil {
		return fmt.Errorf("dango: set setting %q: %w", key, err)
	}
	return nil
}
