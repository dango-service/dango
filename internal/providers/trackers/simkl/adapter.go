package simkl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/providers/contracts"
	syncsimkl "github.com/dango-service/dango/internal/sync/simkl"
	gosimkl "github.com/dango-service/go-simkl"
)

// Module implements contracts.TrackerModule for Simkl.
type Module struct {
	dispatcher *syncsimkl.Dispatcher
}

// NewModule constructs a Simkl tracker module with injected shared catalog metadata access.
func NewModule(db *database.DB, encKey []byte, httpClient *http.Client, catalogSvc contracts.CatalogService, opts ...gosimkl.ClientOption) *Module {
	disp := syncsimkl.NewDispatcher(db, encKey, httpClient, opts...)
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
func (m *Module) Dispatcher() *syncsimkl.Dispatcher {
	return m.dispatcher
}

// Describe returns static metadata and capabilities for Simkl.
func (m *Module) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "simkl",
		Role:        contracts.RoleTracker,
		DisplayName: "Simkl",
		Description: "Unified anime, TV show, and movie tracking through the Simkl API",
		WebsiteURL:  "https://simkl.com",
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes:          []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeShow, contracts.MediaTypeMovie},
			AuthFlows:           []contracts.AuthFlow{contracts.AuthFlowDirectToken, contracts.AuthFlowOAuthCode, contracts.AuthFlowOAuthPKCE},
			SupportsScrobble:    true,
			SupportsProgress:    true,
			SupportsRatings:     true,
			SupportsBatches:     true,
			SupportsUndo:        true,
			SupportsWatchlist:   true,
			SupportsManualEdits: true,
			RequiresClientID:    true,
			MaxBatchSize:        50,
		},
	}
}

// OpenAccount creates an account session bound to the provided credentials.
func (m *Module) OpenAccount(ctx context.Context, binding contracts.AccountBinding) (contracts.TrackerAccount, error) {
	client, err := m.dispatcher.OpenClient(ctx, binding)
	if err != nil {
		if !errors.Is(err, contracts.ErrPermanentConfig) && strings.Contains(strings.ToLower(err.Error()), "client_id_failed") {
			return nil, contracts.WrapPermanent(err, fmt.Sprintf("simkl client_id failed: %v", err))
		}
		return nil, err
	}
	return &Account{
		module:  m,
		binding: binding,
		client:  client,
	}, nil
}

// Account represents an active Simkl session for a specific user.
type Account struct {
	module  *Module
	binding contracts.AccountBinding
	client  *gosimkl.Client
}

func (a *Account) Descriptor() contracts.ProviderDescriptor {
	return a.module.Describe()
}

func (a *Account) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	res, err := a.module.dispatcher.ExecuteSync(ctx, a.client, a.binding, req)
	if err != nil && !errors.Is(err, contracts.ErrPermanentConfig) && strings.Contains(strings.ToLower(err.Error()), "client_id_failed") {
		wrapped := contracts.WrapPermanent(err, fmt.Sprintf("simkl client_id failed: %v", err))
		res.Message = wrapped.Error()
		return res, wrapped
	}
	return res, err
}
