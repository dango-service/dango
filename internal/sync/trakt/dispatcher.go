package trakt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

// Dispatcher processes Outbox synchronization tasks targeted for Trakt.tv.
type Dispatcher struct {
	db          *database.DB
	encKey      []byte
	httpClient  *http.Client
	clientOpts  []gotrakt.ClientOption
	mappingsSvc *mappings.Service
	catalogSvc  contracts.CatalogService
	refreshMu   sync.Mutex
}

func (d *Dispatcher) SetMappingsService(svc *mappings.Service)       { d.mappingsSvc = svc }
func (d *Dispatcher) SetCatalogService(svc contracts.CatalogService) { d.catalogSvc = svc }

// HTTPClient returns the configured HTTP client.
func (d *Dispatcher) HTTPClient() *http.Client { return d.httpClient }

func (d *Dispatcher) Database() *database.DB { return d.db }

// ClientOpts returns configured SDK client options.
func (d *Dispatcher) ClientOpts() []gotrakt.ClientOption {
	return append([]gotrakt.ClientOption(nil), d.clientOpts...)
}

// NewDispatcher creates a new Trakt scrobble dispatcher.
func NewDispatcher(db *database.DB, encKey []byte, httpClient *http.Client, clientOpts ...gotrakt.ClientOption) *Dispatcher {
	return &Dispatcher{
		db:         db,
		encKey:     encKey,
		httpClient: httpClient,
		clientOpts: clientOpts,
	}
}

// Dispatch executes an outbox progress synchronization task towards Trakt.tv.
const traktRefreshWindow = 10 * time.Minute

func needsTokenRefresh(expiry *time.Time) bool {
	return expiry != nil && time.Now().Add(traktRefreshWindow).After(*expiry)
}

func isPermanentOAuthError(err error) bool {
	if gotrakt.IsUnauthorized(err) {
		return true
	}
	var errResp *gotrakt.ErrorResponse
	return errors.As(err, &errResp) && errResp.Response != nil &&
		(errResp.Response.StatusCode == http.StatusBadRequest || errResp.Response.StatusCode == http.StatusUnauthorized)
}

// OpenClient instantiates an authenticated Trakt client from an AccountBinding,
// refreshing expired or expiring OAuth tokens when a refresh token is provided.
func (d *Dispatcher) OpenClient(ctx context.Context, binding contracts.AccountBinding) (*gotrakt.Client, error) {
	if !binding.Enabled && binding.AccountID != "" {
		return nil, fmt.Errorf("%w: user %s has disabled Trakt authorization", contracts.ErrProviderSuspended, binding.UserID)
	}
	clientID := bridge.BindingSecret(binding.ClientID, binding.Credentials, "client_id")
	if clientID == "" {
		return nil, errors.New("trakt dispatcher: client ID is missing; enter it in Connections and authorize again")
	}
	rawToken := bridge.BindingSecret(binding.AccessToken, binding.Credentials, "access_token")
	if rawToken == "" {
		return nil, fmt.Errorf("trakt dispatcher: user %s has no active Trakt authorization", binding.UserID)
	}
	rawRefresh := bridge.BindingSecret(binding.RefreshToken, binding.Credentials, "refresh_token")
	rawClientSecret := bridge.BindingSecret(binding.ClientSecret, binding.Credentials, "client_secret")

	if needsTokenRefresh(binding.TokenExpiry) && rawRefresh != "" {
		freshToken, err := d.refreshAccessToken(ctx, binding, clientID, rawRefresh, rawClientSecret)
		if err != nil {
			return nil, err
		}
		rawToken = freshToken
	}

	opts := append([]gotrakt.ClientOption{
		gotrakt.WithHTTPClient(d.httpClient),
		gotrakt.WithToken(rawToken),
	}, d.clientOpts...)
	return gotrakt.NewClient(clientID, opts...), nil
}

