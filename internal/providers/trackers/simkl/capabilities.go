package simkl

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	syncsimkl "github.com/dango-service/dango/internal/sync/simkl"
	gosimkl "github.com/dango-service/go-simkl"
)

func (m *Module) rawClientFor(clientID, token string) *gosimkl.Client {
	opts := append([]gosimkl.ClientOption{gosimkl.WithHTTPClient(m.dispatcher.RawHTTPClient())}, m.dispatcher.ClientOpts()...)
	if token != "" {
		opts = append(opts, gosimkl.WithToken(token))
	}
	return gosimkl.NewClient(clientID, opts...)
}

// VerifyToken requires a SIMKL Client ID; callers should use VerifyTokenWithClient.
func (m *Module) VerifyToken(ctx context.Context, token string) (string, error) {
	return m.VerifyTokenWithClient(ctx, "", token)
}

// VerifyTokenWithClient verifies a SIMKL access token against a Client ID.
func (m *Module) VerifyTokenWithClient(ctx context.Context, clientID, token string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", contracts.NewAuthError(http.StatusBadRequest, "SIMKL Client ID is required (enter it in Connections, then authorize)", nil)
	}
	settings, _, err := m.rawClientFor(clientID, token).User.GetSettings(ctx)
	if err != nil {
		return "", contracts.NewAuthError(http.StatusUnauthorized, fmt.Sprintf("Simkl token verification failed: %v", err), err)
	}
	if settings == nil || strings.TrimSpace(settings.User.Name) == "" {
		return "", contracts.NewAuthError(http.StatusUnauthorized, "Simkl did not return the authenticated username", nil)
	}
	return strings.TrimSpace(settings.User.Name), nil
}

// GetAuthorizationURL generates a SIMKL OAuth URL.
func (m *Module) GetAuthorizationURL(ctx context.Context, clientID, redirectURI, state string, extra map[string]string) (string, error) {
	res, err := m.PrepareAuthorizationURL(ctx, clientID, redirectURI, state, extra)
	if err != nil {
		return "", err
	}
	return res.AuthURL, nil
}

// PrepareAuthorizationURL generates a SIMKL OAuth URL with PKCE challenge and required scopes.
func (m *Module) PrepareAuthorizationURL(_ context.Context, clientID, redirectURI, state string, _ map[string]string) (*contracts.AuthorizationURLResult, error) {
	clientID = strings.TrimSpace(clientID)
	vBytes := make([]byte, 32)
	_, _ = rand.Read(vBytes)
	verifier := hex.EncodeToString(vBytes)
	h := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(h[:])
	authURL := m.rawClientFor(clientID, "").Auth.AuthorizeURL(redirectURI, state, challenge)
	parsedURL, err := url.Parse(authURL)
	if err != nil {
		return nil, contracts.NewAuthError(http.StatusInternalServerError, "Failed to build Simkl authorization URL", err)
	}
	params := parsedURL.Query()
	params.Set("scope", "media:read media:write")
	parsedURL.RawQuery = params.Encode()
	return &contracts.AuthorizationURLResult{
		AuthURL:      parsedURL.String(),
		CodeVerifier: verifier,
	}, nil
}

// ExchangeCode exchanges a SIMKL authorization code, verifies granted scopes, and confirms user settings.
func (m *Module) ExchangeCode(ctx context.Context, clientID, clientSecret, redirectURI, code, verifier string) (*contracts.TokenExchangeResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "SIMKL Client ID is required (enter it in Connections, then authorize)", nil)
	}
	tokenResp, _, err := m.rawClientFor(clientID, "").Auth.ExchangeCode(ctx, code, redirectURI, clientSecret, verifier)
	if err != nil {
		return nil, contracts.NewAuthError(http.StatusBadRequest, fmt.Sprintf("Simkl token exchange failed: %v", err), err)
	}
	grantedScopes := make(map[string]bool)
	for _, scope := range strings.Fields(tokenResp.Scope) {
		grantedScopes[scope] = true
	}
	if tokenResp.Scope != "" && (!grantedScopes["media:read"] || !grantedScopes["media:write"]) {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "Simkl did not grant media:read and media:write. Disconnect Simkl, authorize again, and approve both scopes before syncing.", nil)
	}
	settings, _, err := m.rawClientFor(clientID, tokenResp.AccessToken).User.GetSettings(ctx)
	if err != nil || settings == nil || strings.TrimSpace(settings.User.Name) == "" {
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "insufficient_scope") {
			return nil, contracts.NewAuthError(http.StatusBadGateway, "Simkl authorization lacks media:read. Disconnect Simkl and authorize again, approving the requested media:read and media:write scopes.", err)
		}
		cause := err
		if cause == nil {
			cause = errors.New("Simkl did not return the authenticated username")
		}
		return nil, contracts.NewAuthError(http.StatusBadGateway, fmt.Sprintf("Simkl authorized Dango but account verification failed; credentials were not saved: %v", cause), cause)
	}
	return &contracts.TokenExchangeResult{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		Username:     strings.TrimSpace(settings.User.Name),
	}, nil
}

