package mal

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	gomal "github.com/dango-service/go-myanimelist"
)

const (
	malAnimeStatusFields = "my_list_status{status,score,num_episodes_watched,is_rewatching,updated_at,start_date,finish_date,num_times_rewatched,comments}"
	malMangaStatusFields = "my_list_status{status,score,num_volumes_read,num_chapters_read,is_rereading,updated_at,start_date,finish_date,comments}"
)

func (m *Module) publicClient(clientID string) *gomal.Client {
	opts := append([]gomal.ClientOption{gomal.WithHTTPClient(m.dispatcher.HTTPClient())}, m.dispatcher.ClientOpts()...)
	return gomal.NewClient(clientID, opts...)
}

func (m *Module) tokenClient(token string) *gomal.Client {
	opts := append([]gomal.ClientOption{
		gomal.WithHTTPClient(m.dispatcher.HTTPClient()),
		gomal.WithToken(token),
	}, m.dispatcher.ClientOpts()...)
	return gomal.NewClient("", opts...)
}

// VerifyToken verifies a direct MAL token and returns the username.
func (m *Module) VerifyToken(ctx context.Context, token string) (string, error) {
	return m.VerifyTokenWithClient(ctx, "", token)
}

// VerifyTokenWithClient verifies a direct MAL token and returns the username.
func (m *Module) VerifyTokenWithClient(ctx context.Context, _ string, token string) (string, error) {
	profile, _, err := m.tokenClient(token).User.GetMyProfile(ctx)
	if err != nil {
		return "", contracts.NewAuthError(http.StatusUnauthorized, fmt.Sprintf("MyAnimeList token verification failed: %v", err), err)
	}
	if profile == nil {
		return "", nil
	}
	return profile.Name, nil
}

// GetAuthorizationURL generates a MAL PKCE authorization URL.
func (m *Module) GetAuthorizationURL(ctx context.Context, clientID, redirectURI, state string, extra map[string]string) (string, error) {
	res, err := m.PrepareAuthorizationURL(ctx, clientID, redirectURI, state, extra)
	if err != nil {
		return "", err
	}
	return res.AuthURL, nil
}

// PrepareAuthorizationURL generates a MAL PKCE authorization URL and code verifier.
func (m *Module) PrepareAuthorizationURL(_ context.Context, clientID, redirectURI, state string, _ map[string]string) (*contracts.AuthorizationURLResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "MyAnimeList Client ID is required. Configure it in Settings or contact an administrator.", nil)
	}
	client := m.publicClient(clientID)
	verifier, err := client.Auth.GenerateCodeVerifier()
	if err != nil {
		return nil, contracts.NewAuthError(http.StatusInternalServerError, "Failed to generate code verifier", err)
	}
	authURL := client.Auth.BuildAuthorizeURL(redirectURI, state, verifier)
	return &contracts.AuthorizationURLResult{
		AuthURL:      authURL,
		CodeVerifier: verifier,
	}, nil
}

// ExchangeCode exchanges a MAL OAuth PKCE authorization code for tokens.
func (m *Module) ExchangeCode(ctx context.Context, clientID, clientSecret, redirectURI, code, verifier string) (*contracts.TokenExchangeResult, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "MyAnimeList Client ID is required. Configure it in Settings or contact an administrator.", nil)
	}
	tokenResp, _, err := m.publicClient(clientID).Auth.ExchangeCode(ctx, clientSecret, code, verifier, redirectURI)
	if err != nil {
		return nil, contracts.NewAuthError(http.StatusBadRequest, fmt.Sprintf("MyAnimeList token exchange failed: %v", err), err)
	}
	username := ""
	if profile, _, err := m.tokenClient(tokenResp.AccessToken).User.GetMyProfile(ctx); err == nil && profile != nil {
		username = profile.Name
	}
	return &contracts.TokenExchangeResult{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		Username:     username,
	}, nil
}

