package mal

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	"github.com/dango-service/dango/internal/sync/matcher"
	"github.com/dango-service/dango/internal/sync/resolution"
	gomal "github.com/dango-service/go-myanimelist"
)

// Dispatcher processes Outbox synchronization tasks targeted for MyAnimeList.
type Dispatcher struct {
	db          *database.DB
	encKey      []byte
	httpClient  *http.Client
	clientOpts  []gomal.ClientOption
	mappingsSvc *mappings.Service
	catalogSvc  contracts.CatalogService
	refreshMu   sync.Mutex
}

// NewDispatcher creates a new MyAnimeList scrobble dispatcher.
func NewDispatcher(db *database.DB, encKey []byte, httpClient *http.Client, clientOpts ...gomal.ClientOption) *Dispatcher {
	return &Dispatcher{
		db:         db,
		encKey:     encKey,
		httpClient: httpClient,
		clientOpts: clientOpts,
	}
}

// SetCatalogService injects the shared anonymous metadata catalog service.
func (d *Dispatcher) SetCatalogService(svc contracts.CatalogService) {
	d.catalogSvc = svc
}

// SetMappingsService injects the optional community cross-reference mapping service.
func (d *Dispatcher) SetMappingsService(svc *mappings.Service) {
	d.mappingsSvc = svc
}

// HTTPClient returns the configured HTTP client.
func (d *Dispatcher) HTTPClient() *http.Client { return d.httpClient }

// ClientOpts returns configured SDK client options.
func (d *Dispatcher) ClientOpts() []gomal.ClientOption {
	return append([]gomal.ClientOption(nil), d.clientOpts...)
}

func isReadingMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "manga", "novel", "manhwa", "manhua", "oneshot", "reading", "chapter":
		return true
	default:
		return false
	}
}

// Dispatch executes an outbox progress synchronization task towards MyAnimeList.
// OpenClient instantiates an authenticated MyAnimeList client from an AccountBinding,
// refreshing expired OAuth tokens when a refresh token is provided.
func (d *Dispatcher) OpenClient(ctx context.Context, binding contracts.AccountBinding) (*gomal.Client, error) {
	if !binding.Enabled && binding.AccountID != "" {
		return nil, fmt.Errorf("%w: user %s has disabled MyAnimeList authorization", contracts.ErrProviderSuspended, binding.UserID)
	}
	rawToken := bridge.BindingSecret(binding.AccessToken, binding.Credentials, "access_token")
	if rawToken == "" {
		return nil, fmt.Errorf("mal dispatcher: user %s has no active MyAnimeList authorization", binding.UserID)
	}
	clientID := bridge.BindingSecret(binding.ClientID, binding.Credentials, "client_id")
	rawRefresh := bridge.BindingSecret(binding.RefreshToken, binding.Credentials, "refresh_token")
	rawClientSecret := bridge.BindingSecret(binding.ClientSecret, binding.Credentials, "client_secret")

	if binding.TokenExpiry != nil && time.Now().After(*binding.TokenExpiry) && rawRefresh != "" {
		freshToken, err := d.refreshAccessToken(ctx, binding, clientID, rawRefresh, rawClientSecret)
		if err != nil {
			return nil, err
		}
		rawToken = freshToken
	}

	opts := append([]gomal.ClientOption{
		gomal.WithHTTPClient(d.httpClient),
		gomal.WithToken(rawToken),
	}, d.clientOpts...)
	return gomal.NewClient(clientID, opts...), nil
}

func (d *Dispatcher) refreshAccessToken(ctx context.Context, binding contracts.AccountBinding, clientID, rawRefresh, rawClientSecret string) (string, error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	var auth *model.TrackerAuth
	if d.db != nil && binding.UserID != "" {
		auth, _ = d.db.GetTrackerAuth(ctx, binding.UserID, "myanimelist")
		if auth == nil {
			auth, _ = d.db.GetTrackerAuth(ctx, binding.UserID, "mal")
		}
		if auth != nil {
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
		}
	}

	authClient := gomal.NewClient(clientID, append([]gomal.ClientOption{gomal.WithHTTPClient(d.httpClient)}, d.clientOpts...)...)
	tokenResp, _, err := authClient.Auth.RefreshToken(ctx, rawClientSecret, rawRefresh)
	if err != nil {
		return "", fmt.Errorf("mal dispatcher: refresh expired token: %w", err)
	}
	if tokenResp == nil || tokenResp.AccessToken == "" {
		return "", errors.New("mal dispatcher: token refresh returned an empty access token")
	}
	if auth != nil {
		newExp := time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
		nextRefresh := tokenResp.RefreshToken
		if nextRefresh == "" {
			nextRefresh = rawRefresh
		}
		if len(d.encKey) > 0 {
			newEncAccess, encErr := crypto.Encrypt(tokenResp.AccessToken, d.encKey)
			if encErr != nil {
				return "", fmt.Errorf("mal dispatcher: encrypt refreshed access token: %w", encErr)
			}
			newEncRefresh, encErr := crypto.Encrypt(nextRefresh, d.encKey)
			if encErr != nil {
				return "", fmt.Errorf("mal dispatcher: encrypt refreshed refresh token: %w", encErr)
			}
			auth.AccessToken = newEncAccess
			auth.RefreshToken = newEncRefresh
		} else {
			auth.AccessToken = tokenResp.AccessToken
			auth.RefreshToken = nextRefresh
		}
		auth.ExpiresAt = &newExp
		if saveErr := d.db.UpsertTrackerAuth(ctx, auth); saveErr != nil {
			return "", fmt.Errorf("mal dispatcher: save refreshed token: %w", saveErr)
		}
	}
	return tokenResp.AccessToken, nil
}