func (d *Dispatcher) refreshAccessToken(ctx context.Context, binding contracts.AccountBinding, clientID, rawRefresh, rawClientSecret string) (string, error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	redirectURI := strings.TrimSpace(bridge.BindingSecret(binding.RedirectURI, binding.Credentials, "redirect_uri"))
	var auth *model.TrackerAuth
	if d.db != nil && binding.UserID != "" {
		if a, err := d.db.GetTrackerAuth(ctx, binding.UserID, "trakt"); err == nil && a != nil {
			auth = a
			if auth.ExpiresAt != nil && !needsTokenRefresh(auth.ExpiresAt) && auth.AccessToken != "" {
				if len(d.encKey) > 0 {
					if dec, err := crypto.Decrypt(auth.AccessToken, d.encKey); err == nil && dec != "" {
						return dec, nil
					}
				} else {
					return auth.AccessToken, nil
				}
			}
			if strings.TrimSpace(auth.RedirectURI) != "" {
				redirectURI = strings.TrimSpace(auth.RedirectURI)
			}
			if auth.RefreshToken != "" {
				if len(d.encKey) > 0 {
					if dec, err := crypto.Decrypt(auth.RefreshToken, d.encKey); err == nil && dec != "" {
						rawRefresh = dec
					}
				} else {
					rawRefresh = auth.RefreshToken
				}
			}
			if rawClientSecret == "" && auth.ClientSecret != "" {
				if len(d.encKey) > 0 {
					if dec, err := crypto.Decrypt(auth.ClientSecret, d.encKey); err == nil && dec != "" {
						rawClientSecret = dec
					}
				} else {
					rawClientSecret = auth.ClientSecret
				}
			}
		}
	}

	authClient := gotrakt.NewClient(clientID, append([]gotrakt.ClientOption{gotrakt.WithHTTPClient(d.httpClient)}, d.clientOpts...)...)
	tokenResp, _, err := authClient.Auth.RefreshToken(ctx, rawRefresh, rawClientSecret, redirectURI)
	if err != nil {
		if auth != nil && d.db != nil && isPermanentOAuthError(err) {
			_ = d.db.UpdateTrackerAuthError(ctx, auth.UserID, auth.Tracker, err.Error())
		}
		return "", fmt.Errorf("trakt dispatcher: refresh expired token: %w", err)
	}
	if tokenResp == nil || tokenResp.AccessToken == "" {
		return "", errors.New("trakt dispatcher: token refresh returned an empty access token")
	}
	if auth != nil {
		expiresIn := tokenResp.ExpiresIn
		if expiresIn <= 0 {
			expiresIn = 86400
		}
		newExp := time.Now().Add(time.Duration(expiresIn) * time.Second)
		nextRefresh := tokenResp.RefreshToken
		if nextRefresh == "" {
			nextRefresh = rawRefresh
		}
		if len(d.encKey) > 0 {
			newEncAccess, encErr := crypto.Encrypt(tokenResp.AccessToken, d.encKey)
			if encErr != nil {
				return "", fmt.Errorf("trakt dispatcher: encrypt refreshed access token: %w", encErr)
			}
			newEncRefresh, encErr := crypto.Encrypt(nextRefresh, d.encKey)
			if encErr != nil {
				return "", fmt.Errorf("trakt dispatcher: encrypt refreshed refresh token: %w", encErr)
			}
			auth.AccessToken = newEncAccess
			auth.RefreshToken = newEncRefresh
		} else {
			auth.AccessToken = tokenResp.AccessToken
			auth.RefreshToken = nextRefresh
		}
		auth.ExpiresAt = &newExp
		auth.AuthError = ""
		if redirectURI != "" && strings.TrimSpace(auth.RedirectURI) == "" {
			auth.RedirectURI = redirectURI
		}
		if saveErr := d.db.UpsertTrackerAuth(ctx, auth); saveErr != nil {
			return "", fmt.Errorf("trakt dispatcher: save refreshed token: %w", saveErr)
		}
	}
	return tokenResp.AccessToken, nil
}

