package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/catalogcache"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/builtin"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/policy"
	"github.com/dango-service/dango/internal/providers/registry"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
	"github.com/google/uuid"
)

// MultiDispatcher routes outbox tasks to registered tracker modules via the provider registry.
type MultiDispatcher struct {
	db           *database.DB
	encKey       []byte
	registry     *registry.ProviderRegistry
	builtins     *builtin.BuiltinModules
	httpClient   *http.Client
	catalogCache *catalogcache.Store
	mappingsSvc  *mappings.Service
	anilistOpts  []goanilist.ClientOption
	malOpts      []gomal.ClientOption
}

// NewMultiDispatcher creates and configures dispatchers for all supported tracking services,
// registering them into an internal ProviderRegistry.
func NewMultiDispatcher(
	db *database.DB,
	encKey []byte,
	httpClient *http.Client,
	anilistOpts []goanilist.ClientOption,
	malOpts []gomal.ClientOption,
	traktOpts []gotrakt.ClientOption,
	simklOpts []gosimkl.ClientOption,
) *MultiDispatcher {
	reg := registry.New()
	builtins, err := builtin.RegisterBuiltinTrackers(reg, db, encKey, httpClient, nil, anilistOpts, malOpts, traktOpts, simklOpts)
	if err != nil {
		// Registration failure of built-in modules in a valid environment indicates programmer error
		panic(fmt.Sprintf("failed to register builtin tracker modules: %v", err))
	}

	return &MultiDispatcher{
		db:          db,
		encKey:      encKey,
		registry:    reg,
		builtins:    builtins,
		httpClient:  httpClient,
		anilistOpts: anilistOpts,
		malOpts:     malOpts,
	}
}

// Registry returns the underlying ProviderRegistry for discovery and inspection.
func (m *MultiDispatcher) Registry() *registry.ProviderRegistry {
	return m.registry
}

// TrackerAliasResolver exposes canonical tracker ID resolution and alias mappings
// for outbox queue serialization.
func (m *MultiDispatcher) TrackerAliasResolver() (func(string) (string, bool), map[string]string) {
	if m == nil || m.registry == nil {
		return nil, nil
	}
	return m.registry.ResolveTrackerID, m.registry.TrackerAliases()
}

// SetMappingsService injects the optional community mappings service into all underlying dispatchers.
func (m *MultiDispatcher) SetMappingsService(svc *mappings.Service) {
	m.mappingsSvc = svc
	if m.builtins != nil {
		if m.builtins.Simkl != nil {
			m.builtins.Simkl.SetMappingsService(svc)
		}
		if m.builtins.Trakt != nil {
			m.builtins.Trakt.SetMappingsService(svc)
		}
		if m.builtins.MAL != nil {
			m.builtins.MAL.SetMappingsService(svc)
		}
		if m.builtins.AniList != nil {
			m.builtins.AniList.SetMappingsService(svc)
		}
		if m.builtins.Catalog != nil {
			if sc, ok := m.builtins.Catalog.(interface{ SetMappingsService(*mappings.Service) }); ok {
				sc.SetMappingsService(svc)
			}
		}
	}
}

// SetCatalogCache attaches the persistent catalog_cache.db store across the dispatcher and shared catalog.
func (m *MultiDispatcher) SetCatalogCache(store *catalogcache.Store) {
	m.catalogCache = store
	if m.builtins != nil && m.builtins.Catalog != nil {
		if sc, ok := m.builtins.Catalog.(interface{ SetCacheStore(*catalogcache.Store) }); ok {
			sc.SetCacheStore(store)
		}
	}
}

