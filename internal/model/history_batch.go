package model

import "time"

// HistoryEpisode preserves one observed source episode and its own watched
// date. A nil date means that the source only proves the played state.
type HistoryEpisode struct {
	Season    int        `json:"season"`
	Number    int        `json:"number"`
	WatchedAt *time.Time `json:"watched_at,omitempty"`
	SourceKey string     `json:"source_key,omitempty"`
}