// ExecuteSync executes a canonical SyncRequest against an open MyAnimeList client.
func (d *Dispatcher) ExecuteSync(ctx context.Context, client *gomal.Client, binding contracts.AccountBinding, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if client == nil {
		return contracts.SyncResult{Status: contracts.SyncFailed, Message: "mal dispatcher: client is required"}, errors.New("mal dispatcher: client is required")
	}
	item := bridge.OutboxItemFromSyncRequest("myanimelist", binding.UserID, req)
	err := d.dispatchWithClient(ctx, client, item, &req)
	return bridge.SyncResultFromError(item.TargetMediaID, err)
}

// Dispatch processes an outbox synchronization task towards MyAnimeList.
func (d *Dispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) error {
	if item == nil {
		return errors.New("mal dispatcher: outbox item is nil")
	}

	if item.Tracker != "myanimelist" && item.Tracker != "mal" {
		return nil
	}
	// 1. Fetch user tracker credentials
	auth, err := d.db.GetTrackerAuth(ctx, item.UserID, "myanimelist")
	if err != nil {
		return fmt.Errorf("mal dispatcher: get tracker auth: %w", err)
	}
	if auth == nil || !auth.IsEnabled {
		auth, err = d.db.GetTrackerAuth(ctx, item.UserID, "mal")
		if err != nil {
			return fmt.Errorf("mal dispatcher: get tracker auth (mal): %w", err)
		}
	}
	if auth != nil && !auth.IsEnabled {
		return fmt.Errorf("%w: user %s has disabled MyAnimeList authorization", contracts.ErrProviderSuspended, item.UserID)
	}
	if auth == nil {
		return fmt.Errorf("mal dispatcher: user %s has no active MyAnimeList authorization", item.UserID)
	}

	// 2. Decrypt access token
	rawToken, err := crypto.Decrypt(auth.AccessToken, d.encKey)
	if err != nil {
		return fmt.Errorf("mal dispatcher: decrypt access token: %w", err)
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
			return fmt.Errorf("mal dispatcher: decrypt client secret: %w", err)
		}
	}

	// 3. Instantiate MAL client (handling token refresh when expired)
	client, err := d.OpenClient(ctx, contracts.AccountBinding{
		UserID:       item.UserID,
		AccountID:    auth.ID,
		Provider:     "myanimelist",
		Enabled:      auth.IsEnabled,
		AccessToken:  rawToken,
		RefreshToken: rawRefresh,
		TokenExpiry:  auth.ExpiresAt,
		ClientID:     auth.ClientID,
		ClientSecret: rawClientSecret,
	})
	if err != nil {
		return err
	}
	return d.dispatchWithClient(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchWithClient(ctx context.Context, client *gomal.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if strings.HasPrefix(item.MediaType, "rate_") {
		return d.dispatchRatingWithRequest(ctx, client, item, req)
	}
	if strings.HasPrefix(item.MediaType, "edit_") {
		return d.dispatchManualWithRequest(ctx, client, item, req)
	}
	if strings.HasPrefix(item.MediaType, "plan_") {
		return d.dispatchPlan(ctx, client, item)
	}

	progress := item.EpisodeNumber

	// 5. Handle Reading vs Anime scrobble
	if isReadingMediaType(item.MediaType) {
		mangaID, err := d.resolveMangaID(ctx, client, item)
		if err != nil {
			return fmt.Errorf("mal dispatcher: resolve manga: %w", err)
		}
		item.TargetMediaID = fmt.Sprintf("mal:%d", mangaID)
		if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
			return err
		}

		status := gomal.MangaStatusReading
		manga, _, err := client.Manga.GetByID(ctx, mangaID, "num_chapters", "num_volumes", malMangaStatusFields, "media_type", "start_date", "status")
		if err != nil {
			if errors.Is(err, gomal.ErrNotFound) {
				return resolution.ReadingIdentityReview(ctx, d.db, item, "mal", "The requested MAL reading entry is missing")
			}
			return fmt.Errorf("mal dispatcher: get existing manga progress: %w", err)
		}
		if manga == nil {
			return errors.New("mal dispatcher: manga response is empty")
		}
		catalogYear := 0
		if len(manga.StartDate) >= 4 {
			catalogYear, _ = strconv.Atoi(manga.StartDate[:4])
		}
		if err := resolution.ValidateReadingCandidate(ctx, d.db, item, "mal", strconv.Itoa(mangaID), manga.Title, manga.MediaType, catalogYear); err != nil {
			return err
		}
		if model.IsReadingMediaType(item.MediaType) {
			if err := d.db.SaveNovelCatalogLookup(ctx, item, "mal", strconv.Itoa(mangaID)); err != nil {
				return err
			}
		}
		previous := 0
		before := database.TrackerState{}
		if manga.MyListStatus != nil {
			previous = manga.MyListStatus.NumChaptersRead
			before = malMangaPlaybackState(manga.MyListStatus)
		}
		validTotal := manga.Status == "finished" && manga.NumChapters > 0
		if validTotal && item.EpisodeNumber > manga.NumChapters {
			return fmt.Errorf("%w: chapter %d exceeds MAL's catalog total of %d", outbox.ErrSuperseded, item.EpisodeNumber, manga.NumChapters)
		}
		if manga.Status == "finished" && manga.NumVolumes > 0 && item.VolumeNumber != nil && *item.VolumeNumber > manga.NumVolumes {
			return fmt.Errorf("%w: volume %d exceeds MAL's catalog total of %d", outbox.ErrSuperseded, *item.VolumeNumber, manga.NumVolumes)
		}
		plan, err := d.planPlayback(ctx, item, before, manga.NumChapters, manga.NumVolumes, manga.Status == "finished", validTotal)
		if err != nil {
			if errors.Is(err, outbox.ErrSuperseded) {
				if saveErr := d.db.SaveEventStates(ctx, item.ID, before, before); saveErr != nil {
					return saveErr
				}
				if saveErr := d.db.SaveProgressChange(ctx, item.ID, before.Progress); saveErr != nil {
					return saveErr
				}
			}
			if errors.Is(err, outbox.ErrSuperseded) && plan != nil && plan.Skip && before.Exists &&
				item.EpisodeNumber == before.Progress && malPlaybackStatus(plan, true) == before.Status &&
				(item.VolumeNumber == nil || *item.VolumeNumber == before.Volumes) {
				observation, readErr := d.db.GetPlaybackObservation(ctx, item.ID)
				if readErr != nil {
					return readErr
				}
				if observation == nil {
					return nil
				}
			}
			return err
		}
		status, progress = malPlaybackStatus(plan, true), plan.Progress

		updateInput := &gomal.UpdateMangaStatusInput{
			Status:          &status,
			NumChaptersRead: &progress,
			NumVolumesRead:  plan.Volume,
			StartDate:       plan.StartedAt,
			FinishDate:      plan.FinishedAt,
			IsRereading:     plan.Rewatching,
		}
		if plan.SkipProgress {
			updateInput.NumChaptersRead, updateInput.NumVolumesRead = nil, nil
		}
		if plan.SkipStatus {
			updateInput.Status = nil
		}

		after := malPlanAfter(before, plan, true, plan.Volume)
		if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
			return fmt.Errorf("mal dispatcher: save undo snapshot: %w", err)
		}
		current, err := d.db.IsPlaybackPlanCurrent(ctx, item.ID)
		if err != nil {
			return err
		}
		if !current {
			return outbox.ErrSuperseded
		}
		if before.Exists && verifyMALMangaPlayback(manga.MyListStatus, plan) == nil && (plan.Volume == nil || *plan.Volume == before.Volumes) {
			if err := d.db.ConfirmPlaybackPlan(ctx, item.ID); err != nil {
				return err
			}
			d.syncConfirmedMangaLibraryEntry(ctx, item, manga, mangaID, status, progress)
			return nil
		}
		updated, _, err := client.Manga.UpdateStatus(ctx, mangaID, updateInput)
		if err != nil {
			return fmt.Errorf("mal dispatcher: update manga status (manga %d, chp %d): %w", mangaID, progress, err)
		}
		if err := verifyMALMangaPlayback(updated, plan); err != nil {
			return err
		}
		if updateInput.NumVolumesRead != nil && updated.NumVolumesRead != *updateInput.NumVolumesRead {
			return errors.New("MAL did not confirm the requested volume")
		}
		if err := d.db.ConfirmPlaybackPlan(ctx, item.ID); err != nil {
			return err
		}
		if err := d.db.SaveEventStates(ctx, item.ID, before, malMangaPlaybackState(updated)); err != nil {
			return fmt.Errorf("mal dispatcher: save confirmed manga event states: %w", err)
		}
		_ = d.db.SaveProgressChange(ctx, item.ID, previous)
		d.syncConfirmedMangaLibraryEntry(ctx, item, manga, mangaID, status, progress)
		return nil
	}

	// Anime flow
	animeID, err := d.resolveAnimeID(ctx, client, item)
	if err != nil {
		return fmt.Errorf("mal dispatcher: resolve anime: %w", err)
	}
	progress = item.EpisodeNumber
	item.TargetMediaID = fmt.Sprintf("mal:%d", animeID)
	if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
		return err
	}

	status := gomal.AnimeStatusWatching
	anime, _, detailsErr := client.Anime.GetByID(ctx, animeID, "num_episodes", "title", "status", malAnimeStatusFields)
	totalEpisodes := 0
	if detailsErr == nil && anime != nil {
		totalEpisodes = anime.NumEpisodes
		_ = d.db.UpsertCatalogEpisodeCount(ctx, "mal", strconv.Itoa(animeID), anime.NumEpisodes, anime.Status)
	} else if detailsErr == nil {
		detailsErr = errors.New("MAL anime details response was empty")
	} else if detailsErr != nil {
		log.Printf("[WARN] MAL anime metadata lookup failed for mal:%d: %v", animeID, detailsErr)
	}

	// When MAL omits a finite episode count, the selected AniBridge target
	// mapping can provide one. Resolve it against this MAL ID so a different
	// season/entry for the same TVDB show cannot supply the wrong threshold.
	totalEpisodesSource := "MAL"
	if totalEpisodes <= 0 {
		if mappedTotal := d.mappedAnimeEpisodeCount(item, animeID); mappedTotal > 0 {
			totalEpisodes = mappedTotal
			totalEpisodesSource = "AniBridge mapping"
		}
	}

	autoComplete := true
	if settings, settingsErr := d.db.GetSyncSettings(ctx, item.UserID); settingsErr == nil && settings != nil {
		autoComplete = settings.AutoComplete
	}
	if detailsErr != nil && totalEpisodes <= 0 {
		return fmt.Errorf("mal dispatcher: cannot determine total episodes for mal:%d: %w", animeID, detailsErr)
	}
	if detailsErr != nil {
		return fmt.Errorf("mal dispatcher: cannot read previous anime status for mal:%d: %w", animeID, detailsErr)
	}
	before := database.TrackerState{}
	if anime.MyListStatus != nil {
		before = malAnimePlaybackState(anime.MyListStatus)
	}
	if anime.NumEpisodes > 0 && item.EpisodeNumber > anime.NumEpisodes {
		return fmt.Errorf("%w: episode %d exceeds MAL's catalog total of %d", outbox.ErrSuperseded, item.EpisodeNumber, anime.NumEpisodes)
	}
	plan, err := d.planPlayback(ctx, item, before, totalEpisodes, 0, anime.Status == "finished_airing", anime.NumEpisodes > 0)
	if err != nil {
		return err
	}
	status, progress = malPlaybackStatus(plan, false), plan.Progress

	updateInput := &gomal.UpdateStatusInput{
		Status:             &status,
		NumWatchedEpisodes: &progress,
		NumTimesRewatched:  plan.Repeats,
		IsRewatching:       plan.Rewatching,
		StartDate:          plan.StartedAt,
		FinishDate:         plan.FinishedAt,
	}
	if plan.SkipProgress {
		updateInput.NumWatchedEpisodes = nil
	}
	if plan.SkipStatus {
		updateInput.Status = nil
	}

	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before,
		After: malPlanAfter(before, plan, false, nil)}); err != nil {
		return fmt.Errorf("mal dispatcher: save undo snapshot: %w", err)
	}
	current, err := d.db.IsPlaybackPlanCurrent(ctx, item.ID)
	if err != nil {
		return err
	}
	if !current {
		return outbox.ErrSuperseded
	}
	updated, _, err := client.Anime.UpdateStatus(ctx, animeID, updateInput)
	if err != nil {
		return fmt.Errorf("mal dispatcher: update status (anime %d, ep %d): %w", animeID, progress, err)
	}
	if err := verifyMALAnimePlayback(updated, plan); err != nil {
		return err
	}
	if err := d.db.ConfirmPlaybackPlan(ctx, item.ID); err != nil {
		return err
	}
	if err := d.db.SaveEventStates(ctx, item.ID, before, malAnimePlaybackState(updated)); err != nil {
		return fmt.Errorf("mal dispatcher: save confirmed anime event states: %w", err)
	}
	if err := d.db.ResolvePendingEpisodeReview(ctx, item.UserID, "mal", item.IdempotencyKey); err != nil {
		log.Printf("[WARN] MAL episode synced but review cleanup failed: %v", err)
	}

	log.Printf("[SYNC] MAL updated mal:%d progress=%d total_episodes=%d total_source=%s auto_complete=%t status=%s",
		animeID, progress, totalEpisodes, totalEpisodesSource, autoComplete, status)
	if d.db != nil && item.UserID != "" {
		title := strings.TrimSpace(item.SeriesTitle)
		if title == "" && anime != nil {
			title = anime.Title
		}
		if title != "" {
			malID := animeID
			now := time.Now().UTC()
			libraryEntry := &model.LibraryEntry{
				UserID:        item.UserID,
				MediaType:     item.MediaType,
				Title:         title,
				TotalEpisodes: totalEpisodes,
				Progress:      progress,
				Status:        "CURRENT",
				MALID:         &malID,
				LastWatchedAt: &now,
			}
			if anime != nil {
				libraryEntry.OriginalTitle = anime.Title
			}
			if d.mappingsSvc != nil {
				if mapped := d.mappingsSvc.FindByMALForType(animeID, "anime"); mapped != nil && mapped.AniListID > 0 {
					libraryEntry.AniListID = &mapped.AniListID
				}
			}
			if status == gomal.AnimeStatusCompleted {
				libraryEntry.Status = "COMPLETED"
			}
			if strings.HasPrefix(item.MediaItemID, "tvdb:") {
				tvdbID := strings.TrimPrefix(item.MediaItemID, "tvdb:")
				libraryEntry.TVDBID = &tvdbID
			} else if strings.HasPrefix(item.MediaItemID, "tmdb:") {
				tmdbID := strings.TrimPrefix(item.MediaItemID, "tmdb:")
				libraryEntry.TMDBID = &tmdbID
			} else if strings.HasPrefix(item.MediaItemID, "imdb:") {
				imdbID := strings.TrimPrefix(item.MediaItemID, "imdb:")
				libraryEntry.IMDBID = &imdbID
			}
			if err := d.db.UpsertLibraryEntry(ctx, libraryEntry); err != nil {
				log.Printf("[WARN] MAL synced mal:%d but could not update local library state: %v", animeID, err)
			}
			if err := d.db.ApplyLibraryPlaybackPlan(ctx, item.UserID, libraryEntry.ID, item.ID); err != nil {
				return err
			}
		}
	}

	return nil
}