// ValidateTargetID normalizes Simkl catalog IDs and simkl.com /tv/ or /movies/ URLs.
func (m *Module) ValidateTargetID(_ context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(prefix, "simkl") {
		raw = strings.TrimSpace(value)
	}
	if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "tv" || parts[i] == "movies" {
				raw = parts[i+1]
				break
			}
		}
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return "", errors.New("enter a numeric simkl catalog ID (Simkl URLs are also accepted)")
	}
	return strconv.FormatInt(id, 10), nil
}

// IsUndoSupported reports whether a SIMKL undo snapshot can be safely reverted.
func (m *Module) IsUndoSupported(req contracts.RestoreRequest) bool {
	snapshot := bridge.BuildUndoSnapshot(req)
	if strings.HasPrefix(req.MediaType, "rate_") {
		return snapshot.Before.Score != nil && snapshot.After.Score != nil
	}
	if req.MediaType == "plan_anime" || req.MediaType == "plan_show" || req.MediaType == "plan_movie" || req.MediaType == "edit_anime" {
		return snapshot.After.Exists
	}
	if strings.HasPrefix(req.MediaType, "plan_") {
		return false
	}
	return snapshot.Before.WatchStateComplete && snapshot.After.WatchStateComplete && snapshot.After.Exists
}

// SyncRating synchronizes a rating update through the SIMKL account session.
func (a *Account) SyncRating(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	req.HasScore = true
	return a.Execute(ctx, req)
}

