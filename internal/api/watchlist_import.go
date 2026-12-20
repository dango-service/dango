package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

type durableWatchlistPolicy struct {
	Trackers   []string // Empty means local-only, not all enabled trackers.
	PageBudget int
	AnimeOnly  bool
	Revision   int // A runtime policy revision is checked again at page commit.
}

// importDurableWatchlist consumes only the public provider contract. Production
// callers supply an explicitly enabled connection policy and verified reader.
func (s *Server) importDurableWatchlist(ctx context.Context, user *model.User, scope model.WatchlistScope, reader contracts.WatchlistReader, policy durableWatchlistPolicy) (result model.WatchlistImportResult, retErr error) {
	if user == nil || !user.Enabled || scope.UserID != user.ID {
		return result, errors.New("watchlist import requires its enabled owner")
	}
	conn, err := s.db.GetConnectionByID(ctx, scope.ConnectionID, user.ID)
	if err != nil {
		return result, err
	}
	if conn == nil || !conn.IsActive || conn.ServerType != scope.Provider || model.WatchlistProfileID(conn, user) != scope.ProfileID || conn.ServerURL != scope.ServerURL {
		return result, errors.New("watchlist source binding is no longer current")
	}
	if reader == nil {
		return result, errors.New("watchlist reader missing")
	}
	if policy.PageBudget == 0 {
		policy.PageBudget = 50
	}
	if policy.PageBudget < 1 || policy.PageBudget > 200 {
		return result, errors.New("watchlist page budget must be between 1 and 200")
	}
	policy.Trackers = append([]string(nil), policy.Trackers...)
	sort.Strings(policy.Trackers)
	rules, err := s.db.GetSyncRules(ctx, user.ID)
	if err != nil {
		return result, err
	}
	// Rule changes affect which entries may be imported, so restart a partial
	// scan under the new rules. Persisted origin/intent decisions remain stable.
	b, _ := json.Marshal([]any{policy.Trackers, policy.AnimeOnly, policy.Revision, rules})
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(b))
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	scan, err := s.db.BeginWatchlistScan(ctx, scope, fingerprint)
	if err != nil {
		return result, err
	}
	scan.PolicyRevision = policy.Revision
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		if err := s.db.ReleaseWatchlistScan(cleanup, scan); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("release watchlist scan: %w", err))
		}
	}()
	for n := 0; n < policy.PageBudget; n++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		page, err := reader.ReadWatchlist(ctx, contracts.WatchlistRequest{Cursor: scan.Cursor, Limit: 100})
		if err != nil {
			return result, err
		}
		if page.IncompleteCoverage || len(page.Warnings) > 0 {
			return result, errors.New("watchlist source returned incomplete coverage; continuation retained")
		}
		if page.SkippedEntries < 0 {
			return result, errors.New("invalid watchlist skipped count")
		}
		entries := make([]model.WatchlistImportEntry, 0, len(page.Entries))
		for _, entry := range page.Entries {
			prepared, err := s.prepareDurableWatchlistEntry(ctx, user.ID, scope, entry, policy.Trackers)
			if err != nil {
				return result, err
			}
			if syncExclusionReason(rules, entry.Collections, entry.Tags, entry.Genres) != "" {
				prepared.State = "excluded"
			}
			if policy.AnimeOnly && prepared.MediaType != "anime" {
				prepared.State = "excluded"
			}
			entries = append(entries, prepared)
		}
		next := page.NextCursor
		if !page.HasMore {
			next = ""
		}
		committed, err := s.db.CommitWatchlistPage(ctx, scan, entries, next, page.HasMore)
		if err != nil {
			return result, err
		}
		result.Checked += committed.Checked + page.SkippedEntries
		result.Created += committed.Created
		result.Queued += committed.Queued
		result.Reviews += committed.Reviews
		result.Skipped += committed.Skipped + page.SkippedEntries
		result.HasMore = page.HasMore
		if !page.HasMore {
			return result, nil
		}
	}
	return result, nil
}