func (d *Dispatcher) syncConfirmedMangaLibraryEntry(ctx context.Context, item *model.OutboxItem, manga *gomal.Manga, mangaID int, status string, progress int) {
	if d.db == nil || item == nil {
		return
	}
	malID := mangaID
	now := time.Now().UTC()
	title := item.SeriesTitle
	origTitle := ""
	if manga != nil && manga.Title != "" {
		origTitle = manga.Title
		if title == "" {
			title = manga.Title
		}
	}
	entry := &model.LibraryEntry{
		UserID:        item.UserID,
		MediaType:     item.MediaType,
		Title:         title,
		OriginalTitle: origTitle,
		Progress:      progress,
		Status:        "CURRENT",
		MALID:         &malID,
		LastWatchedAt: &now,
	}
	if item.Year > 0 {
		y := item.Year
		entry.Year = &y
	}
	if status == gomal.MangaStatusCompleted {
		entry.Status = "COMPLETED"
	} else if status == gomal.MangaStatusOnHold {
		entry.Status = "PAUSED"
	} else if status == gomal.MangaStatusDropped {
		entry.Status = "DROPPED"
	}
	if ani, _, ok := model.ReadingPair(item.MediaItemID); ok && ani > 0 {
		entry.AniListID = &ani
	} else if strings.HasPrefix(item.MediaItemID, "anilist:") {
		if ani, err := strconv.Atoi(strings.TrimPrefix(item.MediaItemID, "anilist:")); err == nil && ani > 0 {
			entry.AniListID = &ani
		}
	} else if linkedAni, err := d.db.ReadingAniListID(ctx, item.UserID, item.MediaType, mangaID); err == nil && linkedAni > 0 {
		entry.AniListID = &linkedAni
	} else if d.mappingsSvc != nil {
		if mapped := d.mappingsSvc.FindByMALForType(mangaID, item.MediaType); mapped != nil && mapped.AniListID > 0 {
			entry.AniListID = &mapped.AniListID
		}
	}
	if err := d.db.UpsertLibraryEntry(ctx, entry); err == nil && entry.ID != "" {
		_ = d.db.ApplyLibraryPlaybackPlan(ctx, item.UserID, entry.ID, item.ID)
		_ = d.db.ClearLibraryEntryTotalVolumes(ctx, item.UserID, entry.ID)
	}
}

