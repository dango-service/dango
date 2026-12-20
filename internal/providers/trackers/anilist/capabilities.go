package anilist

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	goanilist "github.com/dango-service/go-anilist"
)

func (m *Module) publicClient() *goanilist.Client {
	return goanilist.NewClient(m.dispatcher.RawHTTPClient(), m.dispatcher.ClientOpts()...)
}

func (m *Module) tokenClient(token string) *goanilist.Client {
	opts := append([]goanilist.ClientOption{goanilist.WithToken(token)}, m.dispatcher.ClientOpts()...)
	return goanilist.NewClient(m.dispatcher.RawHTTPClient(), opts...)
}

// VerifyToken verifies a direct AniList access token and returns the username.
func (m *Module) VerifyToken(ctx context.Context, token string) (string, error) {
	return m.VerifyTokenWithClient(ctx, "", token)
}

// VerifyTokenWithClient verifies a direct AniList access token and returns the username.
func (m *Module) VerifyTokenWithClient(ctx context.Context, _ string, token string) (string, error) {
	user, _, err := m.tokenClient(token).User.CurrentUser(ctx)
	if err != nil {
		return "", contracts.NewAuthError(http.StatusUnauthorized, fmt.Sprintf("AniList token verification failed: %v", err), err)
	}
	if user == nil {
		return "", nil
	}
	return user.Name, nil
}

// GetAuthorizationURL generates an AniList OAuth authorization URL.
func (m *Module) GetAuthorizationURL(ctx context.Context, clientID, redirectURI, state string, extra map[string]string) (string, error) {
	res, err := m.PrepareAuthorizationURL(ctx, clientID, redirectURI, state, extra)
	if err != nil {
		return "", err
	}
	return res.AuthURL, nil
}

// PrepareAuthorizationURL generates an AniList OAuth authorization URL.
func (m *Module) PrepareAuthorizationURL(_ context.Context, clientID, redirectURI, state string, _ map[string]string) (*contracts.AuthorizationURLResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "AniList Client ID is required. Configure it in Settings or contact an administrator.", nil)
	}
	authURL := m.publicClient().Auth.AuthorizeURL(clientID, redirectURI, state)
	return &contracts.AuthorizationURLResult{AuthURL: authURL}, nil
}

// ExchangeCode exchanges an AniList authorization code for user tokens.
func (m *Module) ExchangeCode(ctx context.Context, clientID, clientSecret, redirectURI, code, _ string) (*contracts.TokenExchangeResult, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "AniList Client ID and Client Secret are required. Configure them in Settings or contact an administrator.", nil)
	}
	tokenResp, err := m.publicClient().Auth.ExchangeCode(ctx, clientID, clientSecret, redirectURI, code)
	if err != nil {
		return nil, contracts.NewAuthError(http.StatusBadRequest, fmt.Sprintf("AniList token exchange failed: %v", err), err)
	}
	username := ""
	if user, _, err := m.tokenClient(tokenResp.AccessToken).User.CurrentUser(ctx); err == nil && user != nil {
		username = user.Name
	}
	return &contracts.TokenExchangeResult{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		Username:     username,
	}, nil
}

// ValidateTargetID normalizes and validates a positive integer AniList media ID.
func (m *Module) ValidateTargetID(_ context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(prefix, "anilist") {
		raw = strings.TrimSpace(value)
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return "", errors.New("enter a numeric anilist catalog ID")
	}
	return strconv.FormatInt(id, 10), nil
}

// IsUndoSupported reports whether an AniList undo snapshot can be safely reverted.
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

// LookupMediaMetadata retrieves AniList episode count and status for review verification.
func (a *Account) LookupMediaMetadata(ctx context.Context, targetID, _ string) (int, string, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(targetID, "anilist:"))
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 {
		return 0, "", errors.New("A valid AniList ID is needed")
	}
	media, _, err := a.client.Media.GetByID(ctx, id)
	if err != nil || media == nil {
		if err == nil {
			err = errors.New("AniList returned empty media")
		}
		return 0, "", err
	}
	total := 0
	if media.Episodes != nil {
		total = *media.Episodes
	}
	return total, string(media.Status), nil
}