// Restore reverses a previously executed SIMKL sync, plan, manual edit, or rating change.
func (a *Account) Restore(ctx context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	if strings.HasPrefix(req.MediaType, "plan_") && req.MediaType != "plan_anime" && req.MediaType != "plan_show" && req.MediaType != "plan_movie" {
		return contracts.RestoreResult{}, contracts.ErrNotSupported
	}
	if !a.binding.Enabled && a.binding.AccountID != "" {
		return contracts.RestoreResult{}, errors.New("Simkl is not connected")
	}
	snapshot := bridge.BuildUndoSnapshot(req)
	probe := &model.OutboxItem{
		ID:            req.EventID,
		UserID:        req.UserID,
		Tracker:       "simkl",
		MediaType:     req.MediaType,
		TargetMediaID: req.TargetMediaID,
		SeasonNumber:  req.SeasonNumber,
		EpisodeNumber: req.EpisodeNumber,
	}
	if strings.HasPrefix(req.MediaType, "rate_") {
		if err := a.restoreRating(ctx, probe, snapshot); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}

	id, err := bridge.NumericTarget(req.TargetMediaID, "simkl")
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	season := req.SeasonNumber
	if strings.EqualFold(req.MediaType, "anime") || req.MediaType == "edit_anime" {
		season = 0
	}
	current, err := syncsimkl.ReadWatchState(ctx, a.client, probe, id, season)
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	if !snapshot.Before.Exists && req.Confirmation == "" && bridge.ScoreValue(current.Score) != bridge.ScoreValue(snapshot.After.Score) {
		return contracts.RestoreResult{}, bridge.UndoConfirmation(req, current)
	}
	if snapshot.Before.Exists && snapshot.Before.Status == "" {
		return contracts.RestoreResult{}, errors.New("previous Simkl list status is unknown")
	}
	if snapshot.Before.WatchStateComplete && snapshot.After.WatchStateComplete {
		if err := a.restoreWatchState(ctx, probe, id, req, snapshot, current); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState, PreviousState: bridge.TrackerStateToRemoteState(current)}, nil
	}
	if req.MediaType == "edit_anime" {
		if current.Status != snapshot.After.Status || current.Progress != snapshot.After.Progress || !sameEpisodes(current.Episodes, snapshot.After.Episodes) {
			return contracts.RestoreResult{}, errors.New("Simkl changed after this correction; undo was not applied")
		}
		entry := &gosimkl.SyncItem{IDs: gosimkl.IDs{Simkl: id}}
		beforeSet := episodeSet(snapshot.Before.Episodes)
		afterSet := episodeSet(snapshot.After.Episodes)
		toRemove, toAdd := []gosimkl.SyncEpisode{}, []gosimkl.SyncEpisode{}
		for _, episode := range snapshot.After.Episodes {
			if !beforeSet[episode] {
				if episode.Season != 1 {
					return contracts.RestoreResult{}, errors.New("this older Simkl correction changed non-regular episodes; undo was not applied")
				}
				toRemove = append(toRemove, gosimkl.SyncEpisode{Number: episode.Number})
			}
		}
		for _, episode := range snapshot.Before.Episodes {
			if !afterSet[episode] {
				if episode.Season != 1 {
					return contracts.RestoreResult{}, errors.New("this older Simkl correction changed non-regular episodes; undo was not applied")
				}
				toAdd = append(toAdd, gosimkl.SyncEpisode{Number: episode.Number})
			}
		}
		if !snapshot.Before.Exists {
			_, _, err = a.client.Sync.RemoveHistory(ctx, &gosimkl.HistoryInput{Anime: []*gosimkl.SyncItem{entry}})
			if err != nil {
				return contracts.RestoreResult{}, err
			}
			return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
		}
		if len(toRemove) > 0 {
			entry.Episodes = toRemove
			if _, _, err = a.client.Sync.RemoveHistory(ctx, &gosimkl.HistoryInput{Anime: []*gosimkl.SyncItem{entry}}); err != nil {
				return contracts.RestoreResult{}, err
			}
		}
		if len(toAdd) > 0 {
			entry.Episodes = toAdd
			if _, _, err = a.client.Sync.AddHistory(ctx, &gosimkl.HistoryInput{Anime: []*gosimkl.SyncItem{entry}}); err != nil {
				return contracts.RestoreResult{}, err
			}
		}
		entry.Episodes = nil
		if _, _, err = a.client.Sync.AddToList(ctx, &gosimkl.AddToListInput{To: snapshot.Before.Status, Anime: []*gosimkl.SyncItem{entry}}); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}
	if strings.HasPrefix(req.MediaType, "plan_") {
		if !current.Exists || current.Status != snapshot.After.Status || current.Progress != 0 {
			return contracts.RestoreResult{}, errors.New("Simkl watchlist entry changed after this plan; undo was not applied")
		}
		entry := &gosimkl.SyncItem{IDs: gosimkl.IDs{Simkl: id}}
		histInput := &gosimkl.HistoryInput{}
		listInput := &gosimkl.AddToListInput{To: snapshot.Before.Status}
		switch req.MediaType {
		case "plan_anime":
			histInput.Anime = []*gosimkl.SyncItem{entry}
			listInput.Anime = []*gosimkl.SyncItem{entry}
		case "plan_movie":
			histInput.Movies = []*gosimkl.SyncItem{entry}
			listInput.Movies = []*gosimkl.SyncItem{entry}
		default:
			histInput.Shows = []*gosimkl.SyncItem{entry}
			listInput.Shows = []*gosimkl.SyncItem{entry}
		}
		if !snapshot.Before.Exists {
			_, _, err = a.client.Sync.RemoveHistory(ctx, histInput)
			if err != nil {
				return contracts.RestoreResult{}, err
			}
			return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
		}
		if _, _, err = a.client.Sync.AddToList(ctx, listInput); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}
	if !snapshot.After.WatchStateComplete {
		return contracts.RestoreResult{}, errors.New("this older Simkl sync has no confirmed episode snapshot and cannot be safely undone")
	}
	if !current.EpisodeWatched || current.Progress != snapshot.After.Progress {
		return contracts.RestoreResult{}, errors.New("Simkl watch history changed after this sync; undo was not applied")
	}
	entry := &gosimkl.SyncItem{IDs: gosimkl.IDs{Simkl: id}}
	if !strings.EqualFold(req.MediaType, "movie") {
		entry.Episodes = []gosimkl.SyncEpisode{{Number: req.EpisodeNumber, Season: season}}
	}
	input := &gosimkl.HistoryInput{}
	listInput := &gosimkl.AddToListInput{To: snapshot.Before.Status}
	switch strings.ToLower(req.MediaType) {
	case "anime":
		input.Anime = []*gosimkl.SyncItem{entry}
		listInput.Anime = []*gosimkl.SyncItem{entry}
	case "movie":
		input.Movies = []*gosimkl.SyncItem{entry}
		listInput.Movies = []*gosimkl.SyncItem{entry}
	default:
		input.Shows = []*gosimkl.SyncItem{entry}
		listInput.Shows = []*gosimkl.SyncItem{entry}
	}
	if _, _, err := a.client.Sync.RemoveHistory(ctx, input); err != nil {
		return contracts.RestoreResult{}, err
	}
	if snapshot.Before.Exists && snapshot.Before.Status != "" && snapshot.Before.Status != "watching" {
		if _, _, err := a.client.Sync.AddToList(ctx, listInput); err != nil {
			return contracts.RestoreResult{}, fmt.Errorf("episode removed, but previous Simkl list status could not be restored: %w", err)
		}
	} else if !snapshot.Before.Exists {
		listInput.To = "plantowatch"
		if _, _, err := a.client.Sync.AddToList(ctx, listInput); err != nil {
			return contracts.RestoreResult{}, fmt.Errorf("episode removed, but Simkl could not move the series to Plan to Watch: %w", err)
		}
	}
	return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
}

