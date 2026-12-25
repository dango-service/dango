package simkl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	goanilist "github.com/dango-service/go-anilist"
	gosimkl "github.com/dango-service/go-simkl"
)

// Dispatcher processes Outbox synchronization tasks targeted for Simkl.com.
type Dispatcher struct {
	db            *database.DB
	encKey        []byte
	rawHTTPClient *http.Client
	httpClient    *http.Client
	rateLimiter   *postRateLimitTransport
	clientOpts    []gosimkl.ClientOption
	mappingsSvc   *mappings.Service
	catalogSvc    contracts.CatalogService
	catalog       animeCatalog
	refreshMu     sync.Mutex
}

type animeCatalog interface {
	GetByID(context.Context, int) (*goanilist.Media, *goanilist.Response, error)
	GetByIDMal(context.Context, int) (*goanilist.Media, *goanilist.Response, error)
}

func (d *Dispatcher) SetMappingsService(svc *mappings.Service) { d.mappingsSvc = svc }

// SetCatalogService injects the shared anonymous catalog service used for cross-identity lookups.
func (d *Dispatcher) SetCatalogService(svc contracts.CatalogService) { d.catalogSvc = svc }

// HTTPClient returns the rate-limited HTTP client.
func (d *Dispatcher) HTTPClient() *http.Client { return d.httpClient }

// RawHTTPClient returns the raw HTTP client provided at construction.
func (d *Dispatcher) RawHTTPClient() *http.Client { return d.rawHTTPClient }

// ClientOpts returns configured SDK client options.
func (d *Dispatcher) ClientOpts() []gosimkl.ClientOption {
	return append([]gosimkl.ClientOption(nil), d.clientOpts...)
}

// NewDispatcher creates a new Simkl scrobble dispatcher.
func NewDispatcher(db *database.DB, encKey []byte, httpClient *http.Client, clientOpts ...gosimkl.ClientOption) *Dispatcher {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	rateLimiter := newPostRateLimitTransport(httpClient.Transport)
	rateLimitedClient := *httpClient
	rateLimitedClient.Transport = rateLimiter
	return &Dispatcher{
		db:            db,
		encKey:        encKey,
		rawHTTPClient: httpClient,
		httpClient:    &rateLimitedClient,
		rateLimiter:   rateLimiter,
		clientOpts:    clientOpts,
	}
}

// Dispatch executes an outbox progress synchronization task towards Simkl.com.
// OpenClient instantiates an authenticated Simkl client from an AccountBinding,
// refreshing expired OAuth tokens when a refresh token is provided.
func (d *Dispatcher) OpenClient(ctx context.Context, binding contracts.AccountBinding) (*gosimkl.Client, error) {
	if !binding.Enabled && binding.AccountID != "" {
		return nil, fmt.Errorf("%w: user %s has disabled Simkl authorization", contracts.ErrProviderSuspended, binding.UserID)
	}
	clientID := bridge.BindingSecret(binding.ClientID, binding.Credentials, "client_id")
	if clientID == "" {
		return nil, errors.New("simkl dispatcher: client ID is missing; enter it in Connections and authorize again")
	}
	rawToken := bridge.BindingSecret(binding.AccessToken, binding.Credentials, "access_token")
	if rawToken == "" {
		return nil, fmt.Errorf("simkl dispatcher: user %s has no active Simkl authorization", binding.UserID)
	}
	rawRefresh := bridge.BindingSecret(binding.RefreshToken, binding.Credentials, "refresh_token")
	rawClientSecret := bridge.BindingSecret(binding.ClientSecret, binding.Credentials, "client_secret")

	if binding.TokenExpiry != nil && time.Now().After(*binding.TokenExpiry) && rawRefresh != "" {
		freshToken, err := d.refreshAccessToken(ctx, binding, clientID, rawRefresh, rawClientSecret)
		if err != nil {
			return nil, err
		}
		rawToken = freshToken
	}

	opts := append([]gosimkl.ClientOption{
		gosimkl.WithHTTPClient(d.httpClient),
		gosimkl.WithToken(rawToken),
	}, d.clientOpts...)
	return gosimkl.NewClient(clientID, opts...), nil
}

