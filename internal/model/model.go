package model

import (
	"strings"
	"time"
)

// User represents an authenticated account within the Dango instance.
type User struct {
	ID                 string    `json:"id"`
	Username           string    `json:"username"`
	DisplayName        string    `json:"display_name"`
	PasswordHash       string    `json:"-"`
	Role               string    `json:"role"` // 'admin' or 'member'
	PlexUser           string    `json:"plex_user"`
	Enabled            bool      `json:"enabled"`
	MustChangePassword bool      `json:"must_change_password"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// UserSession represents an active web session cookie.
type UserSession struct {
	TokenHash string    `json:"-"`
	UserID    string    `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// MediaConnection holds server credentials for Plex or Jellyfin.
type MediaConnection struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id"`
	ServerType     string    `json:"server_type"` // 'plex' or 'jellyfin'
	ServerName     string    `json:"server_name"`
	ServerURL      string    `json:"server_url"`
	ServerToken    string    `json:"-"`
	RemoteUserID   string    `json:"remote_user_id"`
	RemoteUsername string    `json:"remote_username"`
	WebhookSecret  string    `json:"webhook_secret"`
	AllowedLibs    string    `json:"allowed_libs"` // JSON array
	IsActive       bool      `json:"is_active"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// TrackerAuth holds OAuth / API credentials for third-party trackers.
type TrackerAuth struct {
	ID              string     `json:"id"`
	UserID          string     `json:"user_id"`
	Tracker         string     `json:"tracker"` // 'anilist', 'myanimelist', 'trakt', 'simkl'
	TrackerUsername string     `json:"tracker_username"`
	AccessToken     string     `json:"-"`
	RefreshToken    string     `json:"-"`
	ClientID        string     `json:"client_id,omitempty"`
	ClientSecret    string     `json:"-"`
	RedirectURI     string     `json:"redirect_uri,omitempty"`
	AuthError       string     `json:"auth_error,omitempty"`
	TokenType       string     `json:"token_type"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	IsEnabled       bool       `json:"is_enabled"`
	SyncAnime       bool       `json:"sync_anime"`
	SyncShows       bool       `json:"sync_shows"`
	SyncManga       bool       `json:"sync_manga"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// SyncSettings stores per-user scrobbler automation preferences.
type SyncSettings struct {
	UserID                   string    `json:"user_id"`
	AutoComplete             bool      `json:"auto_complete"`
	AutoRewatch              bool      `json:"auto_rewatch"`
	AutoResumeAbandoned      bool      `json:"auto_resume_abandoned"`
	AllowRollback            bool      `json:"allow_rollback"`
	MirrorSeriesInAnime      bool      `json:"mirror_series_in_anime"`
	CachePostersOnDisk       bool      `json:"cache_posters_on_disk"`
	BackfillPreviousEpisodes bool      `json:"backfill_previous_episodes"`
	TraktEpisodeSuggestions  bool      `json:"trakt_episode_suggestions"`
	UpdatedAt                time.Time `json:"updated_at"`
}

// SyncRules stores filtering and ignore settings for media ingestion.
type SyncRules struct {
	Progress                *bool    `json:"rule_progress,omitempty"`
	Status                  *bool    `json:"rule_status,omitempty"`
	WatchlistSync           *bool    `json:"watchlist_sync,omitempty"`
	UserRating              bool     `json:"rule_user_rating"`
	RatingRequiresCompleted bool     `json:"rule_rating_requires_completed"`
	StartedAt               bool     `json:"rule_started_at"`
	FinishedAt              bool     `json:"rule_finished_at"`
	UpdateDatesOnRewatch    bool     `json:"rule_update_dates_on_rewatch"`
	UpdateDatesOnReread     bool     `json:"rule_update_dates_on_reread"`
	Repeats                 bool     `json:"rule_repeats"`
	ScrobbleThreshold       float64  `json:"scrobble_threshold"`
	ExcludedCollections     []string `json:"excluded_collections"`
	ExcludedTags            []string `json:"excluded_tags"`
	ExcludedGenres          []string `json:"excluded_genres"`
	SearchFallbackThreshold int      `json:"search_fallback_threshold"`
	NovelCatalogLookup      bool     `json:"novel_catalog_lookup"`
	NovelSkipMissingReview  bool     `json:"novel_skip_missing_review"`
	PrivateAdultAnime       bool     `json:"private_adult_anime"`
	PrivateAdultReading     bool     `json:"private_adult_reading"`
}

// Unspecified field switches preserve synchronization for existing installations.
func (r SyncRules) ProgressEnabled() bool { return r.Progress == nil || *r.Progress }
func (r SyncRules) StatusEnabled() bool   { return r.Status == nil || *r.Status }

// IsReadingMediaType covers progress measured in chapters rather than video episodes.
func IsReadingMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return true
	}
	return false
}

const DirectVideoKeyPrefix = "api-video-v1:"

const DirectVideoOccurrencePrefix = DirectVideoKeyPrefix + "occ:"

// OutboxItem represents a transactional sync task queued for tracker dispatch.
type ReadingInput struct {
	Source       string     `json:"source"`
	Chapter      int        `json:"chapter"`
	Scheme       string     `json:"chapter_scheme"`
	Volume       *int       `json:"volume,omitempty"`
	VolumeSource string     `json:"volume_source"`
	ReadAt       *time.Time `json:"read_at,omitempty"`
}

type OutboxItem struct {
	ReadingInput            *ReadingInput `json:"-"`
	VideoFormat             string        `json:"video_format,omitempty"`
	SourceCategory          string        `json:"-"`
	OccurrenceWorkID        string        `json:"-"`
	OccurrenceReceivedAt    time.Time     `json:"-"`
	ID                      string        `json:"id"`
	IdempotencyKey          string        `json:"idempotency_key"`
	UserID                  string        `json:"user_id"`
	Tracker                 string        `json:"tracker"`
	MediaType               string        `json:"media_type"` // 'anime', 'show', 'manga', 'novel'
	MediaItemID             string        `json:"media_item_id"`
	TargetMediaID           string        `json:"target_media_id,omitempty"`
	SeriesTitle             string        `json:"series_title"`
	Year                    int           `json:"year,omitempty"`
	SeasonNumber            int           `json:"season_number"`
	EpisodeNumber           int           `json:"episode_number"`
	CompletionCheckRequired bool          `json:"completion_check_required,omitempty"`
	SeasonFullyWatched      bool          `json:"season_fully_watched,omitempty"`
	VolumeNumber            *int          `json:"volume_number,omitempty"`
	Status                  string        `json:"status"` // 'pending', 'processing', 'completed', 'dead'
	RetryCount              int           `json:"retry_count"`
	MaxRetries              int           `json:"max_retries"`
	LastError               *string       `json:"last_error,omitempty"`
	NextRetryAt             *time.Time    `json:"next_retry_at,omitempty"`
	CreatedAt               time.Time     `json:"created_at"`
	UpdatedAt               time.Time     `json:"updated_at"`
}

// LibraryEntry stores synchronized media catalog items.
type LibraryEntry struct {
	SourceVideoFormat string     `json:"-"`
	ID                string     `json:"id"`
	UserID            string     `json:"user_id"`
	MediaType         string     `json:"media_type"`
	LibraryCategory   string     `json:"library_category,omitempty"`
	Title             string     `json:"title"`
	OriginalTitle     string     `json:"original_title"`
	Year              *int       `json:"year,omitempty"`
	PosterURL         string     `json:"poster_url"`
	PosterLocalPath   string     `json:"poster_local_path"`
	TotalEpisodes     int        `json:"total_episodes"`
	TotalVolumes      *int       `json:"total_volumes,omitempty"`
	Progress          int        `json:"progress"`
	Status            string     `json:"status"`          // 'PLANNING', 'CURRENT', 'REPEATING', 'COMPLETED', 'PAUSED', 'DROPPED'
	Score             *float64   `json:"score,omitempty"` // 0..10, with one decimal; nil means unrated.
	StartedAt         *string    `json:"started_at,omitempty"`
	FinishedAt        *string    `json:"finished_at,omitempty"`
	Repeats           int        `json:"repeats"`
	Rewatching        bool       `json:"rewatching"`
	TVDBID            *string    `json:"tvdb_id,omitempty"`
	TMDBID            *string    `json:"tmdb_id,omitempty"`
	IMDBID            *string    `json:"imdb_id,omitempty"`
	AniListID         *int       `json:"anilist_id,omitempty"`
	MALID             *int       `json:"mal_id,omitempty"`
	LastWatchedAt     *time.Time `json:"last_watched_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// RatingChange carries an independent score update without changing progress.
type RatingChange struct {
	Score            float64 `json:"score"`
	RequireCompleted bool    `json:"require_completed"`
}

// ObservationScanMetadata carries transient reader-extracted metadata (exclusions,
// series vs episode provider IDs, library ancestry, session state) from a
// LibraryConnection scan into the core policy orchestrator without altering DB storage.
type ObservationScanMetadata struct {
	SourceMediaType     string            `json:"source_media_type,omitempty"`
	OriginKind          string            `json:"origin_kind,omitempty"` // "session", "history", "manual", "webhook"
	ExternalItemID      string            `json:"external_item_id,omitempty"`
	EpisodeTitle        string            `json:"episode_title,omitempty"`
	OriginalSeriesTitle string            `json:"original_series_title,omitempty"`
	SeriesKey           string            `json:"series_key,omitempty"`
	LibraryID           string            `json:"library_id,omitempty"`
	LibraryTitle        string            `json:"library_title,omitempty"`
	PosterURL           string            `json:"poster_url,omitempty"`
	Genres              []string          `json:"genres,omitempty"`
	Tags                []string          `json:"tags,omitempty"`
	Collections         []string          `json:"collections,omitempty"`
	SeriesProviderIDs   map[string]string `json:"series_provider_ids,omitempty"`
	EpisodeProviderIDs  map[string]string `json:"episode_provider_ids,omitempty"`
	PlayedPercentage    float64           `json:"played_percentage,omitempty"`
	ViewOffset          int64             `json:"view_offset,omitempty"`
	Duration            int64             `json:"duration,omitempty"`
	PlayCount           int               `json:"play_count,omitempty"`
	Completed           bool              `json:"completed,omitempty"`
	PlayerState         string            `json:"player_state,omitempty"`
	SessionID           string            `json:"session_id,omitempty"`
	SeasonFullyWatched  bool              `json:"season_fully_watched,omitempty"`
	MetadataVerified    bool              `json:"metadata_verified,omitempty"`
	MetadataError       string            `json:"metadata_error,omitempty"`
}

// PlaybackObservation preserves the source occurrence instead of using the
// queue processing time as a watched date or a new viewing cycle.
type PlaybackObservation struct {
	SourceKey     string                   `json:"source_key"`
	WatchedAt     *time.Time               `json:"watched_at,omitempty"`
	Historical    bool                     `json:"historical"`
	MediaType     string                   `json:"media_type,omitempty"`
	MediaItemID   string                   `json:"media_item_id,omitempty"`
	SeriesTitle   string                   `json:"series_title,omitempty"`
	Year          int                      `json:"year,omitempty"`
	SeasonNumber  int                      `json:"season_number,omitempty"`
	EpisodeNumber int                      `json:"episode_number,omitempty"`
	ScanMeta      *ObservationScanMetadata `json:"scan_meta,omitempty"`
}

// PlaybackCursor identifies the last reserved occurrence for one native target.
type PlaybackCursor struct {
	EventID   string     `json:"event_id"`
	SourceKey string     `json:"source_key"`
	WatchedAt *time.Time `json:"watched_at,omitempty"`
}

// PlaybackPlan contains absolute values. Pointer fields are a write mask:
// nil preserves the remote field; an empty date explicitly clears it.
type PlaybackPlan struct {
	SkipReason   string  `json:"skip_reason,omitempty"`
	Volume       *int    `json:"volume,omitempty"`
	SkipProgress bool    `json:"skip_progress,omitempty"`
	SkipStatus   bool    `json:"skip_status,omitempty"`
	Status       string  `json:"status"`
	Progress     int     `json:"progress"`
	StartedAt    *string `json:"started_at,omitempty"`
	FinishedAt   *string `json:"finished_at,omitempty"`
	Repeats      *int    `json:"repeats,omitempty"`
	Rewatching   *bool   `json:"rewatching,omitempty"`
	Skip         bool    `json:"skip"`
	NewCycle     bool    `json:"new_cycle"`
}

// OverrideBlock represents a single source-to-target or skip episode mapping block
// inside a multi-block OverrideRule.
type OverrideBlock struct {
	SrcExpr      string `json:"src_expr"`
	Action       string `json:"action,omitempty"`        // 'map' (default) or 'skip'
	TargetID     string `json:"target_id,omitempty"`     // optional override ID for this block (e.g. separate OVA/movie entry)
	TargetSeason *int   `json:"target_season,omitempty"` // optional destination season for this block
	TargetExpr   string `json:"target_expr,omitempty"`   // AniBridge-compatible expr ('1-', '25-28', '1|5', '1-4|-4', '1,3,5')
}

// OverrideRule represents a manual mapping rule between media servers and trackers.
type OverrideRule struct {
	ID             string          `json:"id"`
	UserID         string          `json:"user_id"`
	SourceTitle    string          `json:"source_title,omitempty"`
	SourceProvider string          `json:"source_provider"` // 'plex', 'jellyfin', 'tvdb', 'tmdb', 'title', etc.
	SourceID       string          `json:"source_id"`
	SourceScope    string          `json:"source_scope"`
	TargetProvider string          `json:"target_provider"` // 'anilist', 'mal', 'trakt', 'simkl', or '*' (skip all)
	TargetID       string          `json:"target_id"`
	Action         string          `json:"action,omitempty"` // 'map' (default) or 'skip'
	SrcStart       int             `json:"src_start"`
	SrcEnd         int             `json:"src_end"`
	TargetRange    string          `json:"target_range"`
	Blocks         []OverrideBlock `json:"blocks,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// AutomaticIdentity represents a cached automatic catalog identity resolution
// kept separate from manual user_overrides.
type AutomaticIdentity struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id"`
	SourceTitle    string    `json:"source_title,omitempty"`
	SourceProvider string    `json:"source_provider"`
	SourceID       string    `json:"source_id"`
	MediaType      string    `json:"media_type"`
	SourceSeason   int       `json:"source_season"`
	TargetProvider string    `json:"target_provider"`
	TargetID       string    `json:"target_id"`
	SrcStart       int       `json:"src_start"`
	SrcEnd         int       `json:"src_end"`
	CreatedAt      time.Time `json:"created_at"`
}

// ReviewItem represents an ambiguous match candidate requiring manual user resolution.
type ReviewItem struct {
	ID                        string    `json:"id"`
	UserID                    string    `json:"user_id"`
	Username                  string    `json:"username,omitempty"`
	SeriesTitle               string    `json:"series_title"`
	SourceProvider            string    `json:"source_provider"`
	SourceID                  string    `json:"source_id"`
	SourceScope               string    `json:"source_scope"`
	Season                    int       `json:"season"`
	Episode                   int       `json:"episode"`
	TargetProvider            string    `json:"target_provider"`
	TargetID                  string    `json:"target_id"`
	CandidateTargetID         string    `json:"candidate_target_id"`
	TargetTitle               string    `json:"target_title"`
	CandidateTitle            string    `json:"candidate_title"`
	CandidateYear             int       `json:"candidate_year"`
	ProposedSrcRange          string    `json:"proposed_src_range"`
	ProposedTargetRange       string    `json:"proposed_target_range"`
	TargetRange               string    `json:"target_range"`
	Confidence                float64   `json:"confidence"`
	Status                    string    `json:"status"` // 'pending', 'approved', 'rejected'
	CreatedAt                 time.Time `json:"created_at"`
	CatalogEpisodes           *int      `json:"catalog_episodes,omitempty"`
	CatalogStatus             string    `json:"catalog_status,omitempty"`
	EpisodeSuggestionsEnabled bool      `json:"episode_suggestions_enabled,omitempty"`
	SuggestionReviewCount     int       `json:"suggestion_review_count,omitempty"`
}

// UserToken represents a personal API access token for third-party scrobble tools and manga readers.
type UserToken struct {
	TokenHash   string     `json:"token_hash"`
	UserID      string     `json:"user_id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"token_prefix"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}
