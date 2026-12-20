package silo

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	silosdk "github.com/dango-service/go-silo"
)

var _ contracts.WatchlistReader = (*Connection)(nil)

const maxWatchlistCursorBytes = 128 << 10

type personalListCursor struct {
	Version int    `json:"v"`
	Scope   string `json:"scope"`
	List    string `json:"list"`
	Native  string `json:"cursor,omitempty"`
}

// Playback library choices do not scope a personal list of titles that may not
// exist in any library. Only the source account/profile binding scopes it.
func (c *Connection) watchlistSignature() string {
	raw, _ := json.Marshal([]string{"silo-watchlist-v1", c.binding.ServerURL, c.binding.UserID, c.binding.ConnectionID, c.binding.ProfileID})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (c *Connection) ReadWatchlist(ctx context.Context, req contracts.WatchlistRequest) (contracts.WatchlistPage, error) {
	var result contracts.WatchlistPage
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if c.binding.ProfileID == "" || c.binding.UserID == "" || c.binding.ConnectionID == "" {
		return result, fmt.Errorf("%w: Silo watchlist requires an explicit source profile", contracts.ErrPermanentConfig)
	}
	if req.Limit < 1 || req.Limit > 200 {
		return result, fmt.Errorf("Silo watchlist limit must be between 1 and 200")
	}
	state := personalListCursor{Version: 1, Scope: c.watchlistSignature(), List: "available"}
	if req.Cursor != "" {
		if len(req.Cursor) > maxWatchlistCursorBytes {
			return result, fmt.Errorf("Silo watchlist cursor exceeds its budget")
		}
		raw, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		if err != nil || json.Unmarshal(raw, &state) != nil || state.Version != 1 || state.Scope != c.watchlistSignature() || (state.List != "available" && state.List != "external") || len(state.Native) > 16<<10 {
			return result, fmt.Errorf("Silo watchlist cursor is invalid or belongs to another source profile")
		}
	}
	capability, err := c.client.Lists.Capabilities(ctx)
	if err != nil {
		result.IncompleteCoverage = true
		return result, watchlistReadError(err)
	}
	if capability.State != "available" {
		return result, fmt.Errorf("%w: Silo personal lists are %s", contracts.ErrNotSupported, capability.State)
	}
	if !capability.Allowed {
		return result, fmt.Errorf("%w: Silo profile is not allowed to read personal lists", contracts.ErrPermanentConfig)
	}
	// MembershipSupported describes per-item membership endpoints. Listing a
	// watchlist does not require those endpoints and must not be gated on it.
	nativeReq := silosdk.ListRequest{Cursor: state.Native, Limit: req.Limit}
	var nativePage silosdk.Page
	if state.List == "available" {
		page, err := c.client.Lists.ListWatchlist(ctx, nativeReq)
		if err != nil {
			result.IncompleteCoverage = true
			return result, watchlistReadError(err)
		}
		nativePage = page.Page
		for _, item := range page.Items {
			if err := ctx.Err(); err != nil {
				result.IncompleteCoverage = true
				return result, err
			}
			entry, include, err := normalizeAvailableWatchlist(item)
			if err != nil {
				result.IncompleteCoverage = true
				return result, err
			}
			if include {
				result.Entries = append(result.Entries, entry)
			} else {
				result.SkippedEntries++
			}
		}
	} else {
		page, err := c.client.Lists.ListWatchlistTitles(ctx, nativeReq)
		if err != nil {
			result.IncompleteCoverage = true
			return result, watchlistReadError(err)
		}
		nativePage = page.Page
		for _, item := range page.Items {
			if err := ctx.Err(); err != nil {
				result.IncompleteCoverage = true
				return result, err
			}
			entry, err := normalizeExternalWatchlist(item)
			if err != nil {
				result.IncompleteCoverage = true
				return result, err
			}
			result.Entries = append(result.Entries, entry)
		}
	}
	if nativePage.HasMore {
		if len(nativePage.NextCursor) > 16<<10 {
			result.IncompleteCoverage = true
			return result, fmt.Errorf("Silo native watchlist cursor exceeds its budget")
		}
		state.Native = nativePage.NextCursor
		result.HasMore = true
	} else if state.List == "available" {
		// Even an empty available list must be followed by the external list.
		state.List = "external"
		state.Native = ""
		result.HasMore = true
	}
	if result.HasMore {
		raw, _ := json.Marshal(state)
		result.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
		if len(result.NextCursor) > maxWatchlistCursorBytes {
			result.IncompleteCoverage = true
			return result, fmt.Errorf("Silo watchlist cursor exceeds its budget")
		}
	}
	return result, nil
}

func watchlistReadError(err error) error {
	var status *silosdk.HTTPError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case 401, 403:
			return NormalizeReadError(err)
		case 404, 501:
			return fmt.Errorf("%w: Silo watchlist: %w", contracts.ErrNotSupported, NormalizeReadError(err))
		case 429:
			return NormalizeReadError(err)
		}
	}
	return fmt.Errorf("Silo watchlist read failed: %w", NormalizeReadError(err))
}

