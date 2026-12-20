package model

// WatchlistScope identifies a source account, independently of playback routes.
type WatchlistScope struct {
	UserID, Provider, ConnectionID, ProfileID, ServerURL string
}

type WatchlistPolicy struct {
	ConnectionID string   `json:"connection_id"`
	Enabled      bool     `json:"enabled"`
	AnimeOnly    bool     `json:"anime_only"`
	Trackers     []string `json:"trackers"`
	Revision     int      `json:"revision"`
	ScopeKey     string   `json:"binding_id"`
	ServerURL    string   `json:"-"`
	ProfileID    string   `json:"-"`
}

func WatchlistProfileID(c *MediaConnection, u *User) string {
	if c.RemoteUserID != "" {
		return c.RemoteUserID
	}
	if c.RemoteUsername != "" {
		return c.RemoteUsername
	}
	if c.ServerType == "plex" && u != nil {
		return u.PlexUser
	}
	return ""
}

type CatalogIdentity struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

// Planning destinations must already be resolved and supported by the module.
type WatchlistPlanTarget struct {
	Tracker     string `json:"tracker"`
	TargetID    string `json:"target_id"`
	CatalogType string `json:"catalog_type,omitempty"`
}

type WatchlistImportEntry struct {
	SourceEntryID, SourceItemID, MediaType, Title string
	Year                                          int
	IDs                                           []CatalogIdentity
	State                                         string
	HasPlayback                                   bool
	Payload                                       string // Neutral source evidence, never credentials.
	ReviewReason                                  string
	Targets                                       []WatchlistPlanTarget
	RequestedTrackers                             []string
	Diagnostics                                   []string
}

type WatchlistImportResult struct {
	Checked int  `json:"items_checked"`
	Created int  `json:"local_created"`
	Queued  int  `json:"tasks_queued"`
	Reviews int  `json:"reviews_created"`
	Skipped int  `json:"items_skipped"`
	HasMore bool `json:"has_more"`
}