// SyncRating synchronizes a rating update through the AniList account session.
func (a *Account) SyncRating(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	req.HasScore = true
	return a.Execute(ctx, req)
}

// Restore reverses a previously executed AniList sync or rating change.
func (a *Account) Restore(ctx context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	if !a.binding.Enabled && a.binding.AccountID != "" {
		return contracts.RestoreResult{}, errors.New("AniList is not connected")
	}
	snapshot := bridge.BuildUndoSnapshot(req)
	if strings.HasPrefix(req.MediaType, "rate_") {
		if err := a.restoreRating(ctx, snapshot); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}

	mediaID, err := bridge.NumericTarget(req.TargetMediaID, "anilist")
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	viewer, _, err := a.client.User.CurrentUser(ctx)
	if err != nil {
		return contracts.RestoreResult{}, fmt.Errorf("load AniList user: %w", err)
	}
	if viewer == nil {
		return contracts.RestoreResult{}, errors.New("AniList returned no user")
	}
	entry, _, err := a.client.MediaList.GetEntry(ctx, viewer.ID, mediaID)
	if err != nil {
		return contracts.RestoreResult{}, fmt.Errorf("read current AniList entry: %w", err)
	}
	if entry == nil {
		return contracts.RestoreResult{}, errors.New("AniList entry no longer exists; undo cannot be applied")
	}
	currentState := database.TrackerState{
		Exists:     true,
		EntryID:    entry.ID,
		Status:     string(entry.Status),
		Progress:   entry.Progress,
		Volumes:    entry.ProgressVolumes,
		StartedAt:  FuzzyDateString(entry.StartedAt),
		FinishedAt: FuzzyDateString(entry.CompletedAt),
		Repeats:    entry.Repeat,
		Rewatching: entry.Status == goanilist.MediaListStatusRepeating,
	}
	if entry.Score != 0 {
		score := entry.Score
		currentState.Score = &score
	}
	if err := bridge.ApplyUndoConfirmation(req, snapshot, currentState); err != nil {
		return contracts.RestoreResult{}, err
	}
	statusChanged := !snapshot.Before.Exists || snapshot.Before.Status != snapshot.After.Status
	progressChanged := !snapshot.Before.Exists || snapshot.Before.Progress != snapshot.After.Progress
	volumesChanged := !snapshot.Before.Exists || snapshot.Before.Volumes != snapshot.After.Volumes
	if statusChanged && string(entry.Status) != snapshot.After.Status || progressChanged && entry.Progress != snapshot.After.Progress || volumesChanged && entry.ProgressVolumes != snapshot.After.Volumes {
		return contracts.RestoreResult{}, bridge.UndoConfirmation(req, currentState)
	}
	currentPlayback := database.TrackerState{
		StartedAt:  FuzzyDateString(entry.StartedAt),
		FinishedAt: FuzzyDateString(entry.CompletedAt),
		Repeats:    entry.Repeat,
		Rewatching: entry.Status == goanilist.MediaListStatusRepeating,
	}
	if err := bridge.ValidateUndoPlayback(snapshot, currentPlayback); err != nil {
		return contracts.RestoreResult{}, bridge.UndoConfirmation(req, currentState)
	}
	if !snapshot.Before.Exists {
		if req.Confirmation == "" && (entry.Score != 0 || entry.Repeat != snapshot.After.Repeats || bridge.UndoDate(currentPlayback.StartedAt) != bridge.UndoDate(snapshot.After.StartedAt) || bridge.UndoDate(currentPlayback.FinishedAt) != bridge.UndoDate(snapshot.After.FinishedAt)) {
			return contracts.RestoreResult{}, bridge.UndoConfirmation(req, currentState)
		}
		deleted, _, err := a.client.MediaList.DeleteEntry(ctx, entry.ID)
		if err != nil {
			return contracts.RestoreResult{}, err
		}
		if !deleted {
			return contracts.RestoreResult{}, errors.New("AniList did not delete the entry")
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState, PreviousState: bridge.TrackerStateToRemoteState(currentState)}, nil
	}
	input := goanilist.SaveMediaListEntryInput{MediaID: mediaID}
	if statusChanged {
		status := goanilist.MediaListStatus(snapshot.Before.Status)
		input.Status = &status
	}
	if progressChanged {
		progress := snapshot.Before.Progress
		input.Progress = &progress
	}
	if volumesChanged {
		volumes := snapshot.Before.Volumes
		input.ProgressVolumes = &volumes
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "started_at") {
		input.StartedAt, err = ParseFuzzyDate(snapshot.Before.StartedAt)
		if err != nil {
			return contracts.RestoreResult{}, err
		}
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "finished_at") {
		input.CompletedAt, err = ParseFuzzyDate(snapshot.Before.FinishedAt)
		if err != nil {
			return contracts.RestoreResult{}, err
		}
	}
	if bridge.UndoPlaybackFieldChanged(snapshot, "repeats") {
		input.Repeat = &snapshot.Before.Repeats
	}
	if input.Status == nil && input.Progress == nil && input.ProgressVolumes == nil && input.StartedAt == nil && input.CompletedAt == nil && input.Repeat == nil {
		return contracts.RestoreResult{}, errors.New("this AniList sync did not change a reversible list field")
	}
	_, _, err = a.client.MediaList.SaveEntry(ctx, input)
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState, PreviousState:bridge.TrackerStateToRemoteState(currentState)}, nil
}