// ExecuteSync executes a canonical SyncRequest against an open Trakt client.
func (d *Dispatcher) ExecuteSync(ctx context.Context, client *gotrakt.Client, binding contracts.AccountBinding, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if client == nil {
		return contracts.SyncResult{Status: contracts.SyncFailed, Message: "trakt dispatcher: client is required"}, errors.New("trakt dispatcher: client is required")
	}
	item := bridge.OutboxItemFromSyncRequest("trakt", binding.UserID, req)
	var siblingRes *database.SiblingResolution
	if item.MediaType == "anime" && item.VideoFormat == "" {
		if d.db != nil && item.ID != "" {
			if sr, err := d.db.GetSiblingResolution(ctx, item.ID); err == nil && sr != nil {
				siblingRes = sr
				if sr.VideoFormat == "series" || (sr.VideoFormat == "movie" && item.SeasonNumber == 1 && item.EpisodeNumber == 1) {
					item.VideoFormat = sr.VideoFormat
					if _, err := d.db.SQLDB().ExecContext(ctx, `INSERT INTO sync_video_formats(event_id,video_format) VALUES(?,?) ON CONFLICT(event_id) DO NOTHING`, item.ID, item.VideoFormat); err != nil {
						return bridge.SyncResultFromError("", err)
					}
				}
			}
		}
	}
	if item.MediaType == "anime" && item.VideoFormat == "" && d.catalogSvc != nil {
		candidates := []string{item.TargetMediaID, item.MediaItemID}
		if siblingRes != nil && len(siblingRes.TargetMediaIDs) > 0 {
			candidates = append(candidates, siblingRes.TargetMediaIDs...)
		}
		if mapped := resolution.CommunityMapping(d.mappingsSvc, item); mapped != nil {
			if mapped.AniListID > 0 {
				candidates = append(candidates, fmt.Sprintf("anilist:%d", mapped.AniListID))
			}
			if mapped.MALID > 0 {
				candidates = append(candidates, fmt.Sprintf("mal:%d", mapped.MALID))
			}
		}
		for _, lookupID := range candidates {
			if !strings.HasPrefix(lookupID, "anilist:") && !strings.HasPrefix(lookupID, "mal:") {
				continue
			}
			rec, err := d.catalogSvc.LookupRecord(ctx, lookupID, "anime")
			if err == nil && rec != nil && (lookupID == fmt.Sprintf("anilist:%d", rec.AniListID) || lookupID == fmt.Sprintf("mal:%d", rec.MALID)) && (rec.VideoFormat == "movie" || rec.VideoFormat == "series") && (item.Year == 0 || rec.Year == 0 || item.Year == rec.Year) {
				if rec.VideoFormat != "movie" || (item.SeasonNumber == 1 && item.EpisodeNumber == 1) {
					item.VideoFormat = rec.VideoFormat
					if d.db != nil && item.ID != "" {
						if _, err := d.db.SQLDB().ExecContext(ctx, `INSERT INTO sync_video_formats(event_id,video_format) VALUES(?,?) ON CONFLICT(event_id) DO NOTHING`, item.ID, item.VideoFormat); err != nil {
							return bridge.SyncResultFromError("", err)
						}
					}
				}
				break
			}
		}
	}
	if item.MediaType == "anime" && item.VideoFormat == "" && item.SeasonNumber > 1 {
		item.VideoFormat = "series"
		if d.db != nil && item.ID != "" {
			if _, err := d.db.SQLDB().ExecContext(ctx, `INSERT INTO sync_video_formats(event_id,video_format) VALUES(?,?) ON CONFLICT(event_id) DO NOTHING`, item.ID, item.VideoFormat); err != nil {
				return bridge.SyncResultFromError("", err)
			}
		}
	}
	if item.MediaType == "anime" && item.VideoFormat == "" && strings.HasPrefix(item.IdempotencyKey, model.DirectVideoKeyPrefix) {
		if siblingRes != nil && siblingRes.InFlight && item.RetryCount < 2 {
			return bridge.SyncResultFromError("", &contracts.RateLimitError{
				Delay: 3 * time.Second,
				Err:   errors.New("waiting for sibling tracker resolution"),
			})
		}
		err := resolution.CreateEpisodeMappingReview(ctx, d.db, item, "trakt")
		if err == nil {
			err = fmt.Errorf("%w: choose movie or series for this anime", resolution.ErrNeedsReview)
		}
		return bridge.SyncResultFromError("", err)
	}
	if item.MediaType == "anime" && item.VideoFormat == "movie" {
		item.SourceCategory = item.MediaType
		item.MediaType = "movie"
	}
	err := d.dispatchWithClient(ctx, client, item, &req)
	return bridge.SyncResultFromError(item.TargetMediaID, err)
}

