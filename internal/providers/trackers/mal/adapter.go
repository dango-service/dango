package mal

import (
	"context"
	"net/http"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/providers/contracts"
	syncmal "github.com/dango-service/dango/internal/sync/mal"
	gomal "github.com/dango-service/go-myanimelist"
)

// Module implements contracts.TrackerModule for MyAnimeList.
type Module struct {
	dispatcher *syncmal.Dispatcher
}

// NewModule constructs a MyAnimeList tracker module with injected shared catalog metadata access.
func NewModule(db *database.DB, encKey []byte, httpClient *http.Client, catalogSvc contracts.CatalogService, malOpts ...gomal.ClientOption) *Module {
	disp := syncmal.NewDispatcher(db, encKey, httpClient, malOpts...)
	if catalogSvc != nil {
		disp.SetCatalogService(catalogSvc)
	}
	return &Module{
		dispatcher: disp,
	}
}

// SetCatalogService injects the shared anonymous catalog metadata service.
func (m *Module) SetCatalogService(svc contracts.CatalogService) {
	if m.dispatcher != nil {
		m.dispatcher.SetCatalogService(svc)
	}
}

// SetMappingsService injects the optional community mappings service.
func (m *Module) SetMappingsService(svc *mappings.Service) {
	if m.dispatcher != nil {
		m.dispatcher.SetMappingsService(svc)
	}
}

// Dispatcher returns the underlying legacy dispatcher for compatibility.
func (m *Module) Dispatcher() *syncmal.Dispatcher {
	return m.dispatcher
}

// Describe returns static metadata and capabilities for MyAnimeList.
func (m *Module) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "myanimelist",
		Role:        contracts.RoleTracker,
		DisplayName: "MyAnimeList",
		Aliases:     []string{"mal"},
		Description: "Anime and manga tracking through the MyAnimeList v2 REST API",
		WebsiteURL:  "https://myanimelist.net",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:             []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeManga},
			AuthFlows:              []contracts.AuthFlow{contracts.AuthFlowDirectToken, contracts.AuthFlowOAuthPKCE},
			SupportsScrobble:       true,
			SupportsProgress:       true,
			SupportsRatings:        true,
			SupportsRewatch:        true,
			SupportsUndo:           true,
			SupportsWatchlist:      true,
			SupportsManualEdits:    true,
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

// Account represents an active MyAnimeList session for a specific user.
type Account struct {
	module  *Module
	binding contracts.AccountBinding
	client  *gomal.Client
}

func (a *Account) Descriptor() contracts.ProviderDescriptor {
	return a.module.Describe()
}

func (a *Account) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	return a.module.dispatcher.ExecuteSync(ctx, a.client, a.binding, req)
}