func (a *Account) restoreWatchState(ctx context.Context, item *model.OutboxItem, id int, req contracts.RestoreRequest, snapshot *database.UndoSnapshot, current database.TrackerState) error {
	if !current.WatchStateComplete || !current.Exists {
		return errors.New("Simkl watch history no longer exists; undo was not applied")
	}
	if err := bridge.ApplyUndoConfirmation(req, snapshot, current); err != nil {
		return err
	}
	if current.Exists != snapshot.After.Exists || current.Status != snapshot.After.Status || current.Progress != snapshot.After.Progress || !sameEpisodes(current.Episodes, snapshot.After.Episodes) {
		return bridge.UndoConfirmation(req, current)
	}
	if !snapshot.Before.Exists && req.Confirmation == "" && bridge.ScoreValue(current.Score) != bridge.ScoreValue(snapshot.After.Score) {
		return bridge.UndoConfirmation(req, current)
	}
	if snapshot.Before.Exists && snapshot.Before.Status == "" {
		return errors.New("previous Simkl list status is unknown")
	}
	entry := &gosimkl.SyncItem{IDs: gosimkl.IDs{Simkl: id}}
	input := func() *gosimkl.HistoryInput {
		return syncsimkl.HistoryPayload(item.MediaType, entry)
	}
	if !snapshot.Before.Exists {
		result, _, err := a.client.Sync.RemoveHistory(ctx, input())
		if err != nil {
			return err
		}
		if err := checkUndoResult(result); err != nil {
			return err
		}
	} else {
		beforeSet, afterSet := episodeSet(snapshot.Before.Episodes), episodeSet(snapshot.After.Episodes)
		var remove, add []gosimkl.SyncEpisode
		convert := func(ep database.TrackerEpisode) (gosimkl.SyncEpisode, error) {
			season := ep.Season
			if item.MediaType == "anime" || item.MediaType == "edit_anime" {
				if season != 0 && season != 1 {
					return gosimkl.SyncEpisode{}, errors.New("this Simkl sync has unknown native anime season coordinates; undo was not applied")
				}
			}
			return gosimkl.SyncEpisode{Season: season, Number: ep.Number}, nil
		}
		for ep := range afterSet {
			if !beforeSet[ep] {
				value, err := convert(ep)
				if err != nil {
					return err
				}
				remove = append(remove, value)
			}
		}
		for ep := range beforeSet {
			if !afterSet[ep] {
				value, err := convert(ep)
				if err != nil {
					return err
				}
				add = append(add, value)
			}
		}
		if item.MediaType == "movie" || len(remove) > 0 {
			entry.Episodes = remove
			result, _, err := a.client.Sync.RemoveHistory(ctx, input())
			if err != nil {
				return err
			}
			if err := checkUndoResult(result); err != nil {
				return err
			}
		}
		if len(add) > 0 {
			entry.Episodes = add
			result, _, err := a.client.Sync.AddHistory(ctx, input())
			if err != nil {
				return err
			}
			if err := checkUndoResult(result); err != nil {
				return err
			}
		}
		entry.Episodes = nil
		list := &gosimkl.AddToListInput{To: snapshot.Before.Status}
		switch {
		case item.MediaType == "anime" || item.MediaType == "edit_anime":
			list.Anime = []*gosimkl.SyncItem{entry}
		case item.MediaType == "movie":
			list.Movies = []*gosimkl.SyncItem{entry}
		default:
			list.Shows = []*gosimkl.SyncItem{entry}
		}
		result, _, err := a.client.Sync.AddToList(ctx, list)
		if err != nil {
			return err
		}
		if err := checkUndoResult(result); err != nil {
			return err
		}
	}
	season := item.SeasonNumber
	if item.MediaType == "anime" || item.MediaType == "edit_anime" {
		season = 0
	}
	verified, err := syncsimkl.ReadWatchState(ctx, a.client, item, id, season)
	if err != nil {
		return err
	}
	if verified.Exists != snapshot.Before.Exists || verified.Status != snapshot.Before.Status || verified.Progress != snapshot.Before.Progress || !sameEpisodes(verified.Episodes, snapshot.Before.Episodes) {
		return errors.New("Simkl did not restore the previous watched state")
	}
	return nil
}