// ValidateTargetID validates a positive integer MAL catalog ID.
func (m *Module) ValidateTargetID(_ context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && (strings.EqualFold(prefix, "mal") || strings.EqualFold(prefix, "myanimelist")) {
		raw = strings.TrimSpace(value)
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return "", errors.New("enter a numeric mal catalog ID")
	}
	return strconv.FormatInt(id, 10), nil
}

// IsUndoSupported reports whether a MAL undo snapshot can be safely reverted.
func (m *Module) IsUndoSupported(req contracts.RestoreRequest) bool {
	snapshot := bridge.BuildUndoSnapshot(req)
	if strings.HasPrefix(req.MediaType, "rate_") {
		return snapshot.Before.Score != nil && snapshot.After.Score != nil
	}
	if !snapshot.After.Exists {
		return false
	}
	if !snapshot.Before.Exists || snapshot.Before.Status != snapshot.After.Status || snapshot.Before.Progress != snapshot.After.Progress || snapshot.Before.Volumes != snapshot.After.Volumes {
		return true
	}
	return bridge.UndoPlaybackFieldChanged(snapshot, "started_at") ||
		bridge.UndoPlaybackFieldChanged(snapshot, "finished_at") ||
		bridge.UndoPlaybackFieldChanged(snapshot, "repeats") ||
		bridge.UndoPlaybackFieldChanged(snapshot, "rewatching")
}

// LookupMediaMetadata retrieves MAL episode count and airing status for review checks.
func (a *Account) LookupMediaMetadata(ctx context.Context, targetID, _ string) (int, string, error) {
	raw := strings.TrimSpace(targetID)
	raw = strings.TrimPrefix(raw, "mal:")
	raw = strings.TrimPrefix(raw, "myanimelist:")
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 {
		return 0, "", errors.New("A valid MAL ID is needed")
	}
	anime, _, err := a.client.Anime.GetByID(ctx, id, "num_episodes", "status")
	if err != nil || anime == nil {
		if err == nil {
			err = errors.New("MyAnimeList returned empty anime")
		}
		return 0, "", err
	}
	return anime.NumEpisodes, anime.Status, nil
}

// SyncRating synchronizes a rating update through the MAL account session.
func (a *Account) SyncRating(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	req.HasScore = true
	return a.Execute(ctx, req)
}

// Restore reverses a previously executed MyAnimeList sync or rating change.
func (a *Account) Restore(ctx context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	if !a.binding.Enabled && a.binding.AccountID != "" {
		return contracts.RestoreResult{}, errors.New("MyAnimeList is not connected")
	}
	snapshot := bridge.BuildUndoSnapshot(req)
	if strings.HasPrefix(req.MediaType, "rate_") {
		if err := a.restoreRating(ctx, req.MediaType, snapshot); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}

	mediaID, err := bridge.NumericTarget(req.TargetMediaID, "mal")
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	if model.IsReadingMediaType(req.MediaType) || req.MediaType == "plan_manga" || req.MediaType == "edit_manga" {
		prev, err := a.restoreManga(ctx, mediaID, req, snapshot)
		if err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState, PreviousState: prev}, nil
	}
	prev, err := a.restoreAnime(ctx, mediaID, req, snapshot)
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState, PreviousState: prev}, nil
}