func (d *Dispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) error {
	if item == nil {
		return errors.New("trakt dispatcher: outbox item is nil")
	}

	if item.Tracker != "trakt" {
		return nil
	}
	if model.IsReadingMediaType(item.MediaType) {
		// Trakt does not track reading scrobbles; ignore gracefully
		return nil
	}

	// 1. Fetch user tracker credentials
	auth, err := d.db.GetTrackerAuth(ctx, item.UserID, "trakt")
	if err != nil {
		return fmt.Errorf("trakt dispatcher: get tracker auth: %w", err)
	}
	if auth != nil && !auth.IsEnabled {
		return fmt.Errorf("%w: user %s has disabled Trakt authorization", contracts.ErrProviderSuspended, item.UserID)
	}
	if auth == nil {
		return fmt.Errorf("trakt dispatcher: user %s has no active Trakt authorization", item.UserID)
	}

	// 2. Decrypt access token
	rawToken, err := crypto.Decrypt(auth.AccessToken, d.encKey)
	if err != nil {
		return fmt.Errorf("trakt dispatcher: decrypt access token: %w", err)
	}

	var rawRefresh, rawClientSecret string
	if auth.RefreshToken != "" {
		if dec, decErr := crypto.Decrypt(auth.RefreshToken, d.encKey); decErr == nil {
			rawRefresh = dec
		}
	}
	if auth.ClientSecret != "" && rawRefresh != "" && needsTokenRefresh(auth.ExpiresAt) {
		rawClientSecret, err = crypto.Decrypt(auth.ClientSecret, d.encKey)
		if err != nil {
			return fmt.Errorf("trakt dispatcher: decrypt client secret: %w", err)
		}
	}

	// 3. Instantiate Trakt client (handling token refresh when expired)
	client, err := d.OpenClient(ctx, contracts.AccountBinding{
		UserID:       item.UserID,
		AccountID:    auth.ID,
		Provider:     "trakt",
		Enabled:      auth.IsEnabled,
		AccessToken:  rawToken,
		RefreshToken: rawRefresh,
		TokenExpiry:  auth.ExpiresAt,
		ClientID:     strings.TrimSpace(auth.ClientID),
		ClientSecret: rawClientSecret,
		RedirectURI:  strings.TrimSpace(auth.RedirectURI),
	})
	if err != nil {
		return err
	}
	return d.dispatchWithClient(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchWithClient(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if item.MediaType == "manga" || item.MediaType == "novel" || item.MediaType == "chapter" {
		return contracts.ErrNotSupported
	}
	if strings.HasPrefix(item.MediaType, "edit_") {
		return contracts.ErrNotSupported
	}
	if strings.HasPrefix(item.MediaType, "rate_") {
		return d.dispatchRatingWithRequest(ctx, client, item, req)
	}
	var batch []model.HistoryEpisode
	if req != nil && len(req.BatchEpisodes) > 0 {
		batch = req.BatchEpisodes
	} else if d.db != nil && item.ID != "" {
		var err error
		batch, err = d.db.GetHistoryBatch(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	if len(batch) > 0 {
		return d.dispatchHistoricalBatchWithRequest(ctx, client, item, batch, req)
	}

	// 5. Resolve the correct Trakt catalog type.
	sourceItem := *item
	showIDs, err := d.resolveShowIDs(ctx, client, item)
	if err != nil {
		return fmt.Errorf("trakt dispatcher: resolve show: %w", err)
	}
	if showIDs.Trakt > 0 {
		item.TargetMediaID = "trakt:" + strconv.Itoa(showIDs.Trakt)
	} else if showIDs.Slug != "" {
		item.TargetMediaID = "trakt:" + showIDs.Slug
	}
	if item.TargetMediaID != "" && d.db != nil && item.ID != "" {
		if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
			return err
		}
	}
	backfillPreviousEpisodes := false
	settings, settingsErr := d.db.GetSyncSettings(ctx, item.UserID)
	if settingsErr == nil && settings != nil {
		backfillPreviousEpisodes = settings.BackfillPreviousEpisodes
	}
	if settings != nil && settings.TraktEpisodeSuggestions &&
		(sourceItem.MediaType == "anime" || sourceItem.MediaType == "show" || sourceItem.MediaType == "series") {
		targetCatalog, catErr := traktEpisodeCatalog(ctx, client, showIDs)
		if catErr == nil && len(targetCatalog) > 0 && !targetEpisodeExists(targetCatalog, item.SeasonNumber, item.EpisodeNumber) {
			return d.suggestEpisodeConflictReview(ctx, client, &sourceItem, showIDs, sourceItem.SeriesTitle, sourceItem.Year)
		}
	}
	firstEpisode, err := d.acceptedBackfillStart(ctx, &sourceItem)
	if err != nil {
		return err
	}
	return d.dispatchHistoryWithinRangeWithRequest(ctx, client, item, showIDs, backfillPreviousEpisodes, firstEpisode, req)
}

// resolveShowIDs maps external IDs (TVDB, TMDB, IMDb) or series title to Trakt IDs.
func (d *Dispatcher) resolveShowIDs(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem) (ids gotrakt.IDs, retErr error) {
	return d.resolveShowIDsWithSuggestions(ctx, client, item, true)
}

func (d *Dispatcher) resolveShowIDsWithSuggestions(ctx context.Context, client *gotrakt.Client, item *model.OutboxItem, allowSuggestions bool) (ids gotrakt.IDs, retErr error) {
	identityTargetID := ""
	episodeMappingNeedsReview := false
	authoritativeEpisodes := false
	hasUserOverride := false
	sourceItem := *item
	candidateTitle, candidateYear := item.SeriesTitle, item.Year
	defer func() {
		if retErr != nil || traktIDString(ids) == "" {
			return
		}
		if allowSuggestions && !hasUserOverride && d.db != nil && (sourceItem.MediaType == "anime" || sourceItem.MediaType == "show" || sourceItem.MediaType == "series") {
			settings, err := d.db.GetSyncSettings(ctx, sourceItem.UserID)
			if err != nil {
				retErr = err
				return
			}
			if settings != nil && settings.TraktEpisodeSuggestions {
				shouldSuggest := !authoritativeEpisodes
				if shouldSuggest && !strings.EqualFold(sourceItem.MediaType, "anime") && !d.hasSupportedSourceCatalog(ctx, &sourceItem) {
					shouldSuggest = false
				}
				if authoritativeEpisodes {
					targetCatalog, _ := traktEpisodeCatalog(ctx, client, ids)
					if len(targetCatalog) > 0 && !targetEpisodeExists(targetCatalog, item.SeasonNumber, item.EpisodeNumber) {
						retErr = d.suggestEpisodeConflictReview(ctx, client, &sourceItem, ids, candidateTitle, candidateYear)
						return
					}
				}
				if shouldSuggest {
					retErr = d.suggestEpisodeReview(ctx, client, &sourceItem, ids, candidateTitle, candidateYear)
					return
				}
			}
		}
		if !allowSuggestions {
			return
		}
		if !episodeMappingNeedsReview {
			return
		}
		retErr = resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, item, "trakt", traktIDString(ids), candidateTitle, candidateYear, 1)
		if retErr == nil {
			retErr = resolution.ErrNeedsReview
		}
	}()

	// 1. Personal Overrides first (including skip/ignore, multi-block, and JSON rules)
	if d.db != nil {
		res, _ := d.db.ResolveOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "trakt", item.MediaType, item.SeasonNumber, item.EpisodeNumber)
		if res.Matched {
			if res.Action == "skip" {
				return ids, fmt.Errorf("%w: skipped by user override rule", outbox.ErrSuperseded)
			}
			if setTraktTargetID(&ids, res.TargetID) {
				if database.IsIdentityOnlyOverride(res.Rule) {
					identityTargetID = res.TargetID
				} else {
					hasUserOverride = true
					authoritativeEpisodes = true
					database.ApplyOverride(item, res.Rule)
					return ids, nil
				}
			}
		}
	}
	// 2. Community Mappings (AniBridge v3)
	mapped := resolution.CommunityMapping(d.mappingsSvc, item)
	if targetID, applied, err := resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, item, "trakt"); err != nil {
		return ids, err
	} else if !applied {
		episodeMappingNeedsReview = strings.EqualFold(item.MediaType, "anime")
	} else {
		// Consistent community episode mappings remain authoritative even
		// when this tracker still needs to resolve its catalog identity.
		authoritativeEpisodes = strings.EqualFold(sourceItem.MediaType, "anime")
		if id, err := strconv.Atoi(targetID); err == nil && id > 0 {
			ids.Trakt = id
			return ids, nil
		}
	}
	// 3. Cached Automatic Match Identity (never blocks Personal Overrides or Community Mappings)
	if identityTargetID == "" && d.db != nil {
		if autoID, _ := d.db.FindAutomaticIdentityForItem(ctx, item.UserID, sourceItem.MediaItemID, sourceItem.SeriesTitle, "trakt", sourceItem.MediaType, sourceItem.SeasonNumber, sourceItem.EpisodeNumber); autoID != nil {
			identityTargetID = autoID.TargetID
		}
	}
	if mapped != nil && mapped.HasMappedEpisode(sourceItem.EpisodeNumber) {
		if _, _, ok := mapped.FindTarget("trakt", sourceItem.EpisodeNumber); ok {
			authoritativeEpisodes = true
		}
	}
	if identityTargetID != "" && setTraktTargetID(&ids, identityTargetID) {
		return ids, nil
	}

	for _, candidateID := range []string{item.TargetMediaID, item.MediaItemID} {
		if strings.HasPrefix(candidateID, "trakt:") {
			if setTraktTargetID(&ids, strings.TrimPrefix(candidateID, "trakt:")) {
				return ids, nil
			}
		}
	}

	// Trakt's external-ID endpoint accepts TVDB, TMDB and IMDb. Try the
	// pre-resolved target ID first, then the source ID, and enforce media type.
	rejected, _ := resolution.RejectedTargets(ctx, d.db, item, "trakt")
	searchType := "show"
	if strings.EqualFold(item.MediaType, "movie") {
		searchType = "movie"
	}
	kind := "show"
	if strings.EqualFold(item.MediaType, "movie") {
		kind = "movie"
	}
	for _, candidateID := range []string{item.TargetMediaID, item.MediaItemID} {
		for _, source := range []struct{ prefix, kind string }{{"tvdb:", "tvdb"}, {"tmdb:", "tmdb"}, {"imdb:", "imdb"}} {
			if !strings.HasPrefix(candidateID, source.prefix) {
				continue
			}
			results, _, err := client.Search.FindByExternalID(ctx, source.kind, strings.TrimPrefix(candidateID, source.prefix), gotrakt.WithSearchType(searchType), gotrakt.WithSearchExtended(searchType == "show"))
			if err != nil {
				continue
			}
			for _, result := range results {
				if result == nil {
					continue
				}
				if strings.EqualFold(item.MediaType, "movie") && result.Movie != nil {
					resolved := result.Movie.IDs
					if rejected[traktIDString(resolved)] {
						continue
					}
					candidateTitle, candidateYear = result.Movie.Title, result.Movie.Year
					if err := resolution.SaveIdentityOverride(ctx, d.db, item, "trakt", traktIDString(resolved)); err != nil {
						return ids, fmt.Errorf("save Trakt ID lookup: %w", err)
					}
					return resolved, nil
				}
				if !strings.EqualFold(item.MediaType, "movie") && result.Show != nil {
					resolved := result.Show.IDs
					if rejected[traktIDString(resolved)] {
						continue
					}
					if d.db != nil && (item.MediaType == "show" || item.MediaType == "series") && len(results) == 1 && catalog.TraktSeriesIsAnime(result.Show) {
						if err := d.db.RecordAnimeSeries(ctx, item.UserID, candidateID); err != nil {
							return ids, err
						}
					}
					candidateTitle, candidateYear = result.Show.Title, result.Show.Year
					if err := resolution.SaveIdentityOverride(ctx, d.db, item, "trakt", traktIDString(resolved)); err != nil {
						return ids, fmt.Errorf("save Trakt ID lookup: %w", err)
					}
					return resolved, nil
				}
			}
		}
	}
	if mapped != nil && !strings.EqualFold(item.MediaType, "anime") {
		if targetID, _, ok := mapped.FindTarget("trakt", item.EpisodeNumber); ok && !rejected[targetID] {
			if id, err := strconv.Atoi(targetID); err == nil && id > 0 {
				return gotrakt.IDs{Trakt: id}, nil
			}
		}
		for _, source := range []struct{ kind, value string }{
			{"tvdb", mapped.TVDBID}, {"tmdb", mapped.TMDBID}, {"imdb", mapped.IMDbID},
		} {
			if source.value == "" {
				continue
			}
			results, _, lookupErr := client.Search.FindByExternalID(ctx, source.kind, source.value, gotrakt.WithSearchType(searchType))
			if lookupErr != nil {
				continue
			}
			for _, result := range results {
				if result == nil {
					continue
				}
				var resolved gotrakt.IDs
				if kind == "movie" && result.Movie != nil {
					resolved = result.Movie.IDs
				} else if kind == "show" && result.Show != nil {
					resolved = result.Show.IDs
				} else {
					continue
				}
				if rejected[traktIDString(resolved)] {
					continue
				}
				if err := resolution.SaveIdentityOverride(ctx, d.db, item, "trakt", traktIDString(resolved)); err != nil {
					return ids, fmt.Errorf("save Trakt community ID lookup: %w", err)
				}
				return resolved, nil
			}
		}
	}

	queries, lookupErr := resolution.SourceTitleVariants(ctx, d.db, item, mapped)
	if lookupErr != nil {
		return ids, fmt.Errorf("load source titles: %w", lookupErr)
	}
	if d.catalogSvc != nil && (item.MediaType == "anime" || item.SourceCategory == "anime") && item.VideoFormat != "" {
		id := item.MediaItemID
		if !strings.HasPrefix(id, "anilist:") && !strings.HasPrefix(id, "mal:") && d.db != nil {
			var catalogID string
			err := d.db.SQLDB().QueryRowContext(ctx, `SELECT CASE WHEN anilist_id>0 THEN 'anilist:'||anilist_id ELSE 'mal:'||mal_id END FROM library_source_titles WHERE user_id=? AND source_id=? AND video_format=? AND (anilist_id>0 OR mal_id>0)`, item.UserID, id, item.VideoFormat).Scan(&catalogID)
			if err == nil {
				id = catalogID
			}
		}
		if strings.HasPrefix(id, "anilist:") || strings.HasPrefix(id, "mal:") {
			rec, err := d.catalogSvc.LookupRecord(ctx, id, "anime")
			if err == nil && rec != nil && rec.VideoFormat == item.VideoFormat && (id == fmt.Sprintf("anilist:%d", rec.AniListID) || id == fmt.Sprintf("mal:%d", rec.MALID)) && (rec.Year == 0 || item.Year == 0 || rec.Year == item.Year) {
				aliases := append([]string{rec.NativeTitle, rec.RomajiTitle, rec.EnglishTitle}, rec.Synonyms...)
				seen := map[string]bool{}
				var combined []string
				for _, title := range append(aliases, queries...) {
					title = strings.TrimSpace(title)
					key := strings.ToLower(title)
					if title != "" && !seen[key] {
						combined = append(combined, title)
						seen[key] = true
					}
					if len(combined) == 8 {
						break
					}
				}
				queries = combined
			}
		}
	}
	if len(queries) == 0 {
		return ids, errors.New("cannot resolve show: both MediaItemID and SeriesTitle are empty")
	}

	candidates := make([]resolution.Candidate, 0, 20)
	byID := make(map[string]gotrakt.IDs)
	var lastSearchErr error
	for _, query := range queries {
		results, _, searchErr := client.Search.Search(ctx, kind, query)
		if searchErr != nil {
			lastSearchErr = searchErr
			continue
		}
		for _, result := range results {
			if result == nil {
				continue
			}
			var id string
			var candidate resolution.Candidate
			if kind == "movie" && result.Movie != nil {
				id = traktIDString(result.Movie.IDs)
				candidate = resolution.Candidate{ID: id, Title: result.Movie.Title, Year: result.Movie.Year, Type: kind}
				byID[id] = result.Movie.IDs
			} else if kind == "show" && result.Show != nil {
				id = traktIDString(result.Show.IDs)
				candidate = resolution.Candidate{ID: id, Title: result.Show.Title, Year: result.Show.Year, Type: kind}
				byID[id] = result.Show.IDs
			} else {
				continue
			}
			if id == "" {
				continue
			}
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) == 0 {
		if lastSearchErr != nil {
			return ids, fmt.Errorf("search Trakt titles %q: %w", strings.Join(queries, " | "), lastSearchErr)
		}
		if episodeMappingNeedsReview {
			if err := resolution.CreateEpisodeMappingReview(ctx, d.db, item, "trakt"); err != nil {
				return ids, err
			}
			return ids, resolution.ErrNeedsReview
		}
		_, reviewErr := resolution.ResolveWithAliases(ctx, d.db, item, "trakt", queries[0], queries[1:], nil)
		return ids, reviewErr
	}
	selected, err := resolution.ResolveWithAliases(ctx, d.db, item, "trakt", queries[0], queries[1:], candidates)
	if err != nil {
		return ids, err
	}
	if resolved, ok := byID[selected]; ok {
		for _, candidate := range candidates {
			if candidate.ID == selected {
				candidateTitle, candidateYear = candidate.Title, candidate.Year
				break
			}
		}
		return resolved, nil
	}
	return ids, fmt.Errorf("selected Trakt item %s disappeared from search results", selected)
}

func traktIDString(ids gotrakt.IDs) string {
	if ids.Trakt > 0 {
		return strconv.Itoa(ids.Trakt)
	}
	return strings.TrimSpace(ids.Slug)
}

func setTraktTargetID(ids *gotrakt.IDs, raw string) bool {
	if ids == nil {
		return false
	}
	raw = strings.TrimSpace(raw)
	if id, err := strconv.Atoi(raw); err == nil && id > 0 {
		ids.Trakt = id
		return true
	}
	if raw != "" && !strings.ContainsAny(raw, "/?#") {
		ids.Slug = raw
		return true
	}
	return false
}