func (d *Dispatcher) mappedAnimeEpisodeCount(item *model.OutboxItem, animeID int) int {
	if d.mappingsSvc == nil || !d.mappingsSvc.IsLoaded() {
		return 0
	}
	if item != nil && strings.HasPrefix(item.MediaItemID, "tvdb:") {
		tvdbID := strings.TrimPrefix(item.MediaItemID, "tvdb:")
		if entry := d.mappingsSvc.FindByTVDB(tvdbID, item.SeasonNumber); entry != nil {
			if count := entry.TargetEpisodeCount("mal", strconv.Itoa(animeID)); count > 0 {
				return count
			}
		}
	}
	if entry := d.mappingsSvc.FindByMALForType(animeID, "anime"); entry != nil {
		return entry.TargetEpisodeCount("mal", strconv.Itoa(animeID))
	}
	return 0
}

func (d *Dispatcher) lookupCatalogRecord(ctx context.Context, aniID int, mediaType string) (*contracts.CatalogRecord, error) {
	if aniID <= 0 || d.catalogSvc == nil {
		return nil, nil
	}
	rec, err := d.catalogSvc.LookupRecord(ctx, fmt.Sprintf("anilist:%d", aniID), mediaType)
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func searchMangaTitleVariants(item *model.OutboxItem, mapped *mappings.Entry, catalogRec *contracts.CatalogRecord) []string {
	queries := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	add := func(raw string) {
		title := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
		if title == "" {
			return
		}
		key := strings.ToLower(title)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		queries = append(queries, title)
	}

	if mapped != nil && mapped.Title != "" {
		add(mapped.Title)
	}
	if catalogRec != nil {
		if catalogRec.EnglishTitle != "" {
			add(catalogRec.EnglishTitle)
		}
		if catalogRec.RomajiTitle != "" {
			add(catalogRec.RomajiTitle)
		}
		if catalogRec.Title != "" {
			add(catalogRec.Title)
		}
	}
	if mapped != nil {
		for _, syn := range mapped.Synonyms {
			add(syn)
			if len(queries) >= 8 {
				break
			}
		}
	}
	if catalogRec != nil {
		for _, syn := range catalogRec.Synonyms {
			add(syn)
			if len(queries) >= 8 {
				break
			}
		}
		if catalogRec.NativeTitle != "" {
			add(catalogRec.NativeTitle)
		}
	}
	if len(queries) == 0 && item != nil && item.SeriesTitle != "" {
		add(item.SeriesTitle)
	}
	return queries
}

// resolveMangaID maps external IDs or series title to a MyAnimeList numeric manga ID.
func (d *Dispatcher) resolveMangaID(ctx context.Context, client *gomal.Client, item *model.OutboxItem) (int, error) {
	// 1. Personal Overrides first (including skip/ignore, multi-block, and JSON rules)
	if d.db != nil {
		res, _ := d.db.ResolveOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "mal", item.MediaType, item.SeasonNumber, item.EpisodeNumber)
		if !res.Matched && item.MediaItemID != "" {
			if ov, _ := d.db.FindOverride(ctx, item.UserID, "manga", item.MediaItemID, "mal"); ov != nil {
				res, _ = database.ResolveOverrideEpisode(ov, item.EpisodeNumber)
			} else if ov, _ = d.db.FindOverride(ctx, item.UserID, "reading", item.MediaItemID, "mal"); ov != nil {
				res, _ = database.ResolveOverrideEpisode(ov, item.EpisodeNumber)
			}
		}
		if res.Matched {
			if res.Action == "skip" {
				return 0, fmt.Errorf("%w: skipped by user override rule", outbox.ErrSuperseded)
			}
			if !database.IsIdentityOnlyOverride(res.Rule) {
				if targetID, err := strconv.Atoi(res.TargetID); err == nil && targetID > 0 {
					database.ApplyOverride(item, res.Rule)
					return targetID, nil
				}
			}
		}
	}

	if ani, mal, pair := model.ReadingPair(item.MediaItemID); pair {
		cached, err := d.db.ReadingMALID(ctx, item.UserID, item.MediaType, ani)
		if err != nil {
			return 0, err
		}
		if cached == mal {
			return mal, nil
		}
		if cached == 0 {
			rec, err := d.lookupCatalogRecord(ctx, ani, item.MediaType)
			if err != nil && !errors.Is(err, contracts.ErrCatalogMissing) {
				return 0, err
			}
			if rec != nil && rec.AniListID == ani && rec.MALID == mal {
				if err := resolution.ValidateReadingCandidate(ctx, d.db, item, "mal", "", rec.Title, rec.MediaType, rec.Year); err != nil {
					return 0, err
				}
				if err := d.db.ConfirmReadingIDPair(ctx, item.UserID, item.MediaType, ani, mal); err == nil {
					return mal, nil
				} else if !errors.Is(err, database.ErrReadingLinkConflict) {
					return 0, err
				}
			}
		}
		return 0, resolution.ReadingIdentityReview(ctx, d.db, item, "mal", "The supplied catalog IDs do not identify a confirmed edition")
	}
	// Revalidate a stored cross-provider destination against its source on retry.
	candidatesIDs := []string{item.MediaItemID, item.TargetMediaID}
	if strings.HasPrefix(item.MediaItemID, "anilist:") {
		candidatesIDs = candidatesIDs[:1]
	}
	for _, candidateID := range candidatesIDs {
		if strings.HasPrefix(candidateID, "mal:") {
			if malID, err := strconv.Atoi(strings.TrimPrefix(candidateID, "mal:")); err == nil && malID > 0 {
				return malID, nil
			}
		}
	}
	if directID, err := strconv.Atoi(item.MediaItemID); err == nil && directID > 0 {
		return directID, nil
	}

	// 2. Extract AniList ID if present in media item IDs
	var aniID int
	for _, candidateID := range []string{item.MediaItemID, item.TargetMediaID} {
		cand := strings.ToLower(strings.TrimSpace(candidateID))
		if strings.HasPrefix(cand, "anilist:") {
			aniID, _ = strconv.Atoi(strings.TrimPrefix(cand, "anilist:"))
			if aniID > 0 {
				break
			}
		}
	}

	// 3. Stored reading ID pair (AniList ID -> MAL ID)
	if aniID > 0 && d.db != nil && item.UserID != "" {
		if malID, err := d.db.ReadingMALID(ctx, item.UserID, item.MediaType, aniID); err == nil && malID > 0 {
			return malID, nil
		}
	}

	// 4. A supplied AniList ID can identify the same work in the
	// community catalog even when its local title is translated.
	mapped := resolution.CommunityMapping(d.mappingsSvc, item)
	if mapped == nil && aniID > 0 && d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() {
		mapped = d.mappingsSvc.FindByAniListForType(aniID, item.MediaType)
	}
	if mapped != nil && mapped.MALID > 0 && (aniID == 0 || mapped.AniListID == aniID) && model.ReadingFormatsCompatible(item.MediaType, mapped.Type) && (item.MediaType != "novel" || aniID > 0) {
		if aniID > 0 && d.db != nil && item.UserID != "" {
			if err := d.db.ConfirmReadingIDPair(ctx, item.UserID, item.MediaType, aniID, mapped.MALID); err != nil {
				return 0, err
			}
		}
		return mapped.MALID, nil
	}

	// Consult confirmed misses before remote metadata and title searches. Local
	// community mappings above can still resolve a newly added association.
	if model.IsReadingMediaType(item.MediaType) && d.db != nil {
		_, missing, err := d.db.GetNovelCatalogLookup(ctx, item, "mal")
		if err != nil {
			return 0, err
		}
		if missing {
			return 0, resolution.NovelCatalogMissing(ctx, d.db, item, "mal", item.SeriesTitle, false)
		}
	}
	// 5. Query shared catalog metadata for cross-reference or official titles
	var aniRecord *contracts.CatalogRecord
	if aniID > 0 {
		canLookup := true
		if d.db != nil && item.UserID != "" {
			rules, err := d.db.GetSyncRules(ctx, item.UserID)
			if err != nil {
				return 0, err
			}
			canLookup = rules.NovelCatalogLookup
		}
		if !canLookup && item.MediaType == "novel" {
			return 0, resolution.NovelCatalogMissing(ctx, d.db, item, "mal", "", false)
		}
		if canLookup {
			rec, err := d.lookupCatalogRecord(ctx, aniID, item.MediaType)
			if err != nil && !errors.Is(err, contracts.ErrCatalogMissing) {
				return 0, err
			}
			if rec != nil && rec.AniListID == aniID {
				if err := resolution.ValidateReadingCandidate(ctx, d.db, item, "mal", "", rec.Title, rec.MediaType, rec.Year); err != nil {
					return 0, err
				}
				aniRecord = rec
				if rec.MALID > 0 {
					malID := rec.MALID
					if d.db != nil && item.UserID != "" {
						if err := d.db.ConfirmReadingIDPair(ctx, item.UserID, item.MediaType, aniID, malID); err != nil {
							return 0, err
						}
						_ = d.db.SaveNovelCatalogLookup(ctx, item, "mal", strconv.Itoa(malID))
					}
					return malID, nil
				}
				if item.MediaType == "novel" {
					return 0, fmt.Errorf("no MAL entry linked to AniList novel %d: %w", aniID, resolution.NovelCatalogMissing(ctx, d.db, item, "mal", "", true))
				}
			}
		}
	}

	if item.MediaType == "novel" {
		return 0, resolution.ReadingIdentityReview(ctx, d.db, item, "mal", "Confirm the novel edition and chapter numbering before syncing progress")
	}

	// 6. Check reading catalog cache before title search
	if model.IsReadingMediaType(item.MediaType) && d.db != nil {
		cachedID, missing, err := d.db.GetNovelCatalogLookup(ctx, item, "mal")
		if err != nil {
			return 0, err
		}
		if cachedID != "" && aniID == 0 {
			if id, err := strconv.Atoi(cachedID); err == nil && id > 0 {
				return id, nil
			}
		}
		rules, err := d.db.GetSyncRules(ctx, item.UserID)
		if err != nil {
			return 0, err
		}
		if !rules.NovelCatalogLookup || rules.SearchFallbackThreshold < 0 {
			return 0, resolution.NovelCatalogMissing(ctx, d.db, item, "mal", item.SeriesTitle, false)
		}
		if missing {
			return 0, resolution.NovelCatalogMissing(ctx, d.db, item, "mal", item.SeriesTitle, false)
		}
	}

	// 7. Search MAL using catalog titles and synonyms before the local title.
	queries := searchMangaTitleVariants(item, mapped, aniRecord)
	if len(queries) == 0 {
		return 0, errors.New("cannot resolve manga: both MediaItemID and SeriesTitle are empty")
	}
	candidates := make([]resolution.Candidate, 0, 10)
	byID := make(map[string]int, 10)
	var invalidQueryErr error
	for _, searchQuery := range matcher.ReadingTitleQueries(queries) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		results, response, err := client.Manga.Search(ctx, searchQuery, gomal.WithLimit(10), gomal.WithFields("alternative_titles", "start_date", "media_type"))
		if err != nil {
			wrapped := fmt.Errorf("search manga by title %q: %w", searchQuery, err)
			if response != nil && response.Response != nil && (response.StatusCode == 400 || response.StatusCode == 422) {
				invalidQueryErr = wrapped
				continue
			}
			return 0, wrapped
		}
		if results == nil {
			continue
		}
		for _, edge := range results.Data {
			node := edge.Node
			if aniID > 0 && d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() {
				if existing := d.mappingsSvc.FindByMALForType(node.ID, item.MediaType); existing != nil && existing.AniListID > 0 && existing.AniListID != aniID {
					continue
				}
			}
			titles := []string{node.Title}
			if node.AlternativeTitles != nil {
				if node.AlternativeTitles.En != "" {
					titles = append(titles, node.AlternativeTitles.En)
				}
				if node.AlternativeTitles.Ja != "" {
					titles = append(titles, node.AlternativeTitles.Ja)
				}
				titles = append(titles, node.AlternativeTitles.Synonyms...)
			}
			year := 0
			if len(node.StartDate) >= 4 {
				year, _ = strconv.Atoi(node.StartDate[:4])
			}
			id := strconv.Itoa(node.ID)
			candidates = append(candidates, resolution.Candidate{ID: id, Title: node.Title, Titles: titles, Year: year, Type: node.MediaType})
			byID[id] = node.ID
		}
	}
	if len(candidates) == 0 && invalidQueryErr != nil {
		return 0, invalidQueryErr
	}
	if len(candidates) == 0 && model.IsReadingMediaType(item.MediaType) {
		return 0, resolution.NovelCatalogMissing(ctx, d.db, item, "mal", queries[0], true)
	}
	resolveItem := *item
	if resolveItem.Year == 0 && aniRecord != nil && aniRecord.Year > 0 {
		resolveItem.Year = aniRecord.Year
	}
	selected, err := resolution.ResolveWithAliases(ctx, d.db, &resolveItem, "mal", queries[0], queries[1:], candidates)
	if err != nil {
		return 0, err
	}
	var matchedID int
	if id, ok := byID[selected]; ok {
		matchedID = id
	} else if id, err := strconv.Atoi(selected); err == nil && id > 0 {
		matchedID = id
	}
	if matchedID > 0 {
		return matchedID, nil
	}
	return 0, fmt.Errorf("selected MAL manga item %s disappeared from search results", selected)
}

