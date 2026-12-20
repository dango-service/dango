package silo

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	siloconn "github.com/dango-service/go-silo"
)

type Module struct{ client *http.Client }

func NewModule(client *http.Client) *Module { return &Module{client: client} }
func (m *Module) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "silo", Aliases: []string{"silo-server"}, Role: contracts.RoleLibrary, DisplayName: "Silo", WebsiteURL: "https://siloserver.org", Available: true,
		Description:  "Native Silo v2 playback polling and read-only personal watchlists, scoped to one profile",
		Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeMovie, contracts.MediaTypeShow, contracts.MediaTypeAnime}, AuthFlows: []contracts.AuthFlow{contracts.AuthFlowAPIKey}, SupportsProgress: true, SupportsWatchlist: true}}
}

type Connection struct {
	module    *Module
	binding   contracts.ConnectionBinding
	client    *siloconn.Client
	items     map[string]*siloconn.Item
	libraries map[string]siloconn.Library
	scopes    []string
}
type cursorState struct {
	Scope   string `json:"s"`
	Library int    `json:"l"`
	Cursor  string `json:"c,omitempty"`
}

func (m *Module) OpenConnection(ctx context.Context, b contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	if b.ProfileID == "" || b.ConnectionID == "" || b.UserID == "" {
		return nil, fmt.Errorf("%w: Silo connection and profile identity are required", contracts.ErrPermanentConfig)
	}
	client, err := siloconn.NewClient(b.ServerURL, b.Token, siloconn.WithProfile(b.ProfileID), siloconn.WithHTTPClient(m.client))
	if err != nil {
		return nil, err
	}
	c := &Connection{module: m, binding: b, client: client, items: make(map[string]*siloconn.Item), libraries: make(map[string]siloconn.Library), scopes: slices.Clone(b.Scopes)}
	// A personal watchlist can contain titles absent from every playback library.
	// Empty playback scopes need no library discovery or playback permission.
	if len(b.Scopes) == 0 {
		return c, nil
	}
	libs, err := client.Library.List(ctx)
	if err != nil {
		return nil, NormalizeReadError(err)
	}
	for _, l := range libs {
		c.libraries[l.ID] = l
	}
	slices.Sort(c.scopes)
	c.scopes = slices.Compact(c.scopes)
	for _, id := range c.scopes {
		l, ok := c.libraries[id]
		if !ok || !VideoLibrary(l.Type) {
			return nil, fmt.Errorf("selected Silo library is unavailable or unsupported: %s", id)
		}
	}
	return c, nil
}
func VideoLibrary(kind string) bool                            { return kind == "movies" || kind == "series" || kind == "mixed" }
func (c *Connection) Descriptor() contracts.ProviderDescriptor { return c.module.Describe() }
func (c *Connection) item(ctx context.Context, id string) (*siloconn.Item, error) {
	if v, ok := c.items[id]; ok {
		return v, nil
	}
	v, err := c.client.Catalog.Item(ctx, id)
	if err == nil {
		c.items[id] = v
	}
	return v, NormalizeReadError(err)
}
func (c *Connection) signature() string {
	b, _ := json.Marshal([]any{c.binding.ServerURL, c.binding.UserID, c.binding.ConnectionID, c.binding.ProfileID, c.scopes})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func (c *Connection) ReadObservations(ctx context.Context, req contracts.ScanRequest) (contracts.ObservationPage, error) {
	var page contracts.ObservationPage
	state := cursorState{Scope: c.signature()}
	if req.Cursor != "" {
		b, e := base64.RawURLEncoding.DecodeString(req.Cursor)
		if e != nil {
			return page, fmt.Errorf("invalid Silo cursor")
		}
		if e = json.Unmarshal(b, &state); e != nil || state.Scope != c.signature() || state.Library < 0 || state.Library >= len(c.scopes) {
			return page, fmt.Errorf("Silo cursor does not belong to this connection and library scope")
		}
	}
	if len(c.scopes) == 0 {
		return page, nil
	} // Explicit opt-in: no selected libraries means no synchronization.
	limit := req.Limit
	if limit < 1 || limit > 200 {
		limit = 50
	}
	libraryID := c.scopes[state.Library]
	library := c.libraries[libraryID]
	rows, err := c.client.Playback.CompletedProgress(ctx, libraryID, state.Cursor, limit)
	if err != nil {
		return page, NormalizeReadError(err)
	}
	page.RawPageCount = len(rows.Items)
	for _, row := range rows.Items {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		page.RawPageTokens = append(page.RawPageTokens, row.ItemID+"@"+row.UpdatedAt)
		if !row.Completed {
			continue
		}
		var at *time.Time
		if row.UpdatedAt != "" {
			parsed, e := time.Parse(time.RFC3339Nano, row.UpdatedAt)
			if e != nil || parsed.IsZero() {
				page.IncompleteCoverage = true
				page.CoverageWarnings = append(page.CoverageWarnings, "Invalid Silo progress timestamp for "+row.ItemID)
				continue
			}
			parsed = parsed.UTC()
			at = &parsed
		}
		if at != nil && ((!req.Since.IsZero() && at.Before(req.Since)) || (!req.Until.IsZero() && at.After(req.Until))) {
			continue
		}
		item, e := c.item(ctx, row.ItemID)
		if e != nil {
			return page, e
		}
		if item.Type != "movie" && item.Type != "episode" {
			continue
		}
		parent := item
		if item.Type == "episode" {
			if item.SeriesID == "" {
				return page, fmt.Errorf("Silo episode %s has no parent series", row.ItemID)
			}
			parent, e = c.item(ctx, item.SeriesID)
			if e != nil {
				return page, e
			}
			if parent.Type != "series" {
				return page, fmt.Errorf("Silo episode parent is not a series")
			}
		}
		mediaType := "movie"
		season, episode := 1, 1
		if item.Type == "episode" {
			mediaType = "show"
			if item.Season == nil || *item.Season < 0 || item.Episode == nil || *item.Episode < 1 {
				continue
			}
			season, episode = *item.Season, *item.Episode
		}
		if strings.Contains(strings.ToLower(library.Name), "anime") || siloHasAnimeGenre(parent.Genres) {
			mediaType = "anime"
		}
		ids := map[string]string{"tvdb": parent.TVDB, "tmdb": parent.TMDB, "imdb": parent.IMDB}
		mediaID := "silo:" + parent.ID
		for _, provider := range []string{"tvdb", "tmdb", "imdb"} {
			if id := ids[provider]; id != "" {
				mediaID = provider + ":" + id
				break
			}
		}
		var collections []string
		if req.VerifyExclusions {
			collections, e = c.client.Catalog.Collections(ctx, parent.ID)
			if e != nil {
				return page, NormalizeReadError(e)
			}
		}
		key := "silo:" + c.binding.ConnectionID + ":" + url.QueryEscape(c.binding.ProfileID) + ":" + url.QueryEscape(libraryID) + ":" + url.QueryEscape(item.ID)
		page.Observations = append(page.Observations, model.PlaybackObservation{SourceKey: key, WatchedAt: at, Historical: true, MediaType: mediaType, MediaItemID: mediaID, SeriesTitle: parent.Title, Year: parent.Year, SeasonNumber: season, EpisodeNumber: episode,
			ScanMeta: &model.ObservationScanMetadata{SourceMediaType: item.Type, OriginKind: "history", ExternalItemID: item.ID, EpisodeTitle: item.Title, OriginalSeriesTitle: parent.OriginalTitle, SeriesKey: parent.ID, LibraryID: libraryID, LibraryTitle: library.Name, PosterURL: parent.Poster, Genres: parent.Genres, Tags: parent.Keywords, Collections: collections, SeriesProviderIDs: ids, EpisodeProviderIDs: map[string]string{"tvdb": item.TVDB, "tmdb": item.TMDB, "imdb": item.IMDB}, Completed: true, MetadataVerified: true, PlayCount: 1}})
	}
	if rows.Page.HasMore {
		if rows.Page.NextCursor == "" || rows.Page.NextCursor == state.Cursor {
			return page, fmt.Errorf("Silo returned a stalled progress cursor")
		}
		state.Cursor = rows.Page.NextCursor
		page.HasMore = true
	} else if state.Library+1 < len(c.scopes) {
		state.Library++
		state.Cursor = ""
		page.HasMore = true
	}
	if page.HasMore {
		b, _ := json.Marshal(state)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return page, nil
}

func siloHasAnimeGenre(genres []string) bool {
	for _, g := range genres {
		if strings.EqualFold(strings.TrimSpace(g), "anime") {
			return true
		}
	}
	return false
}

// ParseSource isolates library routing from mutable display names.
func ParseSource(key string) (connection, profile, library string, ok bool) {
	parts := strings.SplitN(key, ":", 5)
	if len(parts) != 5 || parts[0] != "silo" {
		return "", "", "", false
	}
	p, e := url.QueryUnescape(parts[2])
	if e != nil {
		return "", "", "", false
	}
	l, e := url.QueryUnescape(parts[3])
	if e != nil {
		return "", "", "", false
	}
	return parts[1], p, l, true
}
