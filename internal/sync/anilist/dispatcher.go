package anilist

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	"github.com/dango-service/dango/internal/sync/matcher"
	"github.com/dango-service/dango/internal/sync/resolution"
	"github.com/dango-service/go-anilist"
)

// Dispatcher processes Outbox synchronization tasks targeted for AniList.co.
type Dispatcher struct {
	db            *database.DB
	encKey        []byte
	rawHTTPClient *http.Client
	httpClient    *http.Client
	clientOpts    []anilist.ClientOption
	mappingsSvc   *mappings.Service
	userIDCache   sync.Map
}

// NewDispatcher creates a new AniList scrobble dispatcher.
func NewDispatcher(db *database.DB, encKey []byte, httpClient *http.Client, clientOpts ...anilist.ClientOption) *Dispatcher {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	rateLimitedClient := *httpClient
	rateLimitedClient.Transport = newRateLimitTransport(httpClient.Transport)
	return &Dispatcher{
		db:            db,
		encKey:        encKey,
		rawHTTPClient: httpClient,
		httpClient:    &rateLimitedClient,
		clientOpts:    clientOpts,
	}
}

// HTTPClient returns the configured rate-limited HTTP client.
func (d *Dispatcher) HTTPClient() *http.Client { return d.httpClient }

// RawHTTPClient returns the raw HTTP client provided at construction.
func (d *Dispatcher) RawHTTPClient() *http.Client { return d.rawHTTPClient }

// ClientOpts returns configured SDK client options.
func (d *Dispatcher) ClientOpts() []anilist.ClientOption {
	return append([]anilist.ClientOption(nil), d.clientOpts...)
}

// SetMappingsService injects the optional community cross-reference mapping service.
func (d *Dispatcher) SetMappingsService(svc *mappings.Service) {
	d.mappingsSvc = svc
}

func isReadingMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return true
	}
	return false
}

// OpenClient instantiates an authenticated AniList client from an AccountBinding.
func (d *Dispatcher) OpenClient(_ context.Context, binding contracts.AccountBinding) (*anilist.Client, error) {
	if !binding.Enabled && binding.AccountID != "" {
		return nil, fmt.Errorf("%w: user %s has disabled AniList authorization", contracts.ErrProviderSuspended, binding.UserID)
	}
	rawToken := bridge.BindingSecret(binding.AccessToken, binding.Credentials, "access_token")
	if rawToken == "" {
		return nil, fmt.Errorf("anilist dispatcher: user %s has no active AniList authorization", binding.UserID)
	}
	opts := append([]anilist.ClientOption{anilist.WithToken(rawToken)}, d.clientOpts...)
	return anilist.NewClient(d.httpClient, opts...), nil
}

// ExecuteSync executes a canonical SyncRequest against an open AniList client.
func (d *Dispatcher) ExecuteSync(ctx context.Context, client *anilist.Client, binding contracts.AccountBinding, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if client == nil {
		return contracts.SyncResult{Status: contracts.SyncFailed, Message: "anilist dispatcher: client is required"}, errors.New("anilist dispatcher: client is required")
	}
	item := bridge.OutboxItemFromSyncRequest("anilist", binding.UserID, req)
	err := withRetryAfter(d.dispatchWithClient(ctx, client, item, &req))
	return bridge.SyncResultFromError(item.TargetMediaID, err)
}