// IsEligible reports whether an outbox task currently satisfies provider, capability,
// account, and route-level eligibility without opening credentials or executing remote I/O.
func (m *MultiDispatcher) IsEligible(ctx context.Context, item *model.OutboxItem) (bool, error) {
	if item == nil {
		return false, nil
	}
	_, _, _, err := m.checkEligibility(ctx, item)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, contracts.ErrProviderSuspended) {
		return false, nil
	}
	// Repository errors or unsupported/unknown tasks must be picked up by the worker
	// so they retry or transition explicitly rather than lingering invisibly.
	return true, nil
}

func (m *MultiDispatcher) checkEligibility(
	ctx context.Context,
	item *model.OutboxItem,
) (contracts.TrackerModule, contracts.ProviderDescriptor, *model.TrackerAuth, error) {
	canonical, ok := m.registry.ResolveTrackerID(item.Tracker)
	if !ok {
		return nil, contracts.ProviderDescriptor{}, nil, fmt.Errorf("%w: unrecognized tracker service %q", contracts.ErrNotSupported, item.Tracker)
	}
	trackerMod, ok := m.registry.GetTracker(canonical)
	if !ok || trackerMod == nil {
		return nil, contracts.ProviderDescriptor{}, nil, fmt.Errorf("%w: unrecognized tracker service %q", contracts.ErrNotSupported, item.Tracker)
	}
	desc := trackerMod.Describe()
	if !desc.Available {
		return nil, desc, nil, fmt.Errorf("%w: tracker %q is currently unavailable", contracts.ErrProviderSuspended, item.Tracker)
	}

	op, baseMedia := parseOutboxOperation(item.MediaType)
	if baseMedia != "" && !descriptorSupportsMedia(desc, baseMedia) {
		return nil, desc, nil, fmt.Errorf("%w: tracker %q does not support media type %q", contracts.ErrNotSupported, canonical, baseMedia)
	}
	switch op {
	case "rating":
		if !desc.Capabilities.SupportsRatings {
			return nil, desc, nil, fmt.Errorf("%w: tracker %q does not support ratings", contracts.ErrNotSupported, canonical)
		}
	case "watchlist":
		if !desc.Capabilities.SupportsWatchlist {
			return nil, desc, nil, fmt.Errorf("%w: tracker %q does not support watchlist updates", contracts.ErrNotSupported, canonical)
		}
	case "progress":
		// Reject explicitly non-progress modules (e.g. ratings/watchlist-only descriptors);
		// minimal test descriptors declaring only MediaTypes still use core Execute.
		hasAnyFeatureFlag := desc.Capabilities.SupportsProgress || desc.Capabilities.SupportsScrobble || desc.Capabilities.SupportsRatings || desc.Capabilities.SupportsWatchlist
		if hasAnyFeatureFlag && !desc.Capabilities.SupportsProgress && !desc.Capabilities.SupportsScrobble {
			return nil, desc, nil, fmt.Errorf("%w: tracker %q does not support progress updates", contracts.ErrNotSupported, canonical)
		}
	case "edit":
		hasAnyFeatureFlag := desc.Capabilities.SupportsProgress || desc.Capabilities.SupportsScrobble || desc.Capabilities.SupportsRatings || desc.Capabilities.SupportsWatchlist || desc.Capabilities.SupportsManualEdits
		if hasAnyFeatureFlag && !desc.Capabilities.SupportsManualEdits {
			return nil, desc, nil, fmt.Errorf("%w: tracker %q does not support manual edits", contracts.ErrNotSupported, canonical)
		}
		if canonical == "simkl" && baseMedia != "" && baseMedia != "anime" {
			return nil, desc, nil, fmt.Errorf("%w: tracker %q only supports manual edits for anime", contracts.ErrNotSupported, canonical)
		}
	}

	var auth *model.TrackerAuth
	if m.db != nil {
		var err error
		if op == "watchlist" {
			enabled, err := m.db.WatchlistIntentPolicyEnabled(ctx, item.ID)
			if err != nil {
				return nil, desc, nil, err
			}
			if !enabled {
				return nil, desc, nil, fmt.Errorf("%w: watchlist source policy is disabled or its binding changed", contracts.ErrProviderSuspended)
			}
		}
		if op == "progress" {
			if strings.HasPrefix(item.IdempotencyKey, model.DirectVideoKeyPrefix) {
				allowed, err := m.db.EventAPIRouteEnabled(ctx, item.ID, item.UserID, baseMedia, canonical)
				if err != nil {
					return nil, desc, nil, err
				}
				if !allowed {
					return nil, desc, nil, fmt.Errorf("%w: direct activity route disabled", contracts.ErrProviderSuspended)
				}
			}
			enabled, err := m.db.SiloEventRouteEnabled(ctx, item)
			if err != nil {
				return nil, desc, nil, fmt.Errorf("read Silo library route: %w", err)
			}
			if !enabled {
				return nil, desc, nil, fmt.Errorf("%w: Silo source library route is disabled or its profile changed", contracts.ErrProviderSuspended)
			}
		}
		auth, err = lookupTrackerAuth(ctx, m.db, item.UserID, desc, item.Tracker)
		if err != nil {
			return nil, desc, nil, fmt.Errorf("sync dispatcher: read tracker auth for %q: %w", canonical, err)
		}
		if auth == nil {
			return nil, desc, nil, fmt.Errorf("%w: tracker %q is not configured for user %s", contracts.ErrProviderSuspended, item.Tracker, item.UserID)
		}
		if !auth.IsEnabled {
			return nil, desc, auth, fmt.Errorf("%w: tracker %q is disabled for user %s", contracts.ErrProviderSuspended, item.Tracker, item.UserID)
		}
		routeEnabled, err := policy.RouteEnabled(ctx, m.db, auth, canonical, op, baseMedia)
		if err != nil {
			return nil, desc, auth, fmt.Errorf("sync dispatcher: read sync route: %w", err)
		}
		if routeEnabled && op == "progress" && model.IsReadingMediaType(baseMedia) && (canonical == "anilist" || canonical == "myanimelist") {
			routeEnabled, err = m.db.EventAPIRouteEnabled(ctx, item.ID, item.UserID, baseMedia, canonical)
			if err != nil {
				return nil, desc, auth, fmt.Errorf("sync dispatcher: read api token reading route: %w", err)
			}
		}
		if !routeEnabled {
			return nil, desc, auth, fmt.Errorf("%w: %s sync is disabled on tracker %q for user %s", contracts.ErrProviderSuspended, baseMedia, item.Tracker, item.UserID)
		}
	}

	return trackerMod, desc, auth, nil
}

