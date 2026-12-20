package trakt

import (
	"context"
	"net/http"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/providers/contracts"
	synctrakt "github.com/dango-service/dango/internal/sync/trakt"
	gotrakt "github.com/dango-service/go-trakt"
)

// Module implements contracts.TrackerModule for Trakt.
type Module struct {
	dispatcher *synctrakt.Dispatcher
}

// NewModule constructs a Trakt tracker module.
func NewModule(db *database.DB, encKey []byte, httpClient *http.Client, opts ...gotrakt.ClientOption) *Module {
	return &Module{
		dispatcher: synctrakt.NewDispatcher(db, encKey, httpClient, opts...),
	}
}

// SetMappingsService injects the optional community mappings service.
func (m *Module) SetMappingsService(svc *mappings.Service) {
	if m.dispatcher != nil {
		m.dispatcher.SetMappingsService(svc)
	}
}

// Dispatcher returns the underlying legacy dispatcher for compatibility.
func (m *Module) Dispatcher() *synctrakt.Dispatcher {
	return m.dispatcher
}

// Describe returns static metadata and capabilities for Trakt.
func (m *Module) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "trakt",
		Role:        contracts.RoleTracker,
		DisplayName: "Trakt",
		Description: "TV show, movie, and anime tracking through the Trakt v2 API",
		WebsiteURL:  "https://trakt.tv",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:          []contracts.MediaType{contracts.MediaTypeShow, contracts.MediaTypeMovie, contracts.MediaTypeAnime},
			AuthFlows:           []contracts.AuthFlow{contracts.AuthFlowDirectToken, contracts.AuthFlowOAuthCode, contracts.AuthFlowOAuthPKCE},
			SupportsScrobble:    true,
			SupportsProgress:    true,
			SupportsRatings:     true,
			SupportsBatches:     true,
			SupportsUndo:        true,
			SupportsWatchlist:   true,
			SupportsManualEdits: false,
			RequiresClientID:    true,
			MaxBatchSize:        100,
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

// Account represents an active Trakt session for a specific user.
type Account struct {
	module  *Module
	binding contracts.AccountBinding
	client  *gotrakt.Client
}

func (a *Account) Descriptor() contracts.ProviderDescriptor {
	return a.module.Describe()
}

func (a *Account) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if strings.HasPrefix(req.MediaType, "plan_") {
		return a.executeWatchlist(ctx, req)
	}
	return a.module.dispatcher.ExecuteSync(ctx, a.client, a.binding, req)
}