func (s *Server) prepareDurableWatchlistEntry(ctx context.Context, userID string, scope model.WatchlistScope, entry contracts.WatchlistEntry, trackers []string) (model.WatchlistImportEntry, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return model.WatchlistImportEntry{}, err
	}
	e := model.WatchlistImportEntry{SourceEntryID: entry.SourceEntryID, SourceItemID: entry.SourceItemID, Title: entry.Title, Year: entry.Year, MediaType: string(entry.MediaType), State: string(entry.State), HasPlayback: entry.HasPlayback, Payload: string(raw), RequestedTrackers: append([]string(nil), trackers...)}
	if e.SourceEntryID == "" {
		e.SourceEntryID = e.SourceItemID
	}
	for _, id := range entry.ProviderIDs {
		e.IDs = append(e.IDs, model.CatalogIdentity{Provider: id.Provider, ID: id.ID})
	}
	hasAcceptedIdentity := false
	if accepted, err := s.db.AcceptedWatchlistEntry(ctx, scope, e.SourceEntryID); err != nil {
		return e, err
	} else if accepted != nil {
		hasAcceptedIdentity = true
		e.IDs, e.MediaType = accepted.IDs, accepted.MediaType
		entry.ProviderIDs = nil
		for _, id := range e.IDs {
			entry.ProviderIDs = append(entry.ProviderIDs, contracts.WatchlistIdentifier{Provider: id.Provider, ID: id.ID})
		}
		entry.MediaType = contracts.MediaType(e.MediaType)
	}
	ids, err := database.NormalizeWatchlistIdentities(e.IDs)
	if err != nil {
		e.ReviewReason = err.Error()
		e.Targets = nil
		return e, nil
	}
	e.IDs = ids
	// Explicit anime IDs or an unambiguous community episode mapping establish
	// the initial part. Whole-show IDs never become aliases of every anime part.
	anime, err := s.watchlistEntryAnimeIDs(entry)
	if err != nil {
		e.ReviewReason = err.Error()
		return e, nil
	}
	if anime.AniList > 0 || anime.MAL > 0 {
		e.MediaType = "anime"
		e.IDs = nil
		for _, id := range []model.CatalogIdentity{{Provider: "anilist", ID: strconv.Itoa(anime.AniList)}, {Provider: "mal", ID: strconv.Itoa(anime.MAL)}, {Provider: "simkl", ID: strconv.Itoa(anime.Simkl)}, {Provider: "trakt", ID: strconv.Itoa(anime.Trakt)}} {
			if id.ID != "0" {
				e.IDs = append(e.IDs, id)
			}
		}
	}
	if entry.MediaType == contracts.MediaTypeAnime && anime.AniList == 0 && anime.MAL == 0 {
		e.ReviewReason = "Anime part identity is not established"
	}
	if e.State == string(contracts.WatchlistNeedsReview) && !hasAcceptedIdentity {
		e.ReviewReason = "Source identity requires confirmation"
	}
	if rules, err := s.db.GetSyncRules(ctx, userID); err != nil {
		return e, err
	} else if rules.WatchlistSync != nil && *rules.WatchlistSync {
		e.RequestedTrackers, err = s.db.WatchlistRouteTrackers(ctx, scope, entry.LibraryIDs)
		if err != nil {
			return e, err
		}
	}
	if err := s.enrichWatchlistTraktIdentity(ctx, userID, &e, entry); err != nil {
		return e, err
	}
	if err := s.enrichWatchlistSimklIdentity(ctx, userID, &e, entry); err != nil {
		return e, err
	}
	return s.addDurableWatchlistTargets(ctx, userID, e)
}

func (s *Server) addDurableWatchlistTargets(ctx context.Context, user string, e model.WatchlistImportEntry) (model.WatchlistImportEntry, error) {
	e.Targets = nil
	if e.ReviewReason != "" {
		e.Diagnostics = append(e.Diagnostics, e.ReviewReason)
		return e, nil
	}
	if len(e.RequestedTrackers) == 0 {
		return e, nil
	}
	configured, err := s.db.GetTrackersByUserID(ctx, user)
	if err != nil {
		return e, err
	}
	enabled, _ := s.enabledTrackerNames(configured, e.MediaType)
	allowed := map[string]bool{}
	for _, name := range enabled {
		allowed[name] = true
	}
	seen := map[string]bool{}
	for _, name := range e.RequestedTrackers {
		mod, ok := s.ProviderRegistry().GetTracker(name)
		if !ok {
			e.Diagnostics = append(e.Diagnostics, name+": tracker unavailable")
			continue
		}
		desc := mod.Describe()
		if seen[desc.ID] {
			continue
		}
		seen[desc.ID] = true
		// Only the already implemented anime planning operation is used here.
		// Progress support for movies/shows does not imply a plan operation.
		if e.MediaType != "anime" && desc.ID != "trakt" && desc.ID != "simkl" || !desc.Capabilities.SupportsWatchlist || !desc.Capabilities.SupportsMediaType(contracts.MediaType(e.MediaType)) {
			e.Diagnostics = append(e.Diagnostics, desc.ID+": planning unsupported for "+e.MediaType)
			continue
		}
		if !allowed[desc.ID] || !desc.Available {
			e.Diagnostics = append(e.Diagnostics, desc.ID+": tracker disabled")
			continue
		}
		prefix := trackerIDPrefix(desc.ID)
		target := ""
		for _, id := range e.IDs {
			if id.Provider == prefix {
				target = prefix + ":" + id.ID
			}
		}
		if target == "" {
			prefixDiag := desc.ID + ":"
			hasTrackerDiag := false
			for _, existing := range e.Diagnostics {
				if strings.HasPrefix(existing, prefixDiag) {
					hasTrackerDiag = true
					break
				}
			}
			if !hasTrackerDiag {
				e.Diagnostics = append(e.Diagnostics, desc.ID+": no verified target identity")
			}
			continue
		}
		catalogType := ""
		if desc.ID == "trakt" {
			var source contracts.WatchlistEntry
			if err := json.Unmarshal([]byte(e.Payload), &source); err != nil {
				return e, err
			}
			if source.MediaType == contracts.MediaTypeMovie {
				catalogType = "movie"
			}
		}
		e.Targets = append(e.Targets, model.WatchlistPlanTarget{Tracker: desc.ID, TargetID: target, CatalogType: catalogType})
	}
	return e, nil
}

