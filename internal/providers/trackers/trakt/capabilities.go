package trakt

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/bridge"
	synctrakt "github.com/dango-service/dango/internal/sync/trakt"
	gotrakt "github.com/dango-service/go-trakt"
)

func (m *Module) clientFor(clientID, token string) *gotrakt.Client {
	opts := append([]gotrakt.ClientOption{gotrakt.WithHTTPClient(m.dispatcher.HTTPClient())}, m.dispatcher.ClientOpts()...)
	if token != "" {
		opts = append(opts, gotrakt.WithToken(token))
	}
	return gotrakt.NewClient(clientID, opts...)
}

func validateRedirectURI(raw string) error {
	redirectURI, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || redirectURI.Scheme != "https" || redirectURI.Hostname() == "" || redirectURI.User != nil || redirectURI.Fragment != "" {
		return errors.New("Trakt PKCE requires an HTTPS callback URI")
	}
	host := strings.TrimSuffix(strings.ToLower(redirectURI.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("Trakt PKCE does not allow localhost callback URIs; use HTTPS on your Dango host")
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return errors.New("Trakt PKCE does not allow loopback callback URIs; use HTTPS on your Dango host")
	}
	return nil
}

// VerifyToken is unsupported without a Trakt Client ID; callers should use VerifyTokenWithClient.
func (m *Module) VerifyToken(ctx context.Context, token string) (string, error) {
	return m.VerifyTokenWithClient(ctx, "", token)
}

// VerifyTokenWithClient verifies a Trakt access token against a Client ID.
func (m *Module) VerifyTokenWithClient(ctx context.Context, clientID, token string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", contracts.NewAuthError(http.StatusBadRequest, "TRAKT Client ID is required (enter it in Connections, then authorize)", nil)
	}
	settings, _, err := m.clientFor(clientID, token).Users.GetSettings(ctx)
	if err != nil {
		return "", contracts.NewAuthError(http.StatusUnauthorized, fmt.Sprintf("Trakt token verification failed: %v", err), err)
	}
	if settings == nil || strings.TrimSpace(settings.User.Username) == "" {
		return "", contracts.NewAuthError(http.StatusUnauthorized, "Trakt did not return the authenticated username", nil)
	}
	return strings.TrimSpace(settings.User.Username), nil
}

// GetAuthorizationURL generates a Trakt PKCE authorization URL.
func (m *Module) GetAuthorizationURL(ctx context.Context, clientID, redirectURI, state string, extra map[string]string) (string, error) {
	res, err := m.PrepareAuthorizationURL(ctx, clientID, redirectURI, state, extra)
	if err != nil {
		return "", err
	}
	return res.AuthURL, nil
}

// PrepareAuthorizationURL generates a Trakt PKCE S256 authorization URL and verifier.
func (m *Module) PrepareAuthorizationURL(_ context.Context, clientID, redirectURI, state string, _ map[string]string) (*contracts.AuthorizationURLResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "Trakt Client ID is required", nil)
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return nil, contracts.NewAuthError(http.StatusBadRequest, err.Error(), err)
	}
	vBytes := make([]byte, 32)
	_, _ = rand.Read(vBytes)
	verifier := hex.EncodeToString(vBytes)
	h := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(h[:])
	params := url.Values{}
	params.Set("response_type", "code")
	params.Set("client_id", clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("state", state)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")
	return &contracts.AuthorizationURLResult{
		AuthURL:      "https://auth.trakt.tv/oauth/authorize?" + params.Encode(),
		CodeVerifier: verifier,
	}, nil
}

// ExchangeCode exchanges a Trakt PKCE authorization code without sending client_secret.
func (m *Module) ExchangeCode(ctx context.Context, clientID, _ string, redirectURI, code, verifier string) (*contracts.TokenExchangeResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "TRAKT Client ID is required (enter it in Connections, then authorize)", nil)
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return nil, contracts.NewAuthError(http.StatusBadRequest, err.Error(), err)
	}
	if strings.TrimSpace(verifier) == "" {
		return nil, contracts.NewAuthError(http.StatusBadRequest, "Trakt PKCE code verifier is required", nil)
	}
	tokenResp, _, err := m.clientFor(clientID, "").Auth.ExchangeCode(ctx, code, redirectURI, "", verifier)
	if err != nil {
		return nil, contracts.NewAuthError(http.StatusBadRequest, fmt.Sprintf("Trakt token exchange failed: %v", err), err)
	}
	settings, _, err := m.clientFor(clientID, tokenResp.AccessToken).Users.GetSettings(ctx)
	if err != nil || settings == nil || strings.TrimSpace(settings.User.Username) == "" {
		cause := err
		if cause == nil {
			cause = errors.New("Trakt did not return the authenticated username")
		}
		return nil, contracts.NewAuthError(http.StatusBadGateway, fmt.Sprintf("Trakt authorized Dango but account verification failed; credentials were not saved: %v", cause), cause)
	}
	return &contracts.TokenExchangeResult{
		AccessToken:      tokenResp.AccessToken,
		RefreshToken:     tokenResp.RefreshToken,
		ExpiresIn:        tokenResp.ExpiresIn,
		Username:         strings.TrimSpace(settings.User.Username),
		OmitClientSecret: true,
	}, nil
}

