package contracts

import (
	"context"
	"time"
)

// WatchlistReader is an optional source capability, independent of playback.
// A list expresses planning intent, never watched episodes or a watch date.
type WatchlistReader interface {
	ReadWatchlist(context.Context, WatchlistRequest) (WatchlistPage, error)
}

type WatchlistRequest struct {
	Cursor string
	Limit  int
}

type WatchlistCatalogScope string

const (
	WatchlistCatalogAvailable WatchlistCatalogScope = "available"
	WatchlistCatalogExternal  WatchlistCatalogScope = "external"
	WatchlistCatalogUnknown   WatchlistCatalogScope = "unknown"
)

type WatchlistEntryState string

const (
	WatchlistActive      WatchlistEntryState = "active"
	WatchlistNeedsReview WatchlistEntryState = "needs_review"
	WatchlistRemoved     WatchlistEntryState = "removed"
)

// WatchlistIdentifier preserves repeated IDs so contradictory evidence is not
// silently overwritten while normalizing a provider response into a map.
type WatchlistIdentifier struct {
	Provider string
	ID       string
}

type WatchlistEntry struct {
	SourceEntryID string
	SourceItemID  string
	MediaType     MediaType
	ProviderIDs   []WatchlistIdentifier
	Title         string
	Year          int
	PosterURL     string
	CatalogScope  WatchlistCatalogScope
	State         WatchlistEntryState
	LibraryIDs    []string
	AddedAt       *time.Time
	// HasPlayback is positive evidence; false does not prove an absence of activity.
	HasPlayback bool
	Genres      []string
	Tags        []string
	Collections []string
}

type WatchlistPage struct {
	Entries            []WatchlistEntry
	SkippedEntries     int // Unsupported types or explicitly absent memberships.
	NextCursor         string
	HasMore            bool
	IncompleteCoverage bool
	Warnings           []string
}