// Dispatch executes an outbox progress synchronization task towards AniList.
func (d *Dispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) (dispatchErr error) {
	defer func() { dispatchErr = withRetryAfter(dispatchErr) }()
	if item == nil {
		return errors.New("anilist dispatcher: outbox item is nil")
	}

	if item.Tracker != "anilist" {
		return nil
	}
	// 1. Fetch user tracker credentials
	auth, err := d.db.GetTrackerAuth(ctx, item.UserID, "anilist")
	if err != nil {
		return fmt.Errorf("anilist dispatcher: get tracker auth: %w", err)
	}
	if auth != nil && !auth.IsEnabled {
		return fmt.Errorf("%w: user %s has disabled AniList authorization", contracts.ErrProviderSuspended, item.UserID)
	}
	if auth == nil {
		return fmt.Errorf("anilist dispatcher: user %s has no active AniList authorization", item.UserID)
	}

	// 2. Decrypt access token
	rawToken, err := crypto.Decrypt(auth.AccessToken, d.encKey)
	if err != nil {
		return fmt.Errorf("anilist dispatcher: decrypt access token: %w", err)
	}

	// 3. Instantiate AniList client
	client, err := d.OpenClient(ctx, contracts.AccountBinding{
		UserID:      item.UserID,
		AccountID:   auth.ID,
		Provider:    "anilist",
		Enabled:     auth.IsEnabled,
		AccessToken: rawToken,
	})
	if err != nil {
		return err
	}
	return d.dispatchWithClient(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchWithClient(ctx context.Context, client *anilist.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if strings.HasPrefix(item.MediaType, "rate_") {
		return d.dispatchRatingWithRequest(ctx, client, item, req)
	}
	if strings.HasPrefix(item.MediaType, "edit_") {
		return d.dispatchManualWithRequest(ctx, client, item, req)
	}
	if strings.HasPrefix(item.MediaType, "plan_") {
		return d.dispatchPlan(ctx, client, item, req)
	}

	// 4. Resolve AniList Media ID
	media, err := d.resolveMedia(ctx, client, item)
	if err != nil {
		return fmt.Errorf("anilist dispatcher: resolve media: %w", err)
	}
	if model.IsReadingMediaType(item.MediaType) {
		if err := d.db.SaveNovelCatalogLookup(ctx, item, "anilist", strconv.Itoa(media.ID)); err != nil {
			return err
		}
	}
	if strings.EqualFold(item.MediaType, "anime") {
		total := 0
		if media.Episodes != nil {
			total = *media.Episodes
		}
		_ = d.db.UpsertCatalogEpisodeCount(ctx, "anilist", strconv.Itoa(media.ID), total, string(media.Status))
	}
	item.TargetMediaID = fmt.Sprintf("anilist:%d", media.ID)
	if d.db != nil {
		if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
			return err
		}
	}

	// 5. A finished target with a known episode count is complete when progress
	// reaches that count. Plex's season-wide check is not authoritative for a
	// target that may have different season boundaries.
	status := anilist.MediaListStatusCurrent
	progress := item.EpisodeNumber
	var viewerID int
	userCacheKey := item.UserID
	if auth, authErr := d.db.GetTrackerAuth(ctx, item.UserID, "anilist"); authErr == nil && auth != nil && auth.TrackerUsername != "" {
		userCacheKey += "|" + auth.TrackerUsername
	}
	if cached, ok := d.userIDCache.Load(userCacheKey); ok {
		viewerID = cached.(int)
	} else {
		viewer, _, lookupErr := client.User.CurrentUser(ctx)
		if lookupErr != nil {
			return fmt.Errorf("anilist dispatcher: get current user: %w", lookupErr)
		}
		if viewer == nil {
			return errors.New("anilist dispatcher: current user response is empty")
		}
		viewerID = viewer.ID
		d.userIDCache.Store(userCacheKey, viewerID)
	}
	before := database.TrackerState{}
	currentEntry, _, err := client.MediaList.GetEntry(ctx, viewerID, media.ID)
	if err != nil && !errors.Is(err, anilist.ErrNotFound) {
		return fmt.Errorf("anilist dispatcher: get existing list entry: %w", err)
	}
	if currentEntry != nil {
		before = aniListPlaybackState(currentEntry)
	}
	previous := before.Progress
	totalProgress := 0
	if media.Episodes != nil && *media.Episodes > 0 {
		totalProgress = *media.Episodes
	} else if media.Chapters != nil && *media.Chapters > 0 {
		totalProgress = *media.Chapters
	}
	totalVolumes := 0
	if model.IsReadingMediaType(item.MediaType) && media.Volumes != nil && *media.Volumes > 0 {
		totalVolumes = *media.Volumes
	}
	if totalProgress <= 0 && strings.EqualFold(item.MediaType, "anime") && d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() {
		if entry := d.mappingsSvc.FindByAniListForType(media.ID, "anime"); entry != nil {
			totalProgress = entry.TargetEpisodeCount("anilist", strconv.Itoa(media.ID))
		}
	}
	finished := strings.ToUpper(string(media.Status)) == "FINISHED"
	validTotal := media.Episodes != nil && *media.Episodes > 0 && strings.EqualFold(item.MediaType, "anime")
	if validTotal && item.EpisodeNumber > *media.Episodes {
		return fmt.Errorf("%w: episode %d exceeds AniList's catalog total of %d", outbox.ErrSuperseded, item.EpisodeNumber, *media.Episodes)
	}
	readingValidTotal := model.IsReadingMediaType(item.MediaType) && finished && media.Chapters != nil && *media.Chapters > 0
	if readingValidTotal && item.EpisodeNumber > *media.Chapters {
		return fmt.Errorf("%w: chapter %d exceeds AniList's catalog total of %d", outbox.ErrSuperseded, item.EpisodeNumber, *media.Chapters)
	}
	if model.IsReadingMediaType(item.MediaType) && finished && media.Volumes != nil && *media.Volumes > 0 && item.VolumeNumber != nil && *item.VolumeNumber > *media.Volumes {
		return fmt.Errorf("%w: volume %d exceeds AniList's catalog total of %d", outbox.ErrSuperseded, *item.VolumeNumber, *media.Volumes)
	}
	plan, err := d.planPlayback(ctx, item, before, totalProgress, totalVolumes, finished, validTotal || readingValidTotal)
	if err != nil {
		if errors.Is(err, outbox.ErrSuperseded) && req != nil && req.Private && currentEntry != nil && (currentEntry.Private == nil || !*currentEntry.Private) {
			private := true
			updated, _, privacyErr := client.MediaList.SaveEntry(ctx, anilist.SaveMediaListEntryInput{MediaID: media.ID, Private: &private})
			if privacyErr != nil {
				return privacyErr
			}
			if updated == nil || updated.Private == nil || !*updated.Private {
				return errors.New("AniList did not confirm the requested privacy")
			}
			if e := d.db.SaveEventStates(ctx, item.ID, aniListPlaybackState(currentEntry), aniListPlaybackState(updated)); e != nil {
				return e
			}
		}
		if model.IsReadingMediaType(item.MediaType) && errors.Is(err, outbox.ErrSuperseded) {
			if e := d.db.SaveEventStates(ctx, item.ID, before, before); e != nil {
				return e
			}
			if plan != nil && before.Exists && plan.Status == before.Status && item.EpisodeNumber == before.Progress && (item.VolumeNumber == nil || *item.VolumeNumber == before.Volumes) {
				obs, e := d.db.GetPlaybackObservation(ctx, item.ID)
				if e != nil {
					return e
				}
				if obs == nil {
					return nil
				}
			}
		}
		return err
	}
	status, progress = anilist.MediaListStatus(plan.Status), plan.Progress
	startedAt, err := aniListDateInput(plan.StartedAt)
	if err != nil {
		return err
	}
	finishedAt, err := aniListDateInput(plan.FinishedAt)
	if err != nil {
		return err
	}

	// 6. Save list entry via GraphQL mutation
	saveInput := anilist.SaveMediaListEntryInput{
		MediaID:         media.ID,
		Status:          &status,
		Progress:        &progress,
		ProgressVolumes: plan.Volume,
		Repeat:          plan.Repeats,
		StartedAt:       startedAt,
		CompletedAt:     finishedAt,
	}
	if saveInput.Repeat == nil && before.Exists && before.Status == string(anilist.MediaListStatusRepeating) && plan.Status == string(anilist.MediaListStatusCompleted) {
		// AniList auto-increments `repeat` when transitioning REPEATING -> COMPLETED
		// unless `repeat` is supplied explicitly; preserve it when rule_repeats=false.
		keepRepeats := before.Repeats
		saveInput.Repeat = &keepRepeats
	}
	if req != nil && req.Private {
		private := true
		saveInput.Private = &private
	}
	if plan.SkipProgress {
		saveInput.Progress, saveInput.ProgressVolumes = nil, nil
	}
	if plan.SkipStatus {
		saveInput.Status = nil
	}

	after := aniListPlanAfter(before, plan, plan.Volume)
	if saveInput.Private != nil {
		after.Private = saveInput.Private
	}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return fmt.Errorf("anilist dispatcher: save undo snapshot: %w", err)
	}
	current, err := d.db.IsPlaybackPlanCurrent(ctx, item.ID)
	if err != nil {
		return err
	}
	if !current {
		return outbox.ErrSuperseded
	}
	if model.IsReadingMediaType(item.MediaType) && before.Exists && verifyAniListPlayback(currentEntry, plan) == nil && (plan.Volume == nil || *plan.Volume == before.Volumes) && (saveInput.Private == nil || currentEntry.Private != nil && *currentEntry.Private) {
		if err := d.db.ConfirmPlaybackPlan(ctx, item.ID); err != nil {
			return err
		}
		if err := d.db.SaveEventStates(ctx, item.ID, before, aniListPlaybackState(currentEntry)); err != nil {
			return fmt.Errorf("anilist dispatcher: save matching event states: %w", err)
		}
		_ = d.db.SaveProgressChange(ctx, item.ID, previous)
		aniID := media.ID
		libEntry := &model.LibraryEntry{
			UserID:        item.UserID,
			MediaType:     item.MediaType,
			Title:         item.SeriesTitle,
			Progress:      progress,
			Status:        string(currentEntry.Status),
			AniListID:     &aniID,
			OriginalTitle: media.Title.Romaji,
		}
		if media.IDMal != nil && *media.IDMal > 0 {
			libEntry.MALID = media.IDMal
		}
		if err := d.db.UpsertLibraryEntry(ctx, libEntry); err == nil && libEntry.ID != "" {
			_ = d.db.ApplyLibraryPlaybackPlan(ctx, item.UserID, libEntry.ID, item.ID)
			_ = d.db.ClearLibraryEntryTotalVolumes(ctx, item.UserID, libEntry.ID)
		}
		return nil
	}
	updated, _, err := client.MediaList.SaveEntry(ctx, saveInput)
	if err != nil {
		return fmt.Errorf("anilist dispatcher: save entry (media %d, ep %d): %w", media.ID, progress, err)
	}
	if saveInput.Private != nil && (updated == nil || updated.Private == nil || !*updated.Private) {
		return errors.New("AniList did not confirm the requested privacy")
	}
	if err := verifyAniListPlayback(updated, plan); err != nil {
		return err
	}
	if saveInput.ProgressVolumes != nil && updated.ProgressVolumes != *saveInput.ProgressVolumes {
		return errors.New("AniList did not confirm the requested volume")
	}
	if err := d.db.ConfirmPlaybackPlan(ctx, item.ID); err != nil {
		return err
	}
	if err := d.db.SaveEventStates(ctx, item.ID, before, aniListPlaybackState(updated)); err != nil {
		return fmt.Errorf("anilist dispatcher: save confirmed event states: %w", err)
	}
	if isReadingMediaType(item.MediaType) {
		_ = d.db.SaveProgressChange(ctx, item.ID, previous)
	}
	if strings.EqualFold(item.MediaType, "anime") {
		_ = d.db.ResolvePendingEpisodeReview(ctx, item.UserID, "anilist", item.IdempotencyKey)
	}

	// 7. Persist the actual tracker status even when cover metadata is missing.
	if d.db != nil {
		posterURL := ""
		if media.CoverImage != nil && !(strings.EqualFold(item.MediaType, "anime") && item.SeasonNumber == 0) {
			if media.CoverImage.ExtraLarge != nil && *media.CoverImage.ExtraLarge != "" {
				posterURL = *media.CoverImage.ExtraLarge
			} else if media.CoverImage.Large != nil && *media.CoverImage.Large != "" {
				posterURL = *media.CoverImage.Large
			}
		}
		aniID := media.ID
		libEntry := &model.LibraryEntry{
			UserID:        item.UserID,
			MediaType:     item.MediaType,
			Title:         item.SeriesTitle,
			Progress:      progress,
			Status:        "CURRENT",
			PosterURL:     posterURL,
			AniListID:     &aniID,
			OriginalTitle: media.Title.Romaji,
		}
		if media.IDMal != nil && *media.IDMal > 0 {
			libEntry.MALID = media.IDMal
		}
		if strings.HasPrefix(item.MediaItemID, "tvdb:") {
			v := strings.TrimPrefix(item.MediaItemID, "tvdb:")
			libEntry.TVDBID = &v
		} else if strings.HasPrefix(item.MediaItemID, "tmdb:") {
			v := strings.TrimPrefix(item.MediaItemID, "tmdb:")
			libEntry.TMDBID = &v
		} else if strings.HasPrefix(item.MediaItemID, "imdb:") {
			v := strings.TrimPrefix(item.MediaItemID, "imdb:")
			libEntry.IMDBID = &v
		}
		if status == anilist.MediaListStatusCompleted {
			libEntry.Status = "COMPLETED"
		}
		if strings.EqualFold(item.MediaType, "anime") {
			libEntry.TotalEpisodes = totalProgress
		}
		if err := d.db.UpsertLibraryEntry(ctx, libEntry); err != nil {
			return err
		}
		if isReadingMediaType(item.MediaType) && libEntry.ID != "" {
			_ = d.db.ClearLibraryEntryTotalVolumes(ctx, item.UserID, libEntry.ID)
		}
		if err := d.db.ApplyLibraryPlaybackPlan(ctx, item.UserID, libEntry.ID, item.ID); err != nil {
			return err
		}
	}

	return nil
}