// ValidateTargetID normalizes Trakt numeric IDs, slugs, and trakt.tv show/movie URLs.
func (m *Module) ValidateTargetID(_ context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(prefix, "trakt") {
		raw = strings.TrimSpace(value)
	}
	if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" && parsed.Host != "" &&
		(strings.EqualFold(parsed.Hostname(), "app.trakt.tv") || strings.EqualFold(parsed.Hostname(), "trakt.tv")) {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "shows" || parts[i] == "movies" {
				raw = parts[i+1]
				break
			}
		}
	}
	if raw == "" {
		return "", errors.New("enter a numeric Trakt ID, slug, or Trakt media URL")
	}
	if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
		return strconv.FormatInt(id, 10), nil
	}
	for _, ch := range raw {
		if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' {
			return "", errors.New("enter a numeric Trakt ID, slug, or Trakt media URL")
		}
	}
	return raw, nil
}

// IsUndoSupported reports whether a Trakt undo snapshot has verifiable reversible identity.
func (m *Module) IsUndoSupported(req contracts.RestoreRequest) bool {
	snapshot := bridge.BuildUndoSnapshot(req)
	if strings.HasPrefix(req.MediaType, "rate_") {
		return snapshot.Before.Score != nil && snapshot.After.Score != nil
	}
	if req.MediaType == "plan_anime" || req.MediaType == "plan_show" || req.MediaType == "plan_movie" {
		return snapshot.After.Exists && !snapshot.Before.Exists
	}
	if !snapshot.Before.WatchStateComplete || !snapshot.After.WatchStateComplete {
		return false
	}
	previous := bridge.HistoryIDSet(snapshot.Before.HistoryIDs)
	for _, id := range snapshot.After.HistoryIDs {
		if id > 0 && !previous[id] {
			return true
		}
	}
	return false
}

// SyncRating synchronizes a rating update through the Trakt account session.
func (a *Account) SyncRating(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	req.HasScore = true
	return a.Execute(ctx, req)
}

// Restore reverses a previously executed Trakt watch history or rating update.
func (a *Account) Restore(ctx context.Context, req contracts.RestoreRequest) (contracts.RestoreResult, error) {
	if !a.binding.Enabled && a.binding.AccountID != "" {
		return contracts.RestoreResult{}, errors.New("Trakt is not connected")
	}
	snapshot := bridge.BuildUndoSnapshot(req)
	probe := &model.OutboxItem{
		ID:            req.EventID,
		UserID:        req.UserID,
		Tracker:       "trakt",
		MediaType:     req.MediaType,
		VideoFormat:   req.VideoFormat,
		TargetMediaID: req.TargetMediaID,
		SeasonNumber:  req.SeasonNumber,
		EpisodeNumber: req.EpisodeNumber,
	}
	if probe.MediaType == "anime" && req.VideoFormat == "movie" {
		probe.MediaType = "movie"
	}
	if strings.HasPrefix(req.MediaType, "rate_") {
		if err := a.restoreRating(ctx, probe, snapshot); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}
	if strings.HasPrefix(req.MediaType, "plan_") {
		if req.MediaType != "plan_anime" && req.MediaType != "plan_show" && req.MediaType != "plan_movie" {
			return contracts.RestoreResult{}, contracts.ErrNotSupported
		}
		if err := a.restoreWatchlist(ctx, probe); err != nil {
			return contracts.RestoreResult{}, err
		}
		return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
	}
	if !snapshot.Before.WatchStateComplete || !snapshot.After.WatchStateComplete {
		return contracts.RestoreResult{}, errors.New("this Trakt sync has no confirmed individual history snapshot")
	}
	previous := bridge.HistoryIDSet(snapshot.Before.HistoryIDs)
	var owned []int64
	for _, id := range snapshot.After.HistoryIDs {
		if id <= 0 {
			return contracts.RestoreResult{}, errors.New("this Trakt snapshot contains an invalid history ID")
		}
		if !previous[id] {
			owned = append(owned, id)
		}
	}
	if len(owned) == 0 {
		return contracts.RestoreResult{}, errors.New("this Trakt sync has no individual plays to undo")
	}
	current, err := synctrakt.ReadHistory(ctx, a.client, probe, snapshot.After.Episodes)
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	currentIDs := bridge.HistoryIDSet(current.HistoryIDs)
	for _, id := range owned {
		if !currentIDs[id] {
			return contracts.RestoreResult{}, errors.New("Trakt history changed after this sync; undo was not applied")
		}
	}
	result, _, err := a.client.Sync.RemoveHistory(ctx, &gotrakt.SyncItems{HistoryIDs: owned})
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	if result == nil {
		return contracts.RestoreResult{}, errors.New("Trakt returned no history removal result")
	}
	for kind, value := range result.NotFound {
		if items, ok := value.([]any); ok && len(items) == 0 || value == nil {
			continue
		}
		return contracts.RestoreResult{}, fmt.Errorf("Trakt did not find the requested %s history", kind)
	}
	verified, err := synctrakt.ReadHistory(ctx, a.client, probe, snapshot.After.Episodes)
	if err != nil {
		return contracts.RestoreResult{}, err
	}
	remaining := bridge.HistoryIDSet(verified.HistoryIDs)
	ownedIDs := bridge.HistoryIDSet(owned)
	for id := range currentIDs {
		if ownedIDs[id] && remaining[id] {
			return contracts.RestoreResult{}, errors.New("Trakt did not remove the selected individual plays")
		}
		if !ownedIDs[id] && !remaining[id] {
			return contracts.RestoreResult{}, errors.New("Trakt removed history outside the selected sync")
		}
	}
	return contracts.RestoreResult{Success: true, RestoredState: req.BeforeState}, nil
}

