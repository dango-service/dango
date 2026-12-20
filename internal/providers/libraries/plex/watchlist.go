package plex

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dango-service/dango/internal/providers/contracts"
	plexsdk "github.com/dango-service/go-plex"
)

var _ contracts.WatchlistReader = (*Connection)(nil)

// NormalizeWatchlistEntry retains conflicting identifiers for domain review.
// A cloud watchlist card does not establish membership in a local PMS library.
func NormalizeWatchlistEntry(item plexsdk.MetadataItem) contracts.WatchlistEntry {
	key := item.Guid
	if key == "" {
		key = item.RatingKey.String()
	}
	entry := contracts.WatchlistEntry{SourceEntryID: key, SourceItemID: item.RatingKey.String(), MediaType: contracts.MediaType(item.Type), Title: item.Title, Year: item.Year,
		CatalogScope: contracts.WatchlistCatalogUnknown, HasPlayback: item.ViewCount > 0 || item.ViewOffset > 0 || item.LastViewedAt > 0, Genres: item.GenreNames(), Tags: item.TagNames(), Collections: item.CollectionNames()}
	guids := append([]plexsdk.Guid(nil), item.Guids...)
	guids = append(guids, plexsdk.Guid{ID: item.Guid})
	for _, guid := range guids {
		provider := strings.ToLower(guid.Scheme())
		if provider == "myanimelist" {
			provider = "mal"
		}
		switch provider {
		case "tvdb", "tmdb", "anidb", "imdb", "anilist", "mal", "simkl":
			entry.ProviderIDs = append(entry.ProviderIDs, contracts.WatchlistIdentifier{Provider: provider, ID: guid.Value()})
		}
	}
	// Match the legacy external-ID fallback without promoting an ancestor's
	// different identity over an ID carried by the watchlist card itself.
	for _, guid := range []plexsdk.Guid{{ID: item.ParentGuid}, {ID: item.GrandparentGuid}} {
		provider := strings.ToLower(guid.Scheme())
		switch provider {
		case "tvdb", "tmdb", "anidb", "imdb":
			found := false
			for _, known := range entry.ProviderIDs {
				if known.Provider == provider {
					found = true
					break
				}
			}
			if !found {
				entry.ProviderIDs = append(entry.ProviderIDs, contracts.WatchlistIdentifier{Provider: provider, ID: guid.Value()})
			}
		}
	}
	return entry
}

type watchlistCursor struct {
	Scope  string `json:"scope"`
	Offset int    `json:"offset"`
}

func (c *Connection) ReadWatchlist(ctx context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
	var result contracts.WatchlistPage
	// The account/profile proof is performed by the binding owner before opening
	// this reader, just as for other Plex account-scoped operations. A PMS token
	// must never be assumed to own the selected Home profile's cloud watchlist.
	if !c.binding.ManualProfileMatches || (len(c.binding.ProfileAliases) == 0 && len(c.binding.ProfileAccountIDs) == 0) {
		return result, fmt.Errorf("%w: verify the selected Plex profile's own account before reading its Watchlist", contracts.ErrPermanentConfig)
	}
	if req.Limit < 1 || req.Limit > 200 {
		return result, fmt.Errorf("Plex Watchlist limit must be between 1 and 200")
	}
	scope, _ := json.Marshal([]any{c.binding.UserID, c.binding.ConnectionID, c.binding.ServerURL, c.binding.ProfileID, c.binding.ProfileAliases, c.binding.ProfileAccountIDs})
	expected := fmt.Sprintf("%x", sha256.Sum256(scope))
	state := watchlistCursor{Scope: expected}
	if req.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		if err != nil || json.Unmarshal(raw, &state) != nil || state.Scope != expected || state.Offset < 0 {
			return result, fmt.Errorf("Plex Watchlist cursor belongs to a different source scope")
		}
	}
	page, err := c.watchlistClient.Watchlist.Get(ctx, state.Offset, req.Limit)
	if err != nil {
		return result, err
	}
	if len(page.Items) == 0 && page.Total > state.Offset {
		return result, fmt.Errorf("Plex returned an incomplete Watchlist page")
	}
	for _, item := range page.Items {
		result.Entries = append(result.Entries, NormalizeWatchlistEntry(item))
	}
	next := state.Offset + len(page.Items)
	if next < state.Offset {
		return result, fmt.Errorf("Plex Watchlist pagination overflow")
	}
	result.HasMore = (page.Total > 0 && next < page.Total) || (page.Total == 0 && len(page.Items) >= req.Limit)
	if result.HasMore {
		state.Offset = next
		raw, _ := json.Marshal(state)
		result.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return result, nil
}