func lookupTrackerAuth(ctx context.Context, db *database.DB, userID string, desc contracts.ProviderDescriptor, rawTracker string) (*model.TrackerAuth, error) {
	candidates := make([]string, 0, 2+len(desc.Aliases))
	seen := make(map[string]struct{}, 2+len(desc.Aliases))
	addCandidate := func(name string) {
		n := strings.ToLower(strings.TrimSpace(name))
		if n == "" {
			return
		}
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		candidates = append(candidates, n)
	}
	addCandidate(desc.ID)
	addCandidate(rawTracker)
	for _, alias := range desc.Aliases {
		addCandidate(alias)
	}

	for _, name := range candidates {
		auth, err := db.GetTrackerAuth(ctx, userID, name)
		if err != nil {
			return nil, err
		}
		if auth != nil {
			return auth, nil
		}
	}
	return nil, nil
}

func parseOutboxOperation(mediaType string) (op, baseMedia string) {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	switch {
	case strings.HasPrefix(mt, "rate_"):
		return "rating", strings.TrimPrefix(mt, "rate_")
	case strings.HasPrefix(mt, "edit_"):
		return "edit", strings.TrimPrefix(mt, "edit_")
	case strings.HasPrefix(mt, "plan_"):
		return "watchlist", strings.TrimPrefix(mt, "plan_")
	default:
		return "progress", mt
	}
}