func (a *Account) restoreManga(ctx context.Context, mediaID int, req contracts.RestoreRequest, snapshot *database.UndoSnapshot) (*contracts.RemoteState, error) {
	manga, _, err := a.client.Manga.GetByID(ctx, mediaID, malMangaStatusFields)
	if err != nil {
		return nil, err
	}
	if manga == nil {
		return nil, errors.New("MyAnimeList returned no manga")
	}
	current := manga.MyListStatus
	if current == nil {
		return nil, errors.New("MyAnimeList manga entry no longer exists; undo cannot be applied")
	}
	currentState := database.TrackerState{
		Exists:     true,
		Status:     current.Status,
		Progress:   current.NumChaptersRead,
		Volumes:    current.NumVolumesRead,
		StartedAt:  &current.StartDate,
		FinishedAt: &current.FinishDate,
		Rewatching: current.IsRereading,
	}
	if current.Score != 0 {
		score := float64(current.Score)
		currentState.Score = &score
	}
	if err := bridge.ApplyUndoConfirmation(req, snapshot, currentState); err != nil {
		return nil, err
	}
	statusChanged := !snapshot.Before.Exists || snapshot.Before.Status != snapshot.After.Status
	progressChanged := !snapshot.Before.Exists || snapshot.Before.Progress != snapshot.After.Progress
	volumesChanged := !snapshot.Before.Exists || snapshot.Before.Volumes != snapshot.After.Volumes
	if statusChanged && current.Status != snapshot.After.Status || progressChanged && current.NumChaptersRead != snapshot.After.Progress || volumesChanged && current.NumVolumesRead != snapshot.After.Volumes {
		return nil, bridge.UndoConfirmation(req, currentState)
	}
	if err := bridge.ValidateUndoPlayback(snapshot, currentState); err != nil {
		return nil, bridge.UndoConfirmation(req, currentState)
	}
	if !snapshot.Before.Exists {
		if req.Confirmation == "" && (current.Score != 0 || current.Comments != "" || current.StartDate != bridge.UndoDate(snapshot.After.StartedAt) || current.FinishDate != bridge.UndoDate(snapshot.After.FinishedAt) || current.IsRereading != snapshot.After.Rewatching) {
			return nil, bridge.UndoConfirmation(req, currentState)
		}
		_, err = a.client.Manga.DeleteStatus(ctx, mediaID)
		return bridge.TrackerStateToRemoteState(currentState), err
	}
	input := &gomal.UpdateMangaStatusInput{}
	if statusChanged {
		status := snapshot.Before.Status
		input.Status = &status
	}
	if progressChanged {
		progress := snapshot.Before.Progress
		input.NumChaptersRead = &progress
	}
	if volumesChanged {
		volumes := snapshot.Before.Volumes
		input.NumVolumesRead = &volumes
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "started_at") {
		value := bridge.UndoDate(snapshot.Before.StartedAt)
		input.StartDate = &value
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "finished_at") {
		value := bridge.UndoDate(snapshot.Before.FinishedAt)
		input.FinishDate = &value
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "rewatching") {
		input.IsRereading = &snapshot.Before.Rewatching
	}
	if input.Status == nil && input.NumChaptersRead == nil && input.NumVolumesRead == nil && input.StartDate == nil && input.FinishDate == nil && input.IsRereading == nil {
		return nil, errors.New("this MyAnimeList sync did not change a reversible list field")
	}
	_, _, err = a.client.Manga.UpdateStatus(ctx, mediaID, input)
	return bridge.TrackerStateToRemoteState(currentState), err
}

