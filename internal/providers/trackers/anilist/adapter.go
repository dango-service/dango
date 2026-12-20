package anilist

import (
	"context"
	"net/http"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/providers/contracts"
	syncanilist "github.com/dango-service/dango/internal/sync/anilist"
	goanilist "github.com/dango-service/go-anilist"
)

// Module implements contracts.TrackerModule for AniList.
type Module struct {
	dispatcher *syncanilist.Dispatcher
}

// NewModule constructs an AniList tracker module.
func NewModule(db *database.DB, encKey []byte, httpClient *http.Client, opts ...goanilist.ClientOption) *Module {
	return &Module{
		dispatcher: syncanilist.NewDispatcher(db, encKey, httpClient, opts...),
	}
}

// SetMappingsService injects the optional community mappings service.
func (m *Module) SetMappingsService(svc *mappings.Service) {
	if m.dispatcher != nil {
		m.dispatcher.SetMappingsService(svc)
	}
}

// Dispatcher returns the underlying legacy dispatcher for compatibility.
func (m *Module) Dispatcher() *syncanilist.Dispatcher {
	return m.dispatcher
}

// Describe returns static metadata and capabilities for AniList.
func (m *Module) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "anilist",
		Role:        contracts.RoleTracker,
		DisplayName: "AniList",
		Description: "Anime and manga tracking through the AniList GraphQL API",
		WebsiteURL:  "https://anilist.co",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:             []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeManga},
			AuthFlows:              []contracts.AuthFlow{contracts.AuthFlowDirectToken, contracts.AuthFlowOAuthCode},
			SupportsScrobble:       true,
			SupportsProgress:       true,
			SupportsRatings:        true,
			SupportsRewatch:        true,
			SupportsUndo:           true,
			SupportsWatchlist:      true,
			SupportsManualEdits:    true,
			SupportsCatalog:        true,
			SupportsMetadataLookup: true,
		},
	}
}

// OpenAccount creates an account session bound to the provided credentials.
func (m *Module) OpenAccount(ctx context.Context, binding contracts.AccountBinding) (contracts.TrackerAccount, error) {
	client, err := m.dispatcher.OpenClient(ctx, binding)
	if err != nil {
		return nil, err
	}
	return &Account{
		module:  m,
		binding: binding,
		client:  client,
	}, nil
}

// Account represents an active AniList session for a specific user.
type Account struct {
	module  *Module
	binding contracts.AccountBinding
	client  *goanilist.Client
}

func (a *Account) Descriptor() contracts.ProviderDescriptor {
	return a.module.Describe()
}

func (a *Account) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	return a.module.dispatcher.ExecuteSync(ctx, a.client, a.binding, req)
}