func descriptorSupportsMedia(desc contracts.ProviderDescriptor, baseMedia string) bool {
	if baseMedia == "" {
		return true
	}
	if desc.Capabilities.SupportsMediaType(contracts.MediaType(baseMedia)) {
		return true
	}
	switch baseMedia {
	case "series":
		return desc.Capabilities.SupportsMediaType(contracts.MediaTypeShow)
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return desc.Capabilities.SupportsMediaType(contracts.MediaTypeManga) ||
			desc.Capabilities.SupportsMediaType(contracts.MediaTypeNovel)
	}
	return false
}

// Dispatch executes the synchronization task against the designated tracker via the provider registry.
func (m *MultiDispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) error {
	if item == nil {
		return nil
	}
	if m.db != nil && strings.HasPrefix(item.MediaType, "plan_") {
		eligible, err := m.db.WatchlistIntentEligible(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("read local watchlist intent: %w", err)
		}
		if !eligible {
			return outbox.ErrSuperseded
		}
	}

	trackerMod, desc, auth, err := m.checkEligibility(ctx, item)
	if err != nil {
		return err
	}
	private, err := m.adultContentPolicy(ctx, item, desc.ID)
	if err != nil {
		return err
	}
	if m.db != nil && strings.HasPrefix(item.MediaType, "rate_") {
		if _, aware := trackerMod.(contracts.RatingPolicyProvider); !aware {
			settings, err := m.db.RatingPolicySettings(ctx, item.UserID)
			if err != nil {
				return err
			}
			for _, setting := range settings {
				if setting.Scope == "tracker" && setting.Key == desc.ID {
					return fmt.Errorf("%w: tracker %s does not implement native-entry rating policies", contracts.ErrNotSupported, desc.ID)
				}
			}
		}
	}

	progress := item.EpisodeNumber
	watchedAt := item.CreatedAt
	hasWatchedAt := !watchedAt.IsZero()
	historical := false
	sourceKey := ""
	var batchEpisodes []model.HistoryEpisode
	var score float64
	hasScore := false
	completionCheckRequired := item.CompletionCheckRequired
	manualStatus := ""

	if m.db != nil {
		// Load observation if present to preserve exact source timestamps or unknown dates
		obs, obsErr := m.db.GetPlaybackObservation(ctx, item.ID)
		if obsErr != nil {
			return fmt.Errorf("outbox: read playback observation for %s: %w", item.ID, obsErr)
		}
		if obs != nil {
			sourceKey = obs.SourceKey
			historical = obs.Historical
			if obs.WatchedAt != nil {
				watchedAt = *obs.WatchedAt
				hasWatchedAt = true
			} else {
				watchedAt = time.Time{}
				hasWatchedAt = false
			}
		}

		// Load historical batch episodes if present
		batch, batchErr := m.db.GetHistoryBatch(ctx, item.ID)
		if batchErr != nil {
			return fmt.Errorf("outbox: read history batch for %s: %w", item.ID, batchErr)
		}
		if len(batch) > 0 {
			batchEpisodes = batch
		}

		// Load rating change if present
		rc, rcErr := m.db.GetRatingChange(ctx, item.ID)
		if rcErr != nil {
			return fmt.Errorf("outbox: read rating change for %s: %w", item.ID, rcErr)
		}
		if rc != nil {
			score = rc.Score
			hasScore = true
			if rc.RequireCompleted {
				completionCheckRequired = true
			}
		}

		if strings.HasPrefix(item.MediaType, "edit_") && item.ID != "" {
			desired, manErr := m.db.GetManualCorrection(ctx, item.ID)
			if manErr == nil {
				manualStatus = desired
			} else if !strings.Contains(manErr.Error(), "was not found") {
				return fmt.Errorf("outbox: read manual correction for %s: %w", item.ID, manErr)
			}
		}
	}

	// Before opening an account or executing remote mutations, enforce frozen snapshot invariants (MOD-T03, MOD-U03).
	var snapshot *database.UndoSnapshot
	if m.db != nil {
		snap, err := m.db.GetUndoSnapshot(ctx, item.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("outbox: load undo snapshot for %s: %w", item.ID, err)
		}
		snapshot = snap
		if snapshot != nil && snapshot.TargetMediaID != "" {
			if item.TargetMediaID != "" && item.TargetMediaID != "unmapped" && item.TargetMediaID != snapshot.TargetMediaID {
				return fmt.Errorf("resolved target %q contradicts immutable undo snapshot target %q", item.TargetMediaID, snapshot.TargetMediaID)
			}
			// Pin the frozen target from the immutable snapshot so retries or modules cannot mutate a different entity (MOD-U03)
			item.TargetMediaID = snapshot.TargetMediaID
		}
	}

	binding, err := m.buildAccountBinding(desc.ID, item.UserID, auth)
	if err != nil {
		return err
	}
	account, err := trackerMod.OpenAccount(ctx, binding)
	if err != nil {
		return err
	}

	videoFormat := item.VideoFormat
	if m.db != nil && videoFormat == "" {
		videoFormat, err = m.db.GetVideoFormat(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("outbox: read video format: %w", err)
		}
	}
	item.VideoFormat = videoFormat
	req := contracts.SyncRequest{
		EventID:                 item.ID,
		IdempotencyKey:          item.IdempotencyKey,
		UserID:                  item.UserID,
		MediaType:               item.MediaType,
		VideoFormat:             videoFormat,
		MediaItemID:             item.MediaItemID,
		SeriesTitle:             item.SeriesTitle,
		Year:                    item.Year,
		SeasonNumber:            item.SeasonNumber,
		EpisodeNumber:           item.EpisodeNumber,
		TargetMediaID:           item.TargetMediaID,
		Progress:                progress,
		VolumeNumber:            item.VolumeNumber,
		Private:                 private,
		Score:                   score,
		HasScore:                hasScore,
		ReceivedAt:              item.CreatedAt,
		WatchedAt:               watchedAt,
		HasWatchedAt:            hasWatchedAt,
		Historical:              historical,
		SourceKey:               sourceKey,
		Status:                  manualStatus,
		CompletionCheckRequired: completionCheckRequired,
		SeasonFullyWatched:      item.SeasonFullyWatched,
		BatchEpisodes:           batchEpisodes,
	}

	result, err := account.Execute(ctx, req)
	if result.NeedsReview || result.Status == contracts.SyncNeedsReview || errors.Is(err, contracts.ErrNeedsReview) {
		if !result.ReviewAlreadyRecorded && m.db != nil {
			if reviewErr := m.createCandidateReview(ctx, item, result); reviewErr != nil {
				return fmt.Errorf("outbox: persist review candidate: %w", reviewErr)
			}
		}
		if err != nil && errors.Is(err, contracts.ErrNeedsReview) {
			return err
		}
		msg := result.ReviewReason
		if msg == "" {
			msg = result.Message
		}
		if msg == "" {
			msg = "provider requires review"
		}
		return fmt.Errorf("%w: %s", contracts.ErrNeedsReview, msg)
	}
	if err != nil {
		return err
	}

	switch result.Status {
	case contracts.SyncApplied, contracts.SyncAlreadySatis:
		if m.db != nil {
			// Enforce immutable snapshot target consistency if a new target was resolved (MOD-S05)
			if snapshot != nil && snapshot.TargetMediaID != "" && result.RemoteID != "" && snapshot.TargetMediaID != result.RemoteID {
				return fmt.Errorf("resolved target %q contradicts immutable undo snapshot target %q", result.RemoteID, snapshot.TargetMediaID)
			}

			// Durable target update with failure checking (MOD-S04)
			if result.RemoteID != "" && item.ID != "" {
				res, updateErr := m.db.SQLDB().ExecContext(ctx, "UPDATE sync_outbox SET target_media_id = ? WHERE id = ?", result.RemoteID, item.ID)
				if updateErr != nil {
					return fmt.Errorf("outbox: persist resolved target %s: %w", result.RemoteID, updateErr)
				}
				rows, rowsErr := res.RowsAffected()
				if rowsErr != nil {
					return fmt.Errorf("outbox: check target rows affected: %w", rowsErr)
				}
				if rows == 0 {
					var count int
					if err := m.db.SQLDB().QueryRowContext(ctx, "SELECT count(*) FROM sync_outbox WHERE id = ?", item.ID).Scan(&count); err != nil {
						return fmt.Errorf("outbox: verify task existence %s: %w", item.ID, err)
					}
					if count > 0 {
						return fmt.Errorf("outbox: task %s failed to update resolved target", item.ID)
					}
				}
			}
		}
		if result.RemoteID != "" {
			item.TargetMediaID = result.RemoteID
		}
		if m.db != nil && !strings.HasPrefix(item.MediaType, "rate_") {
			var remoteScore *float64
			if result.RemoteState != nil {
				remoteScore = result.RemoteState.Score
			}
			if remoteScore == nil {
				if snapshot, err := m.db.GetUndoSnapshot(ctx, item.ID); err == nil && snapshot != nil {
					remoteScore = snapshot.After.Score
				}
			}
			if remoteScore != nil {
				if err := m.db.ObserveRatingGroup(ctx, item, remoteScore); err != nil {
					log.Printf("[WARN] [OUTBOX] rating group observation failed tracker=%s: %v", item.Tracker, err)
				}
			}
			m.syncConfirmedLibraryEntry(ctx, item, result)
		}
		return nil
	case contracts.SyncDeferred:
		if result.RetryAfter > 0 {
			return &contracts.RateLimitError{
				Delay: result.RetryAfter,
				Err:   errors.New(result.Message),
			}
		}
		msg := result.Message
		if msg == "" {
			msg = "provider deferred sync execution"
		}
		return fmt.Errorf("%w: %s", contracts.ErrRateLimited, msg)
	case contracts.SyncNotSupported:
		msg := result.Message
		if msg == "" {
			msg = "operation not supported by provider"
		}
		return fmt.Errorf("%w: %s", contracts.ErrNotSupported, msg)
	case contracts.SyncFailed:
		msg := result.Message
		if msg == "" {
			msg = "provider sync execution failed"
		}
		return fmt.Errorf("sync failed: %s", msg)
	default:
		return fmt.Errorf("provider returned invalid or unrecognized sync status: %q", result.Status)
	}
}