// resolveAnimeID maps external IDs (e.g. mal:123) or series title to a MyAnimeList numeric ID.
func (d *Dispatcher) resolveAnimeID(ctx context.Context, client *gomal.Client, item *model.OutboxItem) (resolvedID int, retErr error) {
	sourceItem := *item
	identityTargetID := 0
	// 1. Personal Overrides first (including skip/ignore, multi-block, and JSON rules)
	if d.db != nil {
		res, _ := d.db.ResolveOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, "mal", item.MediaType, item.SeasonNumber, item.EpisodeNumber)
		if res.Matched {
			if res.Action == "skip" {
				return 0, fmt.Errorf("%w: skipped by user override rule", outbox.ErrSuperseded)
			}
			if targetID, err := strconv.Atoi(res.TargetID); err == nil && targetID > 0 {
				if database.IsIdentityOnlyOverride(res.Rule) {
					identityTargetID = targetID
				} else {
					database.ApplyOverride(item, res.Rule)
					return targetID, nil
				}
			}
		}
	}
	// 2. Community Mappings (AniBridge v3)
	targetID, episodeApplied, err := resolution.TryApplyAnimeEpisodeMapping(d.mappingsSvc, item, "mal")
	if err != nil {
		return 0, err
	}
	// 3. Cached Automatic Match Identity (never blocks Personal Overrides or Community Mappings)
	if identityTargetID == 0 && d.db != nil {
		if autoID, _ := d.db.FindAutomaticIdentityForItem(ctx, item.UserID, sourceItem.MediaItemID, sourceItem.SeriesTitle, "mal", sourceItem.MediaType, sourceItem.SeasonNumber, sourceItem.EpisodeNumber); autoID != nil {
			if id, err := strconv.Atoi(autoID.TargetID); err == nil && id > 0 {
				identityTargetID = id
			}
		}
	}
	defer func() {
		if retErr != nil || resolvedID <= 0 || episodeApplied {
			return
		}
		catalog, fromCache, err := d.catalogAnimeCountWithOrigin(ctx, client, resolvedID)
		if err == nil && catalog != nil && resolution.ExceedsKnownAnimeTotal(d.mappingsSvc, &sourceItem, "mal", strconv.Itoa(resolvedID), catalog.TotalEpisodes) {
			if fromCache {
				if fresh, freshErr := d.refreshCatalogAnimeCount(ctx, client, resolvedID); freshErr == nil && fresh != nil {
					catalog = fresh
				}
			}
			if resolution.ExceedsKnownAnimeTotal(d.mappingsSvc, &sourceItem, "mal", strconv.Itoa(resolvedID), catalog.TotalEpisodes) {
				retErr = fmt.Errorf("%w: episode %d exceeds MAL's catalog total of %d", outbox.ErrSuperseded, sourceItem.EpisodeNumber, catalog.TotalEpisodes)
				resolvedID = 0
				return
			}
		}
		if err == nil && catalog != nil && resolution.CanContinueAnimeMapping(d.mappingsSvc, &sourceItem, "mal", strconv.Itoa(resolvedID), catalog.TotalEpisodes, catalog.ReleaseStatus) {
			return
		}
		candidateTitle, confidence := sourceItem.SeriesTitle, 0.0
		if mapped := resolution.CommunityMapping(d.mappingsSvc, &sourceItem); mapped != nil && mapped.MALID == resolvedID {
			confidence = 1
			if mapped.Title != "" {
				candidateTitle = mapped.Title
			}
		}
		if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, &sourceItem, "mal", strconv.Itoa(resolvedID), candidateTitle, sourceItem.Year, confidence); err != nil {
			retErr = err
		} else {
			retErr = resolution.EpisodeMappingReviewError(d.mappingsSvc, &sourceItem, "mal", strconv.Itoa(resolvedID))
		}
		resolvedID = 0
	}()
	if id, err := strconv.Atoi(targetID); err == nil && id > 0 {
		return id, nil
	}
	if identityTargetID > 0 {
		return identityTargetID, nil
	}

	// 1. Prefer a mapped destination ID supplied by the webhook resolver.
	for _, candidateID := range []string{item.TargetMediaID, item.MediaItemID} {
		if strings.HasPrefix(candidateID, "mal:") {
			if malID, err := strconv.Atoi(strings.TrimPrefix(candidateID, "mal:")); err == nil && malID > 0 {
				return malID, nil
			}
		}
	}

	// 2. Cross-reference dataset lookup
	if strings.HasPrefix(item.MediaItemID, "tvdb:") {
		tvdbID := strings.TrimPrefix(item.MediaItemID, "tvdb:")
		if d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() {
			if entry := d.mappingsSvc.FindByTVDB(tvdbID, item.SeasonNumber); entry != nil && entry.MALID > 0 {
				return entry.MALID, nil
			}
		}
	}
	if d.mappingsSvc != nil && d.mappingsSvc.IsLoaded() && item.SeriesTitle != "" {
		if entry := d.mappingsSvc.FindByTitle(item.SeriesTitle); entry != nil && entry.MALID > 0 {
			return entry.MALID, nil
		}
	}

	// 3. Search anime catalog by series title with similarity and NSFW safety guards
	searchQuery := strings.TrimSpace(item.SeriesTitle)
	if searchQuery == "" {
		return 0, errors.New("cannot resolve anime: both MediaItemID and SeriesTitle are empty")
	}

	results, _, err := client.Anime.Search(ctx, searchQuery,
		gomal.WithLimit(10),
		gomal.WithFields("id,title,alternative_titles,media_type,rating,nsfw,start_date"),
	)
	if err != nil {
		return 0, fmt.Errorf("search anime by title %q: %w", searchQuery, err)
	}
	if results == nil || len(results.Data) == 0 {
		if d.db == nil {
			return 0, fmt.Errorf("no anime found matching title %q", searchQuery)
		}
		// A title absent from the catalog is a permanent data condition: ask the
		// user for the catalog ID instead of burning retries into the DLQ.
		_, reviewErr := resolution.Resolve(ctx, d.db, item, "mal", searchQuery, nil)
		return 0, reviewErr
	}

	candidates := make([]resolution.Candidate, 0, len(results.Data))
	byID := make(map[string]int, len(results.Data))
	for _, edge := range results.Data {
		node := edge.Node
		// Skip rx / hentai unless queried title explicitly indicates it
		isRx := strings.EqualFold(node.Rating, "rx") || strings.EqualFold(node.NSFW, "black")
		if isRx && !strings.Contains(strings.ToLower(searchQuery), "hentai") && matcher.Similarity(searchQuery, node.Title) < 0.95 {
			continue
		}

		titles := []string{node.Title}
		if node.AlternativeTitles != nil {
			if node.AlternativeTitles.En != "" {
				titles = append(titles, node.AlternativeTitles.En)
			}
			if node.AlternativeTitles.Ja != "" {
				titles = append(titles, node.AlternativeTitles.Ja)
			}
			titles = append(titles, node.AlternativeTitles.Synonyms...)
		}
		year := 0
		if len(node.StartDate) >= 4 {
			year, _ = strconv.Atoi(node.StartDate[:4])
		}
		id := strconv.Itoa(node.ID)
		candidates = append(candidates, resolution.Candidate{ID: id, Title: node.Title, Titles: titles, Year: year, Type: node.MediaType})
		byID[id] = node.ID
	}
	selected, err := resolution.Resolve(ctx, d.db, item, "mal", searchQuery, candidates)
	if err != nil {
		return 0, err
	}
	if id, ok := byID[selected]; ok {
		return id, nil
	}
	if id, err := strconv.Atoi(selected); err == nil && id > 0 {
		return id, nil
	}
	return 0, fmt.Errorf("selected MAL item %s disappeared from search results", selected)
}

