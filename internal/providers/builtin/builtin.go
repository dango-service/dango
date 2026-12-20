package builtin

import (
	"fmt"
	"net/http"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/libraries/jellyfin"
	"github.com/dango-service/dango/internal/providers/libraries/plex"
	"github.com/dango-service/dango/internal/providers/libraries/silo"
	"github.com/dango-service/dango/internal/providers/registry"
	"github.com/dango-service/dango/internal/providers/trackers/anilist"
	"github.com/dango-service/dango/internal/providers/trackers/mal"
	"github.com/dango-service/dango/internal/providers/trackers/simkl"
	"github.com/dango-service/dango/internal/providers/trackers/trakt"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	goplex "github.com/dango-service/go-plex"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
)

// BuiltinModules wraps initialized built-in tracker and library module instances.
type BuiltinModules struct {
	AniList  *anilist.Module
	MAL      *mal.Module
	Trakt    *trakt.Module
	Simkl    *simkl.Module
	Plex     *plex.Module
	Jellyfin *jellyfin.Module
	Silo     *silo.Module
	Catalog  contracts.CatalogService
}

// RegisterBuiltinTrackers instantiates and registers standard tracker modules into the registry.
func RegisterBuiltinTrackers(
	reg *registry.ProviderRegistry,
	db *database.DB,
	encKey []byte,
	httpClient *http.Client,
	mappingsSvc *mappings.Service,
	anilistOpts []goanilist.ClientOption,
	malOpts []gomal.ClientOption,
	traktOpts []gotrakt.ClientOption,
	simklOpts []gosimkl.ClientOption,
) (*BuiltinModules, error) {
	if reg == nil {
		return nil, fmt.Errorf("builtin: registry cannot be nil")
	}

	sharedCatalog := catalog.NewSharedCatalogServiceWithClient(mappingsSvc, httpClient, anilistOpts...)

	aniMod := anilist.NewModule(db, encKey, httpClient, anilistOpts...)
	if mappingsSvc != nil {
		aniMod.SetMappingsService(mappingsSvc)
	}
	if err := reg.RegisterTracker(aniMod); err != nil {
		return nil, fmt.Errorf("builtin: register anilist: %w", err)
	}

	malMod := mal.NewModule(db, encKey, httpClient, sharedCatalog, malOpts...)
	if mappingsSvc != nil {
		malMod.SetMappingsService(mappingsSvc)
	}
	if err := reg.RegisterTracker(malMod); err != nil {
		return nil, fmt.Errorf("builtin: register mal: %w", err)
	}

	traktMod := trakt.NewModule(db, encKey, httpClient, traktOpts...)
	traktMod.Dispatcher().SetCatalogService(sharedCatalog)
	if mappingsSvc != nil {
		traktMod.SetMappingsService(mappingsSvc)
	}
	if err := reg.RegisterTracker(traktMod); err != nil {
		return nil, fmt.Errorf("builtin: register trakt: %w", err)
	}

	simklMod := simkl.NewModule(db, encKey, httpClient, sharedCatalog, simklOpts...)
	if mappingsSvc != nil {
		simklMod.SetMappingsService(mappingsSvc)
	}
	if err := reg.RegisterTracker(simklMod); err != nil {
		return nil, fmt.Errorf("builtin: register simkl: %w", err)
	}

	// Register built-in library modules
	plexMod := plex.NewModule(goplex.WithHTTPClient(httpClient))
	if err := reg.RegisterLibrary(plexMod); err != nil {
		return nil, fmt.Errorf("builtin: register plex: %w", err)
	}

	jellyfinMod := jellyfin.NewModule()
	if err := reg.RegisterLibrary(jellyfinMod); err != nil {
		return nil, fmt.Errorf("builtin: register jellyfin: %w", err)
	}
	siloMod := silo.NewModule(httpClient)
	if err := reg.RegisterLibrary(siloMod); err != nil {
		return nil, fmt.Errorf("builtin: register silo: %w", err)
	}

	return &BuiltinModules{
		Silo:     siloMod,
		AniList:  aniMod,
		MAL:      malMod,
		Trakt:    traktMod,
		Simkl:    simklMod,
		Plex:     plexMod,
		Jellyfin: jellyfinMod,
		Catalog:  sharedCatalog,
	}, nil
}