func (d *Dispatcher) previousMangaProgress(ctx context.Context, client *anilist.Client, userID, mediaID int) (int, error) {
	entry, _, err := client.MediaList.GetEntry(ctx, userID, mediaID)
	if errors.Is(err, anilist.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if entry == nil {
		return 0, errors.New("empty manga list entry")
	}
	return entry.Progress, nil
}

// resolveMedia maps external IDs (e.g. mal:123, anilist:456) or series title to AniList Media.
func (d *Dispatcher) resolveMedia(ctx context.Context, client *anilist.Client, item *model.OutboxItem) (resolved *anilist.Media, retErr error) {
	defer func() {
		if retErr == nil && resolved != nil {
			format := string(resolved.Format)
			if format == "" && !strings.EqualFold(item.MediaType, "novel") {
				format = string(resolved.Type)
			}
			year := 0
			if resolved.SeasonYear != nil {
				year = *resolved.SeasonYear
			}
			if err := resolution.ValidateReadingCandidate(ctx, d.db, item, "anilist", strconv.Itoa(resolved.ID), resolved.Title.Romaji, format, year); err != nil {
				resolved, retErr = nil, err
			}
		}
	}()
	sourceItem := *item
	identityTargetID := ""
	// 1. Personal Overrides first (including skip/ignore, multi-block, and JSON rules)
	if d.db != nil {
		res, _ := d.db.ResolveOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "anilist", item.MediaType, item.SeasonNumber, item.EpisodeNumber)
		if res.Matched {
			if res.Action == "skip" {
				return nil, fmt.Errorf("%w: skipped by user override rule", outbox.ErrSuperseded)
			}
			if targetID, err := strconv.Atoi(res.TargetID); err == nil && targetID > 0 {
				if database.IsIdentityOnlyOverride(res.Rule) {
					if !model.IsReadingMediaType(item.MediaType) {
						identityTargetID = res.TargetID
					}
				} else {
					media, _, err := client.Media.GetByID(ctx, targetID)
					if err == nil && media != nil {
						database.ApplyOverride(item, res.Rule)
						return media, nil
					}
				}
			}
		}
	}
	// 2. Community Mappings (AniBridge v3)
	targetID, episodeApplied, err := resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, item, "anilist")
	if err != nil {
		return nil, err
	}
	// 3. Cached Automatic Match Identity (never blocks Personal Overrides or Community Mappings)
	if identityTargetID == "" && d.db != nil && !model.IsReadingMediaType(item.MediaType) {
		if autoID, _ := d.db.FindAutomaticIdentityForItem(ctx, item.UserID, sourceItem.MediaItemID, sourceItem.SeriesTitle, "anilist", sourceItem.MediaType, sourceItem.SeasonNumber, sourceItem.EpisodeNumber); autoID != nil {
			identityTargetID = autoID.TargetID
		}
	}
	defer func() {
		if retErr != nil || resolved == nil || episodeApplied {
			return
		}
		total := 0
		if resolved.Episodes != nil {
			total = *resolved.Episodes
		}
		_ = d.db.UpsertCatalogEpisodeCount(ctx, "anilist", strconv.Itoa(resolved.ID), total, string(resolved.Status))
		if resolution.ExceedsKnownAnimeTotal(d.mappingsSvc, &sourceItem, "anilist", strconv.Itoa(resolved.ID), total) {
			retErr = fmt.Errorf("%w: episode %d exceeds AniList's catalog total of %d", outbox.ErrSuperseded, sourceItem.EpisodeNumber, total)
			resolved = nil
			return
		}
		if resolution.CanContinueAnimeMapping(d.mappingsSvc, &sourceItem, "anilist", strconv.Itoa(resolved.ID), total, string(resolved.Status)) {
			return
		}
		candidateYear := sourceItem.Year
		if resolved.SeasonYear != nil {
			candidateYear = *resolved.SeasonYear
		}
		confidence := 0.0
		if mapped := resolution.CommunityMapping(d.mappingsSvc, &sourceItem); mapped != nil && mapped.AniListID == resolved.ID {
			confidence = 1
		}
		candidateID := strconv.Itoa(resolved.ID)
		if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &sourceItem, "anilist", candidateID, resolved.Title.Romaji, candidateYear, confidence); err != nil {
			retErr = err
		} else {
			retErr = resolution.EpisodeMappingReviewError(d.mappingsSvc, &sourceItem, "anilist", candidateID)
		}
		resolved = nil
	}()
	if id, err := strconv.Atoi(targetID); err == nil && id > 0 {
		media, _, err := client.Media.GetByID(ctx, id)
		if err == nil && media != nil {
			return media, nil
		}
	} else if identityTargetID != "" {
		// Cached/explicit catalog identity chooses the AniList entry without bypassing
		// Community Mappings episode conversion above.
		if id, err := strconv.Atoi(identityTargetID); err == nil && id > 0 {
			media, _, err := client.Media.GetByID(ctx, id)
			if err == nil && media != nil {
				return media, nil
			}
		}
	}

	if ani, mal, pair := model.ReadingPair(item.MediaItemID); pair {
		media, _, err := client.Media.GetByID(ctx, ani)
		if err != nil && !errors.Is(err, anilist.ErrNotFound) {
			return nil, err
		}
		if media != nil && media.ID == ani && media.IDMal != nil && *media.IDMal == mal {
			if err := resolution.ValidateReadingCandidate(ctx, d.db, item, "anilist", strconv.Itoa(ani), media.Title.Romaji, string(media.Format), 0); err != nil {
				return nil, err
			}
			if err := d.db.ConfirmReadingIDPair(ctx, item.UserID, item.MediaType, ani, mal); err == nil {
				return media, nil
			} else if !errors.Is(err, database.ErrReadingLinkConflict) {
				return nil, err
			}
		}
		return nil, resolution.ReadingIdentityReview(ctx, d.db, item, "anilist", "The supplied catalog IDs do not identify a confirmed edition")
	}
	// 1. If MAL ID is present in MediaItemID
	candidatesIDs := []string{item.TargetMediaID, item.MediaItemID}
	if model.IsReadingMediaType(item.MediaType) && (strings.HasPrefix(item.MediaItemID, "anilist:") || strings.HasPrefix(item.MediaItemID, "mal:")) {
		candidatesIDs = []string{item.MediaItemID}
	}
	for _, candidateID := range candidatesIDs {
		if strings.HasPrefix(candidateID, "anilist:") {
			if aniID, err := strconv.Atoi(strings.TrimPrefix(candidateID, "anilist:")); err == nil && aniID > 0 {
				media, _, err := client.Media.GetByID(ctx, aniID)
				if err == nil && media != nil {
					return media, nil
				}
				if model.IsReadingMediaType(item.MediaType) {
					if err != nil && !errors.Is(err, anilist.ErrNotFound) {
						return nil, err
					}
					return nil, resolution.ReadingIdentityReview(ctx, d.db, item, "anilist", "AniList could not return the supplied ID for the connected account; verify the ID and account access")
				}
				if errors.Is(err, anilist.ErrNotFound) {
					publicClient := anilist.NewClient(d.httpClient, d.clientOpts...)
					if pubMedia, _, pubErr := publicClient.Media.GetByID(ctx, aniID); pubErr == nil && pubMedia != nil && pubMedia.IsAdult != nil && *pubMedia.IsAdult {
						if d.db != nil {
							_ = resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &sourceItem, "anilist", strconv.Itoa(aniID), pubMedia.Title.Romaji, 0, 1.0)
						}
						return nil, fmt.Errorf("%w: AniList account hides 18+ entry %s (enable Adult Content in AniList account settings)", outbox.ErrNeedsReview, candidateID)
					}
				}
			}
		}
		if strings.HasPrefix(candidateID, "mal:") {
			if malID, err := strconv.Atoi(strings.TrimPrefix(candidateID, "mal:")); err == nil && malID > 0 {
				if model.IsReadingMediaType(item.MediaType) && d.db != nil {
					_, missing, cacheErr := d.db.GetNovelCatalogLookup(ctx, item, "anilist")
					if cacheErr != nil {
						return nil, cacheErr
					}
					if missing {
						return nil, resolution.NovelCatalogMissing(ctx, d.db, item, "anilist", item.SeriesTitle, false)
					}
				}
				catalogType := anilist.MediaTypeAnime
				if model.IsReadingMediaType(item.MediaType) {
					catalogType = anilist.MediaTypeManga
				}
				media, _, err := client.Media.GetByIDMalWithType(ctx, malID, catalogType)
				if err == nil && media != nil {
					return media, nil
				}
				if model.IsReadingMediaType(item.MediaType) {
					if err != nil && !errors.Is(err, anilist.ErrNotFound) {
						return nil, err
					}
					return nil, fmt.Errorf("no AniList reading entry linked to MAL ID %d: %w", malID, resolution.NovelCatalogMissing(ctx, d.db, item, "anilist", "", true))
				}
			}
		}
	}

	if item.MediaType == "novel" {
		return nil, resolution.ReadingIdentityReview(ctx, d.db, item, "anilist", "Confirm the novel edition and chapter numbering before syncing progress")
	}
	// 3. Cross-reference dataset lookup
	if strings.HasPrefix(item.MediaItemID, "tvdb:") {
		tvdbID := strings.TrimPrefix(item.MediaItemID, "tvdb:")
		if d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() {
			if entry := d.mappingsSvc.FindByTVDB(tvdbID, item.SeasonNumber); entry != nil {
				if entry.AniListID > 0 {
					media, _, err := client.Media.GetByID(ctx, entry.AniListID)
					if err == nil && media != nil {
						return media, nil
					}
				}
				if entry.MALID > 0 {
					media, _, err := client.Media.GetByIDMal(ctx, entry.MALID)
					if err == nil && media != nil {
						return media, nil
					}
				}
			}
		}
	}
	if d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() && item.SeriesTitle != "" {
		if entry := d.mappingsSvc.FindByTitleForType(item.SeriesTitle, item.MediaType); entry != nil {
			if entry.AniListID > 0 {
				media, _, err := client.Media.GetByID(ctx, entry.AniListID)
				if err == nil && media != nil {
					return media, nil
				}
			}
			if entry.MALID > 0 {
				media, _, err := client.Media.GetByIDMal(ctx, entry.MALID)
				if err == nil && media != nil {
					return media, nil
				}
			}
		}
	}
	if model.IsReadingMediaType(item.MediaType) {
		cachedID, search, err := resolution.NovelCatalogSearch(ctx, d.db, item, "anilist")
		if err != nil {
			return nil, err
		}
		if cachedID != "" {
			if id, parseErr := strconv.Atoi(cachedID); parseErr == nil && id > 0 {
				media, _, lookupErr := client.Media.GetByID(ctx, id)
				if lookupErr != nil {
					return nil, lookupErr
				}
				if media != nil {
					return media, nil
				}
			}
		}
		if !search {
			return nil, outbox.ErrCatalogMissing
		}
	}

	// 4. Search catalog by series title with similarity validation
	searchQuery := strings.TrimSpace(item.SeriesTitle)
	if searchQuery == "" {
		return nil, errors.New("cannot resolve media: both MediaItemID and SeriesTitle are empty")
	}

	searchType := anilist.MediaTypeAnime
	switch strings.ToLower(strings.TrimSpace(item.MediaType)) {
	case "manga", "novel", "manhwa", "manhua", "oneshot", "reading", "chapter":
		searchType = anilist.MediaTypeManga
	}

	trustedTitles := []string{searchQuery}
	queries := trustedTitles
	if model.IsReadingMediaType(item.MediaType) {
		trustedTitles = resolution.SearchTitleVariants(item, resolution.CommunityMapping(d.mappingsSvc, item))
		queries = matcher.ReadingTitleQueries(trustedTitles)
	} else {
		var lookupErr error
		trustedTitles, lookupErr = resolution.SourceTitleVariants(ctx, d.db, item, resolution.CommunityMapping(d.mappingsSvc, item))
		if lookupErr != nil {
			return nil, fmt.Errorf("load source titles: %w", lookupErr)
		}
		queries = trustedTitles
	}
	var results []anilist.Media
	var invalidQueryErr error
	for _, query := range queries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		options := []anilist.SearchOption{anilist.WithType(searchType), anilist.WithLimit(10)}
		if model.ReadingFormatClass(item.MediaType) == "novel" {
			options = append(options, anilist.WithFormat(anilist.MediaFormat("NOVEL")))
		}
		page, response, err := client.Media.Search(ctx, query, options...)
		if err != nil {
			wrapped := fmt.Errorf("search media by title %q: %w", query, err)
			if len(queries) > 1 && response != nil && response.Response != nil && (response.StatusCode == 400 || response.StatusCode == 422) {
				invalidQueryErr = wrapped
				continue
			}
			return nil, wrapped
		}
		results = append(results, page...)
	}
	if len(results) == 0 {
		if invalidQueryErr != nil {
			return nil, invalidQueryErr
		}
		if model.IsReadingMediaType(item.MediaType) {
			return nil, resolution.NovelCatalogMissing(ctx, d.db, item, "anilist", searchQuery, true)
		}
		if d.db == nil {
			return nil, fmt.Errorf("no media found matching title %q", searchQuery)
		}
		// A title absent from the catalog is a permanent data condition: ask the
		// user for the catalog ID instead of burning retries into the DLQ.
		_, reviewErr := resolution.Resolve(ctx, d.db, item, "anilist", searchQuery, nil)
		return nil, reviewErr
	}

	sourceMALID := 0
	if model.IsReadingMediaType(item.MediaType) && strings.HasPrefix(strings.ToLower(strings.TrimSpace(item.MediaItemID)), "mal:") {
		if id, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(item.MediaItemID)), "mal:")); err == nil && id > 0 {
			sourceMALID = id
		}
	}
	candidates := make([]resolution.Candidate, 0, len(results))
	byID := make(map[string]*anilist.Media, len(results))
	for i := range results {
		m := &results[i]
		if sourceMALID > 0 && m.IDMal != nil && *m.IDMal > 0 && *m.IDMal != sourceMALID {
			continue
		}
		titles := []string{m.Title.Romaji}
		if m.Title.English != nil {
			titles = append(titles, *m.Title.English)
		}
		if m.Title.Native != nil {
			titles = append(titles, *m.Title.Native)
		}
		titles = append(titles, m.Synonyms...)
		year := 0
		if m.SeasonYear != nil {
			year = *m.SeasonYear
		}
		id := strconv.Itoa(m.ID)
		mediaType := "anime"
		if searchType == anilist.MediaTypeManga {
			mediaType = string(m.Format)
			if mediaType == "" && !strings.EqualFold(item.MediaType, "novel") {
				mediaType = "manga"
			}
		}
		candidates = append(candidates, resolution.Candidate{ID: id, Title: m.Title.Romaji, Titles: titles, Year: year, Type: mediaType})
		byID[id] = m
	}
	selected, err := resolution.ResolveWithAliases(ctx, d.db, item, "anilist", searchQuery, trustedTitles, candidates)
	if err != nil {
		return nil, err
	}
	if media, ok := byID[selected]; ok {
		return media, nil
	}
	return nil, fmt.Errorf("selected AniList item %s disappeared from search results", selected)
}