func normalizeAvailableWatchlist(item silosdk.WatchlistItem) (contracts.WatchlistEntry, bool, error) {
	var entry contracts.WatchlistEntry
	switch item.Type {
	case "movie":
		entry.MediaType = contracts.MediaTypeMovie
	case "series":
		entry.MediaType = contracts.MediaTypeShow
	default:
		return entry, false, nil
	}
	if item.UserState != nil && item.UserState.InWatchlist != nil && !*item.UserState.InWatchlist {
		return entry, false, nil
	}
	if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Title) == "" {
		return entry, false, fmt.Errorf("Silo watchlist card is missing its native identity or title")
	}
	entry.SourceItemID = item.ID
	entry.SourceEntryID = "silo:watchlist:available:" + url.PathEscape(item.ID)
	entry.Title = item.Title
	entry.Year = item.Year
	entry.PosterURL = strings.TrimSpace(item.Poster)
	entry.CatalogScope = contracts.WatchlistCatalogAvailable
	entry.State = contracts.WatchlistActive
	entry.Genres = append([]string(nil), item.Genres...)
	entry.Tags = append([]string(nil), item.Keywords...)
	for _, id := range []contracts.WatchlistIdentifier{{Provider: "tvdb", ID: item.TVDB}, {Provider: "tmdb", ID: item.TMDB}, {Provider: "imdb", ID: item.IMDB}} {
		value := strings.TrimSpace(id.ID)
		if value == "" {
			continue
		}
		if id.Provider == "imdb" {
			value = strings.ToLower(value)
			if !strings.HasPrefix(value, "tt") {
				return entry, false, fmt.Errorf("Silo watchlist has an invalid IMDb identity")
			}
			if number, err := strconv.ParseUint(strings.TrimPrefix(value, "tt"), 10, 64); err != nil || number == 0 {
				return entry, false, fmt.Errorf("Silo watchlist has an invalid IMDb identity")
			}
		} else {
			number, err := strconv.ParseUint(value, 10, 63)
			if err != nil || number == 0 {
				return entry, false, fmt.Errorf("Silo watchlist has an invalid %s identity", id.Provider)
			}
			value = strconv.FormatUint(number, 10)
		}
		entry.ProviderIDs = append(entry.ProviderIDs, contracts.WatchlistIdentifier{Provider: id.Provider, ID: value})
	}
	if item.MetadataStatus != "matched" || len(entry.ProviderIDs) == 0 {
		entry.State = contracts.WatchlistNeedsReview
	}
	if item.PositionSeconds != nil {
		if *item.PositionSeconds < 0 {
			return entry, false, fmt.Errorf("Silo watchlist has invalid playback position")
		}
		entry.HasPlayback = *item.PositionSeconds > 0
	}
	if item.UserState != nil {
		if item.UserState.Played != nil && *item.UserState.Played {
			entry.HasPlayback = true
		}
		if item.UserState.WatchedCount != nil {
			if *item.UserState.WatchedCount < 0 {
				return entry, false, fmt.Errorf("Silo watchlist has invalid watched count")
			}
			entry.HasPlayback = entry.HasPlayback || *item.UserState.WatchedCount > 0
		}
	}
	// CatalogAddedAt is not a membership date; library membership is not present
	// on the card. Leave AddedAt and LibraryIDs unknown rather than inferring them.
	return entry, true, nil
}

func normalizeExternalWatchlist(item silosdk.WatchlistTitle) (contracts.WatchlistEntry, error) {
	entry := contracts.WatchlistEntry{Title: item.Title, Year: item.Year, CatalogScope: contracts.WatchlistCatalogExternal, State: contracts.WatchlistActive}
	switch item.MediaType {
	case "movie":
		entry.MediaType = contracts.MediaTypeMovie
	case "series":
		entry.MediaType = contracts.MediaTypeShow
	default:
		return entry, fmt.Errorf("Silo external watchlist has an invalid media namespace")
	}
	if item.TMDB <= 0 || strings.TrimSpace(item.Title) == "" {
		return entry, fmt.Errorf("Silo external watchlist is missing its typed identity")
	}
	entry.SourceEntryID = "silo:watchlist:external:" + item.MediaType + ":" + strconv.FormatInt(item.TMDB, 10)
	entry.PosterURL = strings.TrimSpace(item.PosterPath)
	entry.ProviderIDs = []contracts.WatchlistIdentifier{{Provider: "tmdb", ID: strconv.FormatInt(item.TMDB, 10)}}
	added, err := time.Parse(time.RFC3339Nano, item.AddedAt)
	if err != nil || added.IsZero() {
		return entry, fmt.Errorf("Silo external watchlist has an invalid membership date")
	}
	added = added.UTC()
	entry.AddedAt = &added
	switch item.Status {
	case "needs_review":
		entry.State = contracts.WatchlistNeedsReview
	case "removed":
		entry.State = contracts.WatchlistRemoved
	}
	return entry, nil
}
