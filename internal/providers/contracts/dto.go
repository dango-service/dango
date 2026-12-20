package contracts

import (
	"time"

	"github.com/dango-service/dango/internal/model"
)

// AccountBinding represents the binding of a Dango user to a specific provider account and credentials.
type AccountBinding struct {
	UserID       string
	AccountID    string
	Provider     string
	Credentials  map[string]string
	Enabled      bool
	AccessToken  string
	RefreshToken string
	TokenExpiry  *time.Time
	ClientID     string
	ClientSecret string
	RedirectURI  string
	Username     string
}

// ConnectionBinding holds connection parameters for reading observations from a media server.
type ConnectionBinding struct {
	ConnectionID         string
	ServerURL            string
	UserID               string
	ProfileID            string
	ProfileAliases       []string
	ProfileAccountIDs    []int
	ManualProfileMatches bool
	Token                string
	Scopes               []string
}

// SyncRequest conveys an atomic or batched sync payload to be executed against a tracker.
type SyncRequest struct {
	EventID                 string
	IdempotencyKey          string
	UserID                  string
	MediaType               string
	VideoFormat             string
	MediaItemID             string
	SeriesTitle             string
	Year                    int
	SeasonNumber            int
	EpisodeNumber           int
	TargetMediaID           string
	Progress                int
	TotalEpisodes           int
	VolumeNumber            *int
	Private                 bool
	Score                   float64
	HasScore                bool
	ReceivedAt              time.Time
	WatchedAt               time.Time
	HasWatchedAt            bool
	Historical              bool
	SourceKey               string
	Status                  string // e.g. "watching", "completed", "dropped", "paused"
	IsRewatch               bool
	RewatchCount            int
	CompletionCheckRequired bool
	SeasonFullyWatched      bool
	BatchEpisodes           []model.HistoryEpisode
	RawPayload              map[string]any
}

// SyncResultStatus categorizes the discrete outcome of an execution.
type SyncResultStatus string

const (
	SyncApplied      SyncResultStatus = "applied"
	SyncAlreadySatis SyncResultStatus = "satisfied"
	SyncNeedsReview  SyncResultStatus = "needs_review"
	SyncDeferred     SyncResultStatus = "deferred"
	SyncNotSupported SyncResultStatus = "not_supported"
	SyncFailed       SyncResultStatus = "failed"
)

// SyncResult reports the verified consequence of a SyncRequest execution.
type SyncResult struct {
	Status                SyncResultStatus
	RemoteID              string
	RemoteState           *RemoteState
	Message               string
	NeedsReview           bool
	ReviewAlreadyRecorded bool
	ReviewReason          string
	CandidateTitle        string
	ProposedSourceRange   string
	ProposedTargetRange   string
	Confidence            float64
	RetryAfter            time.Duration
}

// RemoteState models the state of an entry on a remote tracker before or after an update.
type RemoteState struct {
	Exists             bool                   `json:"exists"`
	EntryID            int                    `json:"entry_id,omitempty"`
	Status             string                 `json:"status,omitempty"`
	Progress           int                    `json:"progress,omitempty"`
	ProgressSeason     *int                   `json:"progress_season,omitempty"`
	Rating             float64                `json:"rating,omitempty"`
	Score              *float64               `json:"score,omitempty"`
	Volumes            int                    `json:"volumes,omitempty"`
	EpisodeWatched     bool                   `json:"episode_watched,omitempty"`
	Episodes           []model.HistoryEpisode `json:"episodes,omitempty"`
	HistoryIDs         []int64                `json:"history_ids,omitempty"`
	WatchStateComplete bool                   `json:"watch_state_complete,omitempty"`
	StartedAt          *string                `json:"started_at,omitempty"`
	FinishedAt         *string                `json:"finished_at,omitempty"`
	RewatchCount       int                    `json:"rewatch_count,omitempty"`
	Repeats            int                    `json:"repeats,omitempty"`
	Rewatching         bool                   `json:"rewatching,omitempty"`
	PlaybackFields     []string               `json:"playback_fields,omitempty"`
	RawState           map[string]any         `json:"raw_state,omitempty"`
}

// RestoreRequest provides the before/after snapshots necessary to undo a previous remote mutation.
type RestoreRequest struct {
	Confirmation string
	EventID       string
	UserID        string
	TargetMediaID string
	MediaType     string
	VideoFormat   string
	SeasonNumber  int
	EpisodeNumber int
	BeforeState   *RemoteState
	AfterState    *RemoteState
}

// RestoreResult documents the outcome of an Undo restoration attempt.
type RestoreResult struct {
	PreviousState *RemoteState
	Success       bool
	RestoredState *RemoteState
	Message       string
}

// ScanRequest parameters for polling or scanning media library servers.
type ScanRequest struct {
	Trigger               string // "scheduled", "manual", "webhook", "poll"
	LibraryID             string
	Since                 time.Time
	Until                 time.Time
	Cursor                string
	Limit                 int
	RecentHistoryOnly     bool
	IncludeManualSections bool
	IncludeActiveSessions bool
	PlaybackThreshold     float64
	VerifyExclusions      bool
}

// ObservationPage encapsulates extracted playback observations and pagination cursors.
type ObservationPage struct {
	Observations             []model.PlaybackObservation
	RawPageCount             int      // Raw paginated item count before post-filters (e.g. Since/Until/scope)
	RawPageTokens            []string // Deterministic boundary tokens for the raw paginated slice
	NextCursor               string
	HasMore                  bool
	IncompleteCoverage       bool
	CoverageWarnings         []string
	HasActiveProfileSessions bool
	SectionCount             int
	RawHistoryCount          int
	StaleRecords             int
	HistoryUserNamesCount    int
	HistoryAccountIDs        []int
	MatchingIdentityHistory  int
	MatchingIdentityPlayable int
}

// CatalogRecord holds anonymous cross-catalog metadata resolved without user credentials.
type CatalogRecord struct {
	VideoFormat   string   `json:"video_format,omitempty"`
	Provider      string   `json:"provider"`
	ID            string   `json:"id"`
	MediaType     string   `json:"media_type,omitempty"`
	AniListID     int      `json:"anilist_id,omitempty"`
	MALID         int      `json:"mal_id,omitempty"`
	Title         string   `json:"title,omitempty"`
	EnglishTitle  string   `json:"english_title,omitempty"`
	RomajiTitle   string   `json:"romaji_title,omitempty"`
	NativeTitle   string   `json:"native_title,omitempty"`
	Synonyms      []string `json:"synonyms,omitempty"`
	Year          int      `json:"year,omitempty"`
	CoverURLs     []string `json:"cover_urls,omitempty"`
	ReleaseStatus string   `json:"release_status,omitempty"`
	TotalEpisodes int      `json:"total_episodes,omitempty"`
	TotalChapters int      `json:"total_chapters,omitempty"`
	TotalVolumes  int      `json:"total_volumes,omitempty"`
	IsAdult       *bool    `json:"is_adult,omitempty"`
}