func (a *Account) restoreRating(ctx context.Context, probe *model.OutboxItem, snapshot *database.UndoSnapshot) error {
	if snapshot.Before.Score == nil || snapshot.After.Score == nil || !bridge.ValidLibraryScore(*snapshot.Before.Score) || !bridge.ValidLibraryScore(*snapshot.After.Score) {
		return errors.New("this rating has no safe previous score")
	}
	state, err := synctrakt.ReadRating(ctx, a.client, probe)
	if err != nil {
		return err
	}
	if state.Score == nil {
		return errors.New("Trakt rating state is unavailable")
	}
	if math.Abs(*state.Score-*snapshot.After.Score) > 1e-8 {
		return errors.New("the tracker rating changed after this edit; undo was not applied")
	}
	want := *snapshot.Before.Score
	if err := synctrakt.SetRating(ctx, a.client, probe, want); err != nil {
		return err
	}
	verified, err := synctrakt.ReadRating(ctx, a.client, probe)
	if err != nil {
		return err
	}
	if verified.Score == nil {
		return errors.New("Trakt rating state is unavailable")
	}
	if math.Abs(*verified.Score-want) > 1e-8 {
		return fmt.Errorf("the tracker did not restore rating %.1f", want)
	}
	return nil
}

func (a *Account) restoreWatchlist(ctx context.Context, probe *model.OutboxItem) error {
	id, err := bridge.NumericTarget(probe.TargetMediaID, "trakt")
	if err != nil {
		return err
	}
	kind := "shows"
	input := &gotrakt.SyncItems{Shows: []*gotrakt.SyncShow{{IDs: gotrakt.IDs{Trakt: id}}}}
	if probe.MediaType == "plan_movie" || (probe.MediaType == "plan_anime" && strings.EqualFold(probe.VideoFormat, "movie")) {
		kind = "movies"
		input = &gotrakt.SyncItems{Movies: []*gotrakt.SyncMovie{{IDs: gotrakt.IDs{Trakt: id}}}}
	}
	history, _, err := a.client.Sync.GetItemHistory(ctx, kind, strconv.Itoa(id), gotrakt.WithSyncLimit(1))
	if err != nil {
		return err
	}
	if len(history) > 0 {
		return errors.New("Trakt watch history already exists; watchlist undo was not applied")
	}
	present, err := a.watchlistContains(ctx, kind, id)
	if err != nil {
		return err
	}
	if !present {
		return errors.New("Trakt watchlist entry changed after this plan; undo was not applied")
	}
	result, _, err := a.client.Sync.RemoveWatchlist(ctx, input)
	if err != nil {
		return err
	}
	if result == nil {
		return errors.New("Trakt returned no watchlist removal result")
	}
	for notFoundKind, value := range result.NotFound {
		if items, ok := value.([]any); ok && len(items) == 0 || value == nil {
			continue
		}
		return fmt.Errorf("Trakt did not find the requested %s watchlist entry", notFoundKind)
	}
	if result.Deleted[kind] != 1 {
		return fmt.Errorf("Trakt did not confirm watchlist removal for %s:%d", kind, id)
	}
	present, err = a.watchlistContains(ctx, kind, id)
	if err != nil {
		return err
	}
	if present {
		return errors.New("Trakt watchlist removal was not visible on verification")
	}
	return nil
}