func (a *Account) restoreRating(ctx context.Context, probe *model.OutboxItem, snapshot *database.UndoSnapshot) error {
	if snapshot.Before.Score == nil || snapshot.After.Score == nil || !bridge.ValidLibraryScore(*snapshot.Before.Score) || !bridge.ValidLibraryScore(*snapshot.After.Score) {
		return errors.New("this rating has no safe previous score")
	}
	state, err := syncsimkl.ReadRating(ctx, a.client, probe)
	if err != nil {
		return err
	}
	if !state.Exists || state.Score == nil {
		return errors.New("Simkl rating state is unavailable")
	}
	if math.Abs(*state.Score-*snapshot.After.Score) > 1e-8 {
		return errors.New("the tracker rating changed after this edit; undo was not applied")
	}
	want := *snapshot.Before.Score
	if err := syncsimkl.SetRating(ctx, a.client, probe, want); err != nil {
		return err
	}
	verified, err := syncsimkl.ReadRating(ctx, a.client, probe)
	if err != nil {
		return err
	}
	if !verified.Exists || verified.Score == nil {
		return errors.New("Simkl rating state is unavailable")
	}
	if math.Abs(*verified.Score-want) > 1e-8 {
		return fmt.Errorf("the tracker did not restore rating %.1f", want)
	}
	return nil
}

func checkUndoResult(result *gosimkl.SyncResult) error {
	if result == nil {
		return errors.New("Simkl returned no result for undo")
	}
	for kind, value := range result.NotFound {
		switch value := value.(type) {
		case nil:
			continue
		case []any:
			if len(value) == 0 {
				continue
			}
		case map[string]any:
			if len(value) == 0 {
				continue
			}
		}
		return fmt.Errorf("Simkl did not find requested %s history during undo", kind)
	}
	return nil
}

func episodeSet(episodes []database.TrackerEpisode) map[database.TrackerEpisode]bool {
	set := make(map[database.TrackerEpisode]bool, len(episodes))
	for _, episode := range episodes {
		set[episode] = true
	}
	return set
}

func sameEpisodes(left, right []database.TrackerEpisode) bool {
	if len(left) != len(right) {
		return false
	}
	l, r := episodeSet(left), episodeSet(right)
	if len(l) != len(r) {
		return false
	}
	for episode := range l {
		if !r[episode] {
			return false
		}
	}
	return true
}