func (m *MultiDispatcher) createCandidateReview(ctx context.Context, item *model.OutboxItem, result contracts.SyncResult) error {
	if m.db == nil {
		return nil
	}
	candidateID := result.RemoteID
	if candidateID == "" {
		candidateID = item.TargetMediaID
	}
	parts := strings.SplitN(candidateID, ":", 2)
	if len(parts) == 2 {
		candidateID = parts[1]
	}
	sourceProvider, sourceID := "library", item.MediaItemID
	srcParts := strings.SplitN(item.MediaItemID, ":", 2)
	if len(srcParts) == 2 {
		sourceProvider, sourceID = srcParts[0], srcParts[1]
	}
	seriesTitle := item.SeriesTitle
	if seriesTitle == "" {
		seriesTitle = item.MediaItemID
	}
	season := item.SeasonNumber
	if season < 0 {
		season = 1
	}
	episode := item.EpisodeNumber
	if episode < 1 {
		episode = 1
	}
	scopeJSON, err := json.Marshal(map[string]any{
		"idempotency_key":      item.IdempotencyKey,
		"media_type":           item.MediaType,
		"video_format":         item.VideoFormat,
		"source_media_item_id": item.MediaItemID,
		"source_year":          item.Year,
	})
	if err != nil {
		return fmt.Errorf("outbox: marshal review scope: %w", err)
	}
	candidateTitle := result.CandidateTitle
	if candidateTitle == "" {
		candidateTitle = seriesTitle
	}
	proposedSrcRange := result.ProposedSourceRange
	if proposedSrcRange == "" {
		if episode > 0 {
			proposedSrcRange = fmt.Sprintf("%d-%d", episode, episode)
		} else {
			proposedSrcRange = "1"
		}
	}
	proposedTargetRange := result.ProposedTargetRange
	if proposedTargetRange == "" {
		if episode > 0 {
			proposedTargetRange = fmt.Sprintf("%d-%d", episode, episode)
		} else {
			proposedTargetRange = "1"
		}
	}
	confidence := result.Confidence
	if confidence <= 0 {
		confidence = 0.5
	}
	rev := &model.ReviewItem{
		ID:                  uuid.NewString(),
		UserID:              item.UserID,
		SeriesTitle:         seriesTitle,
		SourceProvider:      sourceProvider,
		SourceID:            sourceID,
		SourceScope:         string(scopeJSON),
		Season:              season,
		Episode:             episode,
		TargetProvider:      item.Tracker,
		CandidateTargetID:   candidateID,
		CandidateTitle:      candidateTitle,
		ProposedSrcRange:    proposedSrcRange,
		ProposedTargetRange: proposedTargetRange,
		TargetRange:         proposedTargetRange,
		Confidence:          confidence,
		Status:              "pending",
	}
	return m.db.CreateReview(ctx, rev)
}