func (d *Dispatcher) refreshAccessToken(ctx context.Context, binding contracts.AccountBinding, clientID, rawRefresh, rawClientSecret string) (string, error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	var auth *model.TrackerAuth
	if d.db != nil && binding.UserID != "" {
		if a, err := d.db.GetTrackerAuth(ctx, binding.UserID, "simkl"); err == nil && a != nil {
			auth = a
			if auth.ExpiresAt != nil && auth.ExpiresAt.After(time.Now()) && auth.AccessToken != "" {
				if len(d.encKey) > 0 {
					if dec, err := crypto.Decrypt(auth.AccessToken, d.encKey); err == nil && dec != "" {
						return dec, nil
					}
				} else {
					return auth.AccessToken, nil
				}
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

	authClient := gosimkl.NewClient(clientID, append([]gosimkl.ClientOption{gosimkl.WithHTTPClient(d.httpClient)}, d.clientOpts...)...)
	tokenResp, _, err := authClient.Auth.RefreshToken(ctx, rawRefresh, rawClientSecret)
	if err != nil {
		return "", fmt.Errorf("simkl dispatcher: refresh expired token: %w", err)
	}
	if tokenResp == nil || tokenResp.AccessToken == "" {
		return "", errors.New("simkl dispatcher: token refresh returned an empty access token")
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
				return "", fmt.Errorf("simkl dispatcher: encrypt refreshed access token: %w", encErr)
			}
			newEncRefresh, encErr := crypto.Encrypt(nextRefresh, d.encKey)
			if encErr != nil {
				return "", fmt.Errorf("simkl dispatcher: encrypt refreshed refresh token: %w", encErr)
			}
			auth.AccessToken = newEncAccess
			auth.RefreshToken = newEncRefresh
		} else {
			auth.AccessToken = tokenResp.AccessToken
			auth.RefreshToken = nextRefresh
		}
		auth.ExpiresAt = &newExp
		auth.AuthError = ""
		if saveErr := d.db.UpsertTrackerAuth(ctx, auth); saveErr != nil {
			return "", fmt.Errorf("simkl dispatcher: save refreshed token: %w", saveErr)
		}
	}
	return tokenResp.AccessToken, nil
}

// ExecuteSync executes a canonical SyncRequest against an open Simkl client.
func (d *Dispatcher) ExecuteSync(ctx context.Context, client *gosimkl.Client, binding contracts.AccountBinding, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if client == nil {
		return contracts.SyncResult{Status: contracts.SyncFailed, Message: "simkl dispatcher: client is required"}, errors.New("simkl dispatcher: client is required")
	}
	item := bridge.OutboxItemFromSyncRequest("simkl", binding.UserID, req)
	err := d.dispatchWithClient(ctx, client, item, &req)
	if err != nil && !errors.Is(err, contracts.ErrPermanentConfig) && strings.Contains(strings.ToLower(err.Error()), "client_id_failed") {
		err = contracts.WrapPermanent(err, fmt.Sprintf("simkl client_id failed: %v", err))
	}
	return bridge.SyncResultFromError(item.TargetMediaID, err)
}

func (d *Dispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) (err error) {
	defer func() {
		if err != nil && !errors.Is(err, contracts.ErrPermanentConfig) && strings.Contains(strings.ToLower(err.Error()), "client_id_failed") {
			err = contracts.WrapPermanent(err, fmt.Sprintf("simkl client_id failed: %v", err))
		}
	}()
	if item == nil {
		return errors.New("simkl dispatcher: outbox item is nil")
	}

	if item.Tracker != "simkl" {
		return nil
	}
	if model.IsReadingMediaType(item.MediaType) {
		// Simkl does not support reading scrobbles; ignore gracefully
		return nil
	}

	// 1. Fetch user tracker credentials
	auth, err := d.db.GetTrackerAuth(ctx, item.UserID, "simkl")
	if err != nil {
		return fmt.Errorf("simkl dispatcher: get tracker auth: %w", err)
	}
	if auth != nil && !auth.IsEnabled {
		return fmt.Errorf("%w: user %s has disabled Simkl authorization", contracts.ErrProviderSuspended, item.UserID)
	}
	if auth == nil {
		return fmt.Errorf("simkl dispatcher: user %s has no active Simkl authorization", item.UserID)
	}

	// 2. Decrypt access token
	rawToken, err := crypto.Decrypt(auth.AccessToken, d.encKey)
	if err != nil {
		return fmt.Errorf("simkl dispatcher: decrypt access token: %w", err)
	}

	var rawRefresh, rawClientSecret string
	if auth.RefreshToken != "" {
		if dec, decErr := crypto.Decrypt(auth.RefreshToken, d.encKey); decErr == nil {
			rawRefresh = dec
		}
	}
	if auth.ClientSecret != "" && rawRefresh != "" && auth.ExpiresAt != nil && time.Now().After(*auth.ExpiresAt) {
		rawClientSecret, err = crypto.Decrypt(auth.ClientSecret, d.encKey)
		if err != nil {
			return fmt.Errorf("simkl dispatcher: decrypt client secret: %w", err)
		}
	}

	// 3. Instantiate Simkl client (handling token refresh when expired)
	client, err := d.OpenClient(ctx, contracts.AccountBinding{
		UserID:       item.UserID,
		AccountID:    auth.ID,
		Provider:     "simkl",
		Enabled:      auth.IsEnabled,
		AccessToken:  rawToken,
		RefreshToken: rawRefresh,
		TokenExpiry:  auth.ExpiresAt,
		ClientID:     strings.TrimSpace(auth.ClientID),
		ClientSecret: rawClientSecret,
	})
	if err != nil {
		return err
	}
	return d.dispatchWithClient(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchWithClient(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if model.IsReadingMediaType(item.MediaType) {
		return contracts.ErrNotSupported
	}
	if strings.HasPrefix(item.MediaType, "rate_") {
		return d.dispatchRatingWithRequest(ctx, client, item, req)
	}
	if strings.HasPrefix(item.MediaType, "plan_") {
		return d.dispatchPlan(ctx, client, item)
	}
	if strings.HasPrefix(item.MediaType, "edit_") {
		if item.MediaType == "edit_anime" {
			return d.dispatchManualWithRequest(ctx, client, item, req)
		}
		return contracts.ErrNotSupported
	}

	// 5. Resolve media IDs
	sourceItem := *item
	evidence := &catalogResolutionEvidence{}
	ids, err := d.resolveMediaIDsWithEvidence(ctx, client, item, evidence)
	if item.MediaType == "movie" && d.db != nil && item.ID != "" && (err == nil || errors.Is(err, resolution.ErrNeedsReview)) {
		snapshot, readErr := d.db.GetUndoSnapshot(ctx, item.ID)
		if readErr != nil {
			return readErr
		}
		if snapshot != nil && !snapshot.Before.Exists && !snapshot.After.WatchStateComplete && evidence.wrongCatalog[strings.TrimPrefix(snapshot.TargetMediaID, "simkl:")] {
			target := ""
			if ids.PrimaryID() > 0 {
				target = "simkl:" + strconv.Itoa(ids.PrimaryID())
			}
			if _, forkErr := d.db.ForkSimklMovieCatalogRepair(ctx, item.UserID, item.ID, target, errors.Is(err, resolution.ErrNeedsReview)); forkErr != nil {
				return forkErr
			}
			item.TargetMediaID = snapshot.TargetMediaID
			return outbox.ErrSuperseded
		}
	}
	if simklID := ids.PrimaryID(); simklID > 0 {
		item.TargetMediaID = "simkl:" + strconv.Itoa(simklID)
	} else if ids.MAL != "" {
		item.TargetMediaID = "mal:" + ids.MAL
	} else if ids.AniList != "" {
		item.TargetMediaID = "anilist:" + ids.AniList
	}
	if item.TargetMediaID != "" && item.TargetMediaID != "unmapped" && d.db != nil && item.ID != "" {
		// Keep a resolved catalog identity visible even when the episode map
		// still requires review. This does not mark the event as synchronized.
		if saveErr := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); saveErr != nil {
			return saveErr
		}
	}
	if err != nil {
		return fmt.Errorf("simkl dispatcher: resolve media: %w", simklScopeHint(err))
	}

	var batch []model.HistoryEpisode
	if req != nil && len(req.BatchEpisodes) > 0 {
		batch = req.BatchEpisodes
	} else if d.db != nil && item.ID != "" {
		batch, err = d.db.GetHistoryBatch(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	if len(batch) == 0 && evidence.providerMapping {
		// Backfill belongs to the source season. Expanding 1..nativeEpisode
		// would incorrectly mark other seasons of an absolute-numbered anime.
		first := sourceItem.EpisodeNumber
		settings, settingsErr := d.db.GetSyncSettings(ctx, sourceItem.UserID)
		if settingsErr != nil {
			return settingsErr
		}
		if settings != nil && settings.BackfillPreviousEpisodes && sourceItem.SeasonNumber != 0 {
			first = 1
		}
		for number := first; number <= sourceItem.EpisodeNumber; number++ {
			batch = append(batch, model.HistoryEpisode{Season: sourceItem.SeasonNumber, Number: number})
		}
		if req != nil && req.HasWatchedAt {
			watchedAt := req.WatchedAt
			batch[len(batch)-1].WatchedAt = &watchedAt
		} else if sourceItem.ID != "" {
			observation, err := d.db.GetPlaybackObservation(ctx, sourceItem.ID)
			if err != nil {
				return err
			}
			if observation != nil {
				batch[len(batch)-1].WatchedAt = observation.WatchedAt
			}
		}
	}
	if len(batch) > 0 {
		mapped, err := d.mapHistoryBatch(ctx, client, &sourceItem, ids, batch, evidence)
		if err != nil {
			return err
		}
		return d.dispatchHistoryWithEpisodes(ctx, client, item, ids, mapped)
	}
	return d.dispatchHistory(ctx, client, item, ids)
}

// ReadWatchState inspects the specific episode and list status before or after a write.
func ReadWatchState(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, simklID, seasonNum int) (database.TrackerState, error) {
	state := database.TrackerState{WatchStateComplete: true}
	if simklID <= 0 {
		return state, errors.New("Simkl ID is missing")
	}
	mediaType := "shows"
	if strings.EqualFold(item.MediaType, "anime") || strings.EqualFold(item.MediaType, "plan_anime") || strings.EqualFold(item.MediaType, "edit_anime") {
		mediaType = "anime"
	}
	if strings.EqualFold(item.MediaType, "movie") || strings.EqualFold(item.MediaType, "plan_movie") || strings.EqualFold(item.MediaType, "edit_movie") {
		mediaType = "movies"
	}
	if mediaType == "shows" {
		season := seasonNum
		if season < 0 {
			season = 1
		}
		state.ProgressSeason = &season
	}
	collection, _, err := client.Sync.GetAllItems(ctx, mediaType, "all", gosimkl.WithEpisodeWatchedAt(), gosimkl.WithAllEpisodes("original"))
	if err != nil {
		return state, err
	}
	if collection == nil {
		return state, errors.New("Simkl returned no watchlist")
	}
	var entries []*gosimkl.WatchlistEntry
	switch mediaType {
	case "anime":
		entries = collection.Anime
	case "movies":
		entries = collection.Movies
	default:
		entries = collection.Shows
	}
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		show := entry.Show
		if mediaType == "movies" {
			show = entry.Movie
		}
		if show == nil || show.IDs.PrimaryID() != simklID {
			continue
		}
		state.Exists, state.Status, state.Progress = true, entry.Status, entry.WatchedEpisodesCount
		if entry.UserRating > 0 {
			score := entry.UserRating
			state.Score = &score
		}
		if mediaType == "movies" {
			state.EpisodeWatched = entry.Status == "completed" || entry.WatchedEpisodesCount > 0
			break
		}
		for _, season := range entry.Seasons {
			for _, episode := range season.Episodes {
				state.Episodes = append(state.Episodes, database.TrackerEpisode{Season: season.Number, Number: episode.Number})
				if episode.Number == item.EpisodeNumber && ((mediaType == "anime" && season.Number == nativeAnimeSeason(seasonNum)) || (mediaType != "anime" && season.Number == seasonNum)) {
					state.EpisodeWatched = true
				}
			}
		}
		break
	}
	exposed := len(state.Episodes)
	if mediaType == "anime" {
		exposed = 0
		for _, ep := range state.Episodes {
			if ep.Season == 1 {
				exposed++
			}
		}
	}
	if mediaType != "movies" && state.Progress > exposed {
		state.WatchStateComplete = false
	}
	return state, nil
}

func simklScopeHint(err error) error {
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "insufficient_scope") {
		return fmt.Errorf("Simkl token is missing media:read and/or media:write scope; disconnect Simkl and authorize again, approving both scopes: %w", err)
	}
	return err
}

// resolveMediaIDs extracts external database identifiers (AniDB, MAL, TVDB, TMDB) or searches by title.
func (d *Dispatcher) resolveMediaIDs(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) (ids gosimkl.IDs, retErr error) {
	return d.resolveMediaIDsWithEvidence(ctx, client, item, nil)
}

type catalogResolutionEvidence struct {
	wrongCatalog      map[string]bool
	animeCatalogs     map[int]*animeEpisodeCatalog
	ambiguousEpisodes bool
	providerMapping   bool
}

func (d *Dispatcher) resolveMediaIDsWithEvidence(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, evidence *catalogResolutionEvidence) (ids gosimkl.IDs, retErr error) {
	sourceItem := *item
	if evidence == nil {
		evidence = &catalogResolutionEvidence{}
	}
	rejected, err := resolution.RejectedTargets(ctx, d.db, &sourceItem, "simkl")
	if err != nil {
		return ids, err
	}
	identityTargetID := 0
	wrongCatalog := make(map[string]bool)
	if evidence != nil {
		evidence.wrongCatalog = wrongCatalog
	}
	var learnedIdentity *model.AutomaticIdentity
	rejectCatalog := func(id int) error {
		wrongCatalog[strconv.Itoa(id)] = true
		if learnedIdentity != nil && learnedIdentity.TargetID == strconv.Itoa(id) {
			if err := d.db.DeleteAutomaticIdentityByID(ctx, learnedIdentity.ID, item.UserID); err != nil {
				return fmt.Errorf("invalidate Simkl identity from a different media catalog: %w", err)
			}
			learnedIdentity, identityTargetID = nil, 0
		}
		return nil
	}
	episodeMappingNeedsReview := false
	candidateTitle, candidateYear := item.SeriesTitle, item.Year
	defer func() {
		if !episodeMappingNeedsReview || retErr != nil || ids.PrimaryID() <= 0 {
			return
		}
		applied, err := applyProviderEpisodeMapping(ctx, client, &sourceItem, item, ids.PrimaryID(), evidence)
		if err != nil {
			retErr = err
			return
		}
		if applied {
			evidence.providerMapping = true
			return
		}
		retErr = resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &sourceItem, "simkl", strconv.Itoa(ids.PrimaryID()), candidateTitle, candidateYear, 1)
		if retErr == nil {
			retErr = resolution.EpisodeMappingReviewError(d.mappingsSvc, &sourceItem, "simkl", strconv.Itoa(ids.PrimaryID()))
		}
	}()

	// 1. Personal Overrides first (including skip/ignore, multi-block, and JSON rules)
	if d.db != nil {
		res, _ := d.db.ResolveOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "simkl", item.MediaType, item.SeasonNumber, item.EpisodeNumber)
		if res.Matched {
			if res.Action == "skip" {
				return ids, fmt.Errorf("%w: skipped by user override rule", outbox.ErrSuperseded)
			}
			if res.TargetID != "" {
				if targetID, err := strconv.Atoi(res.TargetID); err == nil && targetID > 0 {
					if database.IsIdentityOnlyOverride(res.Rule) {
						identityTargetID = targetID
					} else {
						ids.Simkl = targetID
						database.ApplyOverride(item, res.Rule)
						return ids, nil
					}
				}
			}
		}
	}
	// 2. Community Mappings (AniBridge v3)
	mapped := resolution.CommunityMapping(d.mappingsSvc, item)
	if targetID, applied, err := resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, item, "simkl"); err != nil {
		return ids, err
	} else if !applied {
		episodeMappingNeedsReview = strings.EqualFold(item.MediaType, "anime")
	} else if id, err := strconv.Atoi(targetID); err == nil && id > 0 {
		if !rejected[targetID] {
			ids.Simkl = id
			return ids, nil
		}
		// The rejected target's episode coordinates are not evidence for a
		// different candidate. A new exact anime ID must establish its own map.
		item.SeasonNumber, item.EpisodeNumber = sourceItem.SeasonNumber, sourceItem.EpisodeNumber
		episodeMappingNeedsReview = strings.EqualFold(item.MediaType, "anime")
	}
	// 3. Cached Automatic Match Identity (never blocks Personal Overrides or Community Mappings)
	if identityTargetID == 0 && d.db != nil {
		if autoID, _ := d.db.FindAutomaticIdentityForItem(ctx, item.UserID, sourceItem.MediaItemID, sourceItem.SeriesTitle, "simkl", sourceItem.MediaType, sourceItem.SeasonNumber, sourceItem.EpisodeNumber); autoID != nil {
			if id, err := strconv.Atoi(autoID.TargetID); err == nil && id > 0 {
				identityTargetID = id
				learnedIdentity = autoID
			}
		}
	}

	// Search external IDs from both the Plex event and the community mapping.
	// Simkl can resolve AniList and MAL identifiers directly; TVDB IDs may be
	// season-level, so a miss falls through to title/year matching below.
	if mapped != nil && !strings.EqualFold(item.MediaType, "anime") {
		if targetID, _, ok := mapped.FindTarget("simkl", item.EpisodeNumber); ok && targetID != "" {
			ids.Simkl, _ = strconv.Atoi(targetID)
			if ids.Simkl > 0 && !rejected[targetID] {
				return ids, nil
			}
			ids.Simkl = 0
		}
	}
	tryLookup := func(source externalID) (*gosimkl.IDs, bool, error) {
		found, _, lookupErr := client.Search.FindByExternalID(ctx, source.kind, source.value, func(params url.Values) {
			if source.kind == "tmdb" {
				mediaType := "show"
				if strings.EqualFold(item.MediaType, "movie") {
					mediaType = "movie"
				}
				params.Set("type", mediaType)
			}
		})
		if lookupErr != nil {
			if !gosimkl.IsNotFound(lookupErr) {
				return nil, false, fmt.Errorf("resolve Simkl %s ID: %w", source.kind, lookupErr)
			}
		} else {
			if d.db != nil && (item.MediaType == "show" || item.MediaType == "series") && catalog.SimklSeriesIsAnime(found) {
				if err := d.db.RecordAnimeSeries(ctx, item.UserID, source.kind+":"+source.value); err != nil {
					return nil, false, err
				}
			}
			if source.kind == "tvdb" && episodeMappingNeedsReview {
				selected, probe, err := selectProviderEpisodeCandidate(ctx, client, &sourceItem, found, rejected, evidence)
				if err != nil {
					return nil, false, err
				}
				if selected != nil {
					if err := resolution.SaveIdentityOverride(ctx, d.db, &sourceItem, "simkl", strconv.Itoa(selected.IDs.PrimaryID())); err != nil {
						return nil, false, fmt.Errorf("save Simkl episode catalog identity: %w", err)
					}
					item.SeasonNumber, item.EpisodeNumber = probe.SeasonNumber, probe.EpisodeNumber
					evidence.providerMapping = true
					episodeMappingNeedsReview = false
					return &selected.IDs, true, nil
				}
			}
			for _, result := range found {
				if result != nil && result.IDs.PrimaryID() > 0 && !simklResultMatchesType(result.Type, item.MediaType) {
					if err := rejectCatalog(result.IDs.PrimaryID()); err != nil {
						return nil, false, err
					}
				}
				if result != nil && result.IDs.PrimaryID() > 0 && !rejected[strconv.Itoa(result.IDs.PrimaryID())] && simklResultMatchesType(result.Type, item.MediaType) {
					candidateTitle, candidateYear = result.Title, result.Year
					if source.mappedEpisode > 0 && result.Type == "anime" {
						item.EpisodeNumber = source.mappedEpisode
						episodeMappingNeedsReview = false
					}
					if err := resolution.SaveIdentityOverride(ctx, d.db, &sourceItem, "simkl", strconv.Itoa(result.IDs.PrimaryID())); err != nil {
						return nil, false, fmt.Errorf("save Simkl ID lookup: %w", err)
					}
					return &result.IDs, true, nil
				}
			}
		}

		// Passive redirect fallback (/redirect?service=id)
		if simklID, response, redirErr := client.Search.Redirect(ctx, source.kind, source.value); redirErr == nil && simklID > 0 && !rejected[strconv.Itoa(simklID)] {
			if !redirectMatchesType(response, simklID, item.MediaType) {
				if err := rejectCatalog(simklID); err != nil {
					return nil, false, err
				}
				return nil, false, nil
			}
			resultIDs := gosimkl.IDs{Simkl: simklID}
			if source.mappedEpisode > 0 && strings.EqualFold(item.MediaType, "anime") {
				item.EpisodeNumber = source.mappedEpisode
				episodeMappingNeedsReview = false
			}
			if err := resolution.SaveIdentityOverride(ctx, d.db, &sourceItem, "simkl", strconv.Itoa(simklID)); err != nil {
				return nil, false, fmt.Errorf("save Simkl ID lookup: %w", err)
			}
			return &resultIDs, true, nil
		}
		return nil, false, nil
	}

	externalIDs := d.externalIDs(&sourceItem, mapped)
	for _, source := range externalIDs {
		if resolvedIDs, ok, err := tryLookup(source); err != nil {
			return ids, err
		} else if ok {
			return *resolvedIDs, nil
		}
	}
	// Simkl's write endpoints resolve MAL/AniList IDs server-side. A failed
	// search/id lookup does not invalidate an authoritative seasonal episode
	// mapping, so send that external ID directly instead of falling back to title
	// search or blocking a valid scrobble for lack of a Simkl catalog ID.
	for _, source := range externalIDs {
		if source.mappedEpisode <= 0 {
			continue
		}
		switch source.kind {
		case "mal":
			ids.MAL = source.value
		case "anilist":
			ids.AniList = source.value
		default:
			continue
		}
		item.EpisodeNumber = source.mappedEpisode
		episodeMappingNeedsReview = false
		return ids, nil
	}
	for _, candidateID := range []string{sourceItem.TargetMediaID, sourceItem.MediaItemID} {
		if strings.HasPrefix(candidateID, "simkl:") {
			if simklID, err := strconv.Atoi(strings.TrimPrefix(candidateID, "simkl:")); err == nil && simklID > 0 && !rejected[strconv.Itoa(simklID)] && !wrongCatalog[strconv.Itoa(simklID)] {
				ids.Simkl = simklID
				if strings.HasPrefix(sourceItem.MediaItemID, "simkl:") {
					episodeMappingNeedsReview = false
				}
				return ids, nil
			}
		}
	}
	if identityTargetID > 0 && !rejected[strconv.Itoa(identityTargetID)] && !wrongCatalog[strconv.Itoa(identityTargetID)] {
		ids.Simkl = identityTargetID
		return ids, nil
	}

	searchItem := sourceItem
	if catalogEntry, year := d.catalogTitles(ctx, externalIDs); catalogEntry != nil {
		mapped = catalogEntry
		searchItem.Year = year

		crossIDs := make([]externalID, 0, 3)
		if catalogEntry.MALID > 0 {
			crossIDs = append(crossIDs, externalID{kind: "mal", value: strconv.Itoa(catalogEntry.MALID)})
		}
		if catalogEntry.AniListID > 0 {
			crossIDs = append(crossIDs, externalID{kind: "anilist", value: strconv.Itoa(catalogEntry.AniListID)})
		}
		if catalogEntry.AniDBID != "" {
			crossIDs = append(crossIDs, externalID{kind: "anidb", value: catalogEntry.AniDBID})
		}
		for _, cross := range crossIDs {
			alreadyTried := false
			for _, ext := range externalIDs {
				if ext.kind == cross.kind && ext.value == cross.value {
					alreadyTried = true
					break
				}
			}
			if alreadyTried {
				continue
			}
			if resolvedIDs, ok, err := tryLookup(cross); err != nil {
				return ids, err
			} else if ok {
				return *resolvedIDs, nil
			}
		}
	}
	queries, lookupErr := resolution.SourceTitleVariants(ctx, d.db, &searchItem, mapped)
	if lookupErr != nil {
		return ids, fmt.Errorf("load source titles: %w", lookupErr)
	}
	if len(queries) == 0 {
		return ids, errors.New("cannot resolve anime: both MediaItemID and SeriesTitle are empty")
	}
	mediaType := "tv"
	switch strings.ToLower(item.MediaType) {
	case "anime":
		mediaType = "anime"
	case "movie":
		mediaType = "movie"
	}
	allResults := make([]*gosimkl.SearchResult, 0, 20)
	candidates := make([]resolution.Candidate, 0, 20)
	seenIDs := make(map[string]struct{})
	var lastSearchErr error
	for _, query := range queries {
		results, _, searchErr := client.Search.Search(ctx, mediaType, query, gosimkl.WithSearchLimit(10))
		if searchErr != nil {
			lastSearchErr = searchErr
			continue
		}
		for _, result := range results {
			if result == nil || result.IDs.PrimaryID() <= 0 || (result.Type != "" && !simklResultMatchesType(result.Type, item.MediaType)) {
				continue
			}
			id := strconv.Itoa(result.IDs.PrimaryID())
			if _, exists := seenIDs[id]; exists {
				continue
			}
			seenIDs[id] = struct{}{}
			allResults = append(allResults, result)
			titles := []string{}
			if result.EnTitle != "" && !strings.EqualFold(result.EnTitle, result.Title) {
				titles = append(titles, result.EnTitle)
			}
			candidateType := result.Type
			if candidateType == "" {
				candidateType = mediaType // The search endpoint itself is type-scoped.
			}
			candidates = append(candidates, resolution.Candidate{ID: id, Title: result.Title, Titles: titles, Year: result.Year, Type: candidateType})
		}
	}
	if len(candidates) == 0 {
		if lastSearchErr != nil {
			return ids, fmt.Errorf("search Simkl titles %q: %w", strings.Join(queries, " | "), lastSearchErr)
		}
		if episodeMappingNeedsReview {
			if err := resolution.CreateEpisodeMappingReview(ctx, d.db, item, "simkl"); err != nil {
				return ids, err
			}
			return ids, resolution.EpisodeMappingReviewError(d.mappingsSvc, &sourceItem, "simkl", "")
		}
		_, reviewErr := resolution.ResolveWithAliases(ctx, d.db, &searchItem, "simkl", queries[0], queries[1:], nil)
		return ids, reviewErr
	}
	selected, err := resolution.ResolveWithAliases(ctx, d.db, &searchItem, "simkl", queries[0], queries[1:], candidates)
	if err != nil {
		return ids, err
	}
	for _, result := range allResults {
		if result != nil && strconv.Itoa(result.IDs.PrimaryID()) == selected {
			candidateTitle, candidateYear = result.Title, result.Year
			return result.IDs, nil
		}
	}
	return ids, fmt.Errorf("selected Simkl item %s disappeared from search results", selected)
}

func simklResultMatchesType(resultType, mediaType string) bool {
	resultType = strings.ToLower(strings.TrimSpace(resultType))
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		return resultType == "movie"
	case "anime":
		return resultType == "anime" || resultType == "tv"
	default:
		return resultType == "tv" || resultType == "show"
	}
}