// The existing review endpoint resumes a planning import, not an episode sync.
// Accept a typed ID or a local entry ID; never infer an identity from a title.
func (s *Server) handleWatchlistImportApproval(w http.ResponseWriter, r *http.Request, review *model.ReviewItem, target string) {
	e, err := s.db.WatchlistReviewEntry(r.Context(), review.UserID, review.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	var connectionID, sourceKey string
	if err := s.db.SQLDB().QueryRowContext(r.Context(), `SELECT connection_id,scope_key FROM watchlist_origins WHERE user_id=? AND review_id=?`, review.UserID, review.ID).Scan(&connectionID, &sourceKey); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	owner, err := s.db.GetUserByID(r.Context(), review.UserID)
	if err != nil || owner == nil {
		writeError(w, 500, "Review owner could not be loaded")
		return
	}
	connection, err := s.db.GetConnectionByID(r.Context(), connectionID, review.UserID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if connection == nil || !connection.IsActive {
		writeError(w, 409, "Source connection is no longer active")
		return
	}
	scope := watchlistConnectionScope(owner, connection)
	if database.WatchlistScopeKey(scope) != sourceKey {
		writeError(w, 409, "Source profile or server changed; import the current watchlist first")
		return
	}
	policy, err := s.db.WatchlistPolicy(r.Context(), scope)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	e.RequestedTrackers = nil
	if policy.Enabled {
		e.RequestedTrackers = policy.Trackers
	}
	localID := ""
	e.IDs = nil
	e.ReviewReason = ""
	e.State = "active"
	if provider, id, ok := strings.Cut(strings.TrimSpace(target), ":"); ok {
		switch provider {
		case "tvdb", "tmdb", "imdb":
		case "anilist", "mal":
			e.MediaType = "anime"
		default:
			writeError(w, 400, "Use a typed TVDB, TMDB, IMDb, AniList or MAL ID, or an existing Dango entry ID")
			return
		}
		e.IDs, err = database.NormalizeWatchlistIdentities([]model.CatalogIdentity{{Provider: provider, ID: id}})
	} else {
		var local *model.LibraryEntry
		local, err = s.db.GetLibraryEntryByID(r.Context(), review.UserID, target)
		if err == nil && local != nil {
			localID = local.ID
			e.MediaType = local.MediaType
			for _, id := range []struct {
				provider string
				value    *string
			}{{"tvdb", local.TVDBID}, {"tmdb", local.TMDBID}, {"imdb", local.IMDBID}} {
				if id.value != nil {
					e.IDs = append(e.IDs, model.CatalogIdentity{Provider: id.provider, ID: *id.value})
				}
			}
			if local.AniListID != nil {
				e.IDs = append(e.IDs, model.CatalogIdentity{Provider: "anilist", ID: strconv.Itoa(*local.AniListID)})
			}
			if local.MALID != nil {
				e.IDs = append(e.IDs, model.CatalogIdentity{Provider: "mal", ID: strconv.Itoa(*local.MALID)})
			}
		} else if err == nil {
			err = errors.New("select an existing entry or supply a typed catalog ID")
		}
	}
	if err != nil || len(e.IDs) == 0 && localID == "" {
		writeError(w, 400, "Select a valid typed catalog ID or an existing entry owned by the review user")
		return
	}
	// An explicit local selection is authoritative. Shared TVDB/TMDB show IDs
	// must not bind different MAL/AniList parts when those IDs are available.
	if e.MediaType == "anime" {
		part := false
		for _, id := range e.IDs {
			if id.Provider == "anilist" || id.Provider == "mal" {
				part = true
			}
		}
		if part {
			ids := e.IDs[:0]
			for _, id := range e.IDs {
				if id.Provider == "anilist" || id.Provider == "mal" || id.Provider == "simkl" {
					ids = append(ids, id)
				}
			}
			e.IDs = ids
		}
	}
	if rules, readErr := s.db.GetSyncRules(r.Context(), review.UserID); readErr != nil {
		writeError(w, 500, readErr.Error())
		return
	} else if rules.WatchlistSync != nil {
		e.RequestedTrackers = nil
		if *rules.WatchlistSync {
			var source contracts.WatchlistEntry
			if err := json.Unmarshal([]byte(e.Payload), &source); err != nil {
				writeError(w, 500, err.Error())
				return
			}
			e.RequestedTrackers, err = s.db.WatchlistRouteTrackers(r.Context(), scope, source.LibraryIDs)
			if err != nil {
				writeError(w, 500, err.Error())
				return
			}
		}
	}
	e, err = s.addDurableWatchlistTargets(r.Context(), review.UserID, e)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	result, err := s.db.ApproveWatchlistImport(r.Context(), review.UserID, review.ID, e, localID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, result)
}