func (a *Account) restoreRating(ctx context.Context, snapshot *database.UndoSnapshot) error {
	if snapshot.Before.Score == nil || snapshot.After.Score == nil || !bridge.ValidLibraryScore(*snapshot.Before.Score) || !bridge.ValidLibraryScore(*snapshot.After.Score) {
		return errors.New("this rating has no safe previous score")
	}
	id, err := bridge.NumericTarget(snapshot.TargetMediaID, "anilist")
	if err != nil {
		return err
	}
	viewer, _, err := a.client.User.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if viewer == nil {
		return errors.New("AniList returned no user")
	}
	readRating := func() (float64, error) {
		entry, _, err := a.client.MediaList.GetRating(ctx, viewer.ID, id)
		if err != nil {
			return 0, err
		}
		if entry == nil {
			return 0, errors.New("AniList entry no longer exists")
		}
		return entry.Score / 10, nil
	}
	current, err := readRating()
	if err != nil {
		return err
	}
	if math.Abs(current-*snapshot.After.Score) > 1e-8 {
		return errors.New("the tracker rating changed after this edit; undo was not applied")
	}
	want := *snapshot.Before.Score
	if _, _, err := a.client.MediaList.SetRating(ctx, id, int(math.Round(want*10))); err != nil {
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

// FuzzyDateString formats a go-anilist FuzzyDate as YYYY-MM-DD when components exist.
func FuzzyDateString(date *goanilist.FuzzyDate) *string {
	value := ""
	if date != nil {
		parts := [3]int{}
		for index, part := range []*int{date.Year, date.Month, date.Day} {
			if part != nil {
				parts[index] = *part
			}
		}
		if parts != [3]int{} {
			value = fmt.Sprintf("%04d-%02d-%02d", parts[0], parts[1], parts[2])
		}
	}
	return &value
}

// ParseFuzzyDate converts YYYY-MM-DD (including zero components for partial/cleared dates) into FuzzyDate.
func ParseFuzzyDate(value *string) (*goanilist.FuzzyDate, error) {
	date := &goanilist.FuzzyDate{}
	if bridge.UndoDate(value) == "" {
		return date, nil
	}
	parts := strings.Split(*value, "-")
	if len(parts) != 3 {
		return nil, errors.New("saved AniList date is invalid")
	}
	for index, target := range []**int{&date.Year, &date.Month, &date.Day} {
		number, err := strconv.Atoi(parts[index])
		if err != nil || number < 0 {
			return nil, errors.New("saved AniList date is invalid")
		}
		if number > 0 {
			valueCopy := number
			*target = &valueCopy
		}
	}
	return date, nil
}
