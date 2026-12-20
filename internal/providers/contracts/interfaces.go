package contracts

import (
	"context"
)

// TrackerModule represents a factory and descriptor provider for a tracker service.
type TrackerModule interface {
	Describe() ProviderDescriptor
	OpenAccount(ctx context.Context, binding AccountBinding) (TrackerAccount, error)
}

// TrackerAccount represents an authenticated, scoped session for executing sync operations.
type TrackerAccount interface {
	Descriptor() ProviderDescriptor
	Execute(ctx context.Context, req SyncRequest) (SyncResult, error)
}

// LibraryModule represents a media server provider (e.g. Plex, Jellyfin).
type LibraryModule interface {
	Describe() ProviderDescriptor
	OpenConnection(ctx context.Context, binding ConnectionBinding) (LibraryConnection, error)
}

// LibraryConnection represents an active connection to read observations from a media server.
type LibraryConnection interface {
	Descriptor() ProviderDescriptor
	ReadObservations(ctx context.Context, req ScanRequest) (ObservationPage, error)
}

// UndoRestorer is an optional interface implemented by tracker accounts that support rolling back mutations.
type UndoRestorer interface {
	Restore(ctx context.Context, req RestoreRequest) (RestoreResult, error)
}

// RatingSync is an optional interface implemented by tracker accounts that support rating synchronization.
type RatingSync interface {
	SyncRating(ctx context.Context, req SyncRequest) (SyncResult, error)
}

// RatingPolicyProvider promises to apply native-entry policies before its first
// rating mutation and exposes its normalization for accurate confirmations.
type RatingPolicyProvider interface {
	NormalizeRating(float64) float64
}

// AuthorizationURLResult carries the authorization redirect URL and any PKCE verifier.
type AuthorizationURLResult struct {
	AuthURL      string
	CodeVerifier string
}

// TokenExchangeResult contains the tokens and metadata returned from an OAuth exchange.
type TokenExchangeResult struct {
	AccessToken      string
	RefreshToken     string
	ExpiresIn        int
	Username         string
	OmitClientSecret bool
	Extra            map[string]any
}

// OAuthFlowHandler handles generating authorization URLs and exchanging authorization codes.
type OAuthFlowHandler interface {
	GetAuthorizationURL(ctx context.Context, clientID string, redirectURI string, state string, extra map[string]string) (string, error)
	ExchangeCode(ctx context.Context, clientID string, clientSecret string, redirectURI string, code string, verifier string) (*TokenExchangeResult, error)
}

// PKCEOAuthFlowHandler extends OAuthFlowHandler with PKCE verifier generation.
type PKCEOAuthFlowHandler interface {
	OAuthFlowHandler
	PrepareAuthorizationURL(ctx context.Context, clientID, redirectURI, state string, extra map[string]string) (*AuthorizationURLResult, error)
}

// DirectTokenVerifier verifies a personal access token without a full browser OAuth handshake.
type DirectTokenVerifier interface {
	VerifyToken(ctx context.Context, token string) (username string, err error)
}

// DirectTokenWithClientVerifier verifies a personal access token with an explicit client ID.
type DirectTokenWithClientVerifier interface {
	DirectTokenVerifier
	VerifyTokenWithClient(ctx context.Context, clientID, token string) (username string, err error)
}

// MediaMetadataLookup queries remote catalog episode count and status details.
type MediaMetadataLookup interface {
	LookupMediaMetadata(ctx context.Context, targetID, mediaType string) (totalEpisodes int, status string, err error)
}

// UndoSupportChecker reports whether a recorded undo snapshot is safely reversible.
type UndoSupportChecker interface {
	IsUndoSupported(req RestoreRequest) bool
}

// TargetIDValidator is an optional interface implemented by tracker modules to validate or normalize native identifiers.
type TargetIDValidator interface {
	ValidateTargetID(ctx context.Context, id string) (string, error)
}

// CatalogService provides anonymous, read-only metadata lookups and cross-identifier resolution
// decoupled from individual user accounts or credentials.
type CatalogService interface {
	ResolveCrossIdentity(ctx context.Context, sourceID string, targetProvider string) (targetID string, err error)
	ResolveCrossIdentityScoped(ctx context.Context, sourceID string, mediaType string, targetProvider string) (targetID string, err error)
	LookupMetadata(ctx context.Context, id string, mediaType string) (title string, year int, err error)
	LookupRecord(ctx context.Context, id string, mediaType string) (*CatalogRecord, error)
}

// CatalogSearchService is an optional extension of CatalogService for anonymous title search.
type CatalogSearchService interface {
	SearchMetadata(ctx context.Context, query string, mediaType string, limit int) ([]CatalogRecord, error)
}