func (m *MultiDispatcher) buildAccountBinding(provider, userID string, auth *model.TrackerAuth) (contracts.AccountBinding, error) {
	binding := contracts.AccountBinding{
		UserID:      userID,
		Provider:    provider,
		Enabled:     true,
		Credentials: map[string]string{},
	}
	if auth == nil {
		return binding, nil
	}
	rawAccess, err := m.decryptSecret(auth.AccessToken, "access token")
	if err != nil {
		return contracts.AccountBinding{}, err
	}
	rawRefresh, err := m.decryptSecret(auth.RefreshToken, "refresh token")
	if err != nil {
		return contracts.AccountBinding{}, err
	}
	rawSecret, err := m.decryptSecret(auth.ClientSecret, "client secret")
	if err != nil {
		return contracts.AccountBinding{}, err
	}
	binding.AccountID = auth.ID
	binding.Enabled = auth.IsEnabled
	binding.AccessToken = rawAccess
	binding.RefreshToken = rawRefresh
	binding.TokenExpiry = auth.ExpiresAt
	binding.ClientID = strings.TrimSpace(auth.ClientID)
	binding.ClientSecret = rawSecret
	binding.RedirectURI = strings.TrimSpace(auth.RedirectURI)
	binding.Credentials["access_token"] = rawAccess
	binding.Credentials["refresh_token"] = rawRefresh
	binding.Credentials["client_id"] = binding.ClientID
	binding.Credentials["client_secret"] = rawSecret
	binding.Credentials["redirect_uri"] = binding.RedirectURI
	return binding, nil
}

func (m *MultiDispatcher) decryptSecret(value, field string) (string, error) {
	if value == "" {
		return "", nil
	}
	if len(m.encKey) == 0 {
		return value, nil
	}
	decrypted, err := crypto.Decrypt(value, m.encKey)
	if err != nil {
		return "", fmt.Errorf("outbox: decrypt %s: %w", field, err)
	}
	return decrypted, nil
}

// Ensure MultiDispatcher implements outbox.Dispatcher and outbox.EligibilityChecker interfaces.
var (
	_ outbox.Dispatcher         = (*MultiDispatcher)(nil)
	_ outbox.EligibilityChecker = (*MultiDispatcher)(nil)
)