func (a *Account) restoreAnime(ctx context.Context, mediaID int, req contracts.RestoreRequest, snapshot *database.UndoSnapshot) (*contracts.RemoteState, error) {
	anime, _, err := a.client.Anime.GetByID(ctx, mediaID, malAnimeStatusFields)
	if err != nil {
		return nil, err
	}
	if anime == nil {
		return nil, errors.New("MyAnimeList returned no anime")
	}
	current := anime.MyListStatus
	if current == nil {
		return nil, errors.New("MyAnimeList anime entry no longer exists; undo cannot be applied")
	}
	currentState := database.TrackerState{
		Exists:     true,
		Status:     current.Status,
		Progress:   current.NumEpisodesWatched,
		StartedAt:  &current.StartDate,
		FinishedAt: &current.FinishDate,
		Repeats:    current.NumTimesRewatched,
		Rewatching: current.IsRewatching,
	}
	if current.Score != 0 {
		score := float64(current.Score)
		currentState.Score = &score
	}
	if err := bridge.ApplyUndoConfirmation(req, snapshot, currentState); err != nil {
		return nil, err
	}
	statusChanged := !snapshot.Before.Exists || snapshot.Before.Status != snapshot.After.Status
	progressChanged := !snapshot.Before.Exists || snapshot.Before.Progress != snapshot.After.Progress
	if statusChanged && current.Status != snapshot.After.Status || progressChanged && current.NumEpisodesWatched != snapshot.After.Progress {
		return nil, bridge.UndoConfirmation(req, currentState)
	}
	if err := bridge.ValidateUndoPlayback(snapshot, currentState); err != nil {
		return nil, bridge.UndoConfirmation(req, currentState)
	}
	if !snapshot.Before.Exists {
		if req.Confirmation == "" && (current.Score != 0 || current.Comments != "" || current.StartDate != bridge.UndoDate(snapshot.After.StartedAt) || current.FinishDate != bridge.UndoDate(snapshot.After.FinishedAt) || current.NumTimesRewatched != snapshot.After.Repeats || current.IsRewatching != snapshot.After.Rewatching) {
			return nil, bridge.UndoConfirmation(req, currentState)
		}
		_, err = a.client.Anime.DeleteStatus(ctx, mediaID)
		return bridge.TrackerStateToRemoteState(currentState), err
	}
	input := &gomal.UpdateStatusInput{}
	if statusChanged {
		status := snapshot.Before.Status
		input.Status = &status
	}
	if progressChanged {
		progress := snapshot.Before.Progress
		input.NumWatchedEpisodes = &progress
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "started_at") {
		value := bridge.UndoDate(snapshot.Before.StartedAt)
		input.StartDate = &value
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "finished_at") {
		value := bridge.UndoDate(snapshot.Before.FinishedAt)
		input.FinishDate = &value
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "repeats") {
		input.NumTimesRewatched = &snapshot.Before.Repeats
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "rewatching") {
		input.IsRewatching = &snapshot.Before.Rewatching
	}
	if input.Status == nil && input.NumWatchedEpisodes == nil && input.StartDate == nil && input.FinishDate == nil && input.NumTimesRewatched == nil && input.IsRewatching == nil {
		return nil, errors.New("this MyAnimeList sync did not change a reversible list field")
	}
	_, _, err = a.client.Anime.UpdateStatus(ctx, mediaID, input)
	return bridge.TrackerStateToRemoteState(currentState), err
}

func (a *Account) restoreRating(ctx context.Context, mediaType string, snapshot *database.UndoSnapshot) error {
	if snapshot.Before.Score == nil || snapshot.After.Score == nil || !bridge.ValidLibraryScore(*snapshot.Before.Score) || !bridge.ValidLibraryScore(*snapshot.After.Score) {
		return errors.New("this rating has no safe previous score")
	}
	id, err := bridge.NumericTarget(snapshot.TargetMediaID, "mal")
	if err != nil {
		return err
	}
	readRating := func() (float64, error) {
		if mediaType == "rate_manga" {
			entry, _, err := a.client.Manga.GetByID(ctx, id, malMangaStatusFields)
			if err != nil {
				return 0, err
			}
			if entry == nil || entry.MyListStatus == nil {
				return 0, errors.New("MyAnimeList entry no longer exists")
			}
			return float64(entry.MyListStatus.Score), nil
		}
		entry, _, err := a.client.Anime.GetByID(ctx, id, malAnimeStatusFields)
		if err != nil {
			return 0, err
		}
		if entry == nil || entry.MyListStatus == nil {
			return 0, errors.New("MyAnimeList entry no longer exists")
		}
		return float64(entry.MyListStatus.Score), nil
	}
	current, err := readRating()
	if err != nil {
		return err
	}
	if math.Abs(current-*snapshot.After.Score) > 1e-8 {
		return errors.New("the tracker rating changed after this edit; undo was not applied")
	}
	want := *snapshot.Before.Score
	score := int(math.Round(want))
	if mediaType == "rate_manga" {
		_, _, err = a.client.Manga.UpdateStatus(ctx, id, &gomal.UpdateMangaStatusInput{Score: &score})
	} else {
		_, _, err = a.client.Anime.UpdateStatus(ctx, id, &gomal.UpdateStatusInput{Score: &score})
	}
	if err != nil {
		return err
	}
	verified, err := readRating()
	if err != nil {
		return err
	}
	if math.Abs(verified-want) > 1e-8 {
		return fmt.Errorf("the tracker did not restore rating %.1f", want)
	}
	return nil
}
