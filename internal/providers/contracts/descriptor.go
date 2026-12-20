package contracts

import "strings"

// ProviderRole classifies whether a module acts as a remote scrobble tracker or a source media library.
type ProviderRole string

const (
	RoleTracker ProviderRole = "tracker"
	RoleLibrary ProviderRole = "library"
)

// MediaType represents canonical media formats supported across Dango.
type MediaType string

const (
	MediaTypeAnime MediaType = "anime"
	MediaTypeManga MediaType = "manga"
	MediaTypeNovel MediaType = "novel"
	MediaTypeShow  MediaType = "show"
	MediaTypeMovie MediaType = "movie"
)

// AuthFlow describes the authentication mechanism expected by the provider.
type AuthFlow string

const (
	AuthFlowNone        AuthFlow = "none"
	AuthFlowOAuthCode   AuthFlow = "oauth_authorization_code"
	AuthFlowOAuthPKCE   AuthFlow = "oauth_pkce"
	AuthFlowOAuthDevice AuthFlow = "oauth_device_code"
	AuthFlowDirectToken AuthFlow = "direct_token"
	AuthFlowAPIKey      AuthFlow = "api_key"
)

// Capabilities specifies concrete features supported by a provider module.
type Capabilities struct {
	MediaTypes             []MediaType `json:"media_types"`
	AuthFlows              []AuthFlow  `json:"auth_flows"`
	SupportsScrobble       bool        `json:"supports_scrobble"`
	SupportsProgress       bool        `json:"supports_progress"`
	SupportsRatings        bool        `json:"supports_ratings"`
	SupportsRewatch        bool        `json:"supports_rewatch"`
	SupportsUndo           bool        `json:"supports_undo"`
	SupportsBatches        bool        `json:"supports_batches"`
	SupportsWatchlist      bool        `json:"supports_watchlist"`
	SupportsManualEdits    bool        `json:"supports_manual_edits"`
	SupportsCatalog        bool        `json:"supports_catalog"`
	SupportsMetadataLookup bool        `json:"supports_metadata_lookup,omitempty"`
	RequiresClientID       bool        `json:"requires_client_id,omitempty"`
	MaxBatchSize           int         `json:"max_batch_size,omitempty"`
}

// SupportsMediaType returns true if the capabilities list includes the given media format.
func (c Capabilities) SupportsMediaType(mt MediaType) bool {
	for _, t := range c.MediaTypes {
		if strings.EqualFold(string(t), string(mt)) {
			return true
		}
	}
	return false
}

// HasAlias checks if the given alias matches the descriptor ID or any declared alias.
func (d ProviderDescriptor) HasAlias(alias string) bool {
	if strings.EqualFold(d.ID, alias) {
		return true
	}
	for _, a := range d.Aliases {
		if strings.EqualFold(a, alias) {
			return true
		}
	}
	return false
}
// Descriptors are safe to read concurrently, consult without I/O, and expose to public APIs.
type ProviderDescriptor struct {
	ID           string       `json:"id"`
	Role         ProviderRole `json:"role"`
	DisplayName  string       `json:"display_name"`
	Aliases      []string     `json:"aliases,omitempty"`
	Description  string       `json:"description,omitempty"`
	WebsiteURL   string       `json:"website_url,omitempty"`
	Capabilities Capabilities `json:"capabilities"`
	Available    bool         `json:"available"`
}