func (d *Dispatcher) catalogAnimeCount(ctx context.Context, client *gomal.Client, id int) (*database.CatalogEpisodeCount, error) {
	count, _, err := d.catalogAnimeCountWithOrigin(ctx, client, id)
	return count, err
}

func (d *Dispatcher) catalogAnimeCountWithOrigin(ctx context.Context, client *gomal.Client, id int) (*database.CatalogEpisodeCount, bool, error) {
	mediaID := strconv.Itoa(id)
	if cached, err := d.db.GetCatalogEpisodeCount(ctx, "mal", mediaID); err == nil && cached != nil && time.Since(cached.CheckedAt) < 12*time.Hour {
		return cached, true, nil
	}
	count, err := d.refreshCatalogAnimeCount(ctx, client, id)
	return count, false, err
}

func (d *Dispatcher) refreshCatalogAnimeCount(ctx context.Context, client *gomal.Client, id int) (*database.CatalogEpisodeCount, error) {
	mediaID := strconv.Itoa(id)
	anime, _, err := client.Anime.GetByID(ctx, id, "num_episodes", "status")
	if err != nil || anime == nil {
		return nil, err
	}
	if err := d.db.UpsertCatalogEpisodeCount(ctx, "mal", mediaID, anime.NumEpisodes, anime.Status); err != nil {
		return nil, err
	}
	return d.db.GetCatalogEpisodeCount(ctx, "mal", mediaID)
}
