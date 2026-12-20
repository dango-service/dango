package registry

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/dango-service/dango/internal/providers/contracts"
)

// ProviderRegistry provides thread-safe registration and resolution of provider modules.
// It performs strictly passive validation without touching network, disk, or credentials.
type ProviderRegistry struct {
	mu           sync.RWMutex
	trackers     map[string]contracts.TrackerModule
	libraries    map[string]contracts.LibraryModule
	trackerAlias map[string]string
	libraryAlias map[string]string
}

// New creates a fresh, empty ProviderRegistry instance.
func New() *ProviderRegistry {
	return &ProviderRegistry{
		trackers:     make(map[string]contracts.TrackerModule),
		libraries:    make(map[string]contracts.LibraryModule),
		trackerAlias: make(map[string]string),
		libraryAlias: make(map[string]string),
	}
}

// RegisterTracker registers a tracker module and its aliases into the registry.
func (r *ProviderRegistry) RegisterTracker(mod contracts.TrackerModule) error {
	if mod == nil {
		return fmt.Errorf("registry: tracker module cannot be nil")
	}

	desc := mod.Describe()
	id := strings.ToLower(strings.TrimSpace(desc.ID))
	if id == "" {
		return fmt.Errorf("registry: tracker descriptor must have a non-empty ID")
	}
	if desc.Role != contracts.RoleTracker {
		return fmt.Errorf("registry: tracker module %q must declare role %q, got %q", id, contracts.RoleTracker, desc.Role)
	}
	if len(desc.Capabilities.MediaTypes) == 0 {
		return fmt.Errorf("registry: tracker module %q must support at least one media type", id)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.trackers[id]; exists {
		return fmt.Errorf("registry: tracker module %q is already registered", id)
	}
	if _, isAlias := r.trackerAlias[id]; isAlias {
		return fmt.Errorf("registry: tracker ID %q conflicts with an existing alias", id)
	}

	// Validate aliases
	aliases := make([]string, 0, len(desc.Aliases))
	for _, rawAlias := range desc.Aliases {
		alias := strings.ToLower(strings.TrimSpace(rawAlias))
		if alias == "" || alias == id {
			continue
		}
		if _, exists := r.trackers[alias]; exists {
			return fmt.Errorf("registry: tracker alias %q for %q conflicts with registered tracker ID", alias, id)
		}
		if existingTarget, isAlias := r.trackerAlias[alias]; isAlias && existingTarget != id {
			return fmt.Errorf("registry: tracker alias %q for %q conflicts with alias already pointing to %q", alias, id, existingTarget)
		}
		aliases = append(aliases, alias)
	}

	r.trackers[id] = mod
	for _, alias := range aliases {
		r.trackerAlias[alias] = id
	}

	return nil
}

// RegisterLibrary registers a media library server module into the registry.
func (r *ProviderRegistry) RegisterLibrary(mod contracts.LibraryModule) error {
	if mod == nil {
		return fmt.Errorf("registry: library module cannot be nil")
	}

	desc := mod.Describe()
	id := strings.ToLower(strings.TrimSpace(desc.ID))
	if id == "" {
		return fmt.Errorf("registry: library descriptor must have a non-empty ID")
	}
	if desc.Role != contracts.RoleLibrary {
		return fmt.Errorf("registry: library module %q must declare role %q, got %q", id, contracts.RoleLibrary, desc.Role)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.libraries[id]; exists {
		return fmt.Errorf("registry: library module %q is already registered", id)
	}
	if _, isAlias := r.libraryAlias[id]; isAlias {
		return fmt.Errorf("registry: library ID %q conflicts with an existing alias", id)
	}

	aliases := make([]string, 0, len(desc.Aliases))
	for _, rawAlias := range desc.Aliases {
		alias := strings.ToLower(strings.TrimSpace(rawAlias))
		if alias == "" || alias == id {
			continue
		}
		if _, exists := r.libraries[alias]; exists {
			return fmt.Errorf("registry: library alias %q for %q conflicts with registered library ID", alias, id)
		}
		if existingTarget, isAlias := r.libraryAlias[alias]; isAlias && existingTarget != id {
			return fmt.Errorf("registry: library alias %q for %q conflicts with alias already pointing to %q", alias, id, existingTarget)
		}
		aliases = append(aliases, alias)
	}

	r.libraries[id] = mod
	for _, alias := range aliases {
		r.libraryAlias[alias] = id
	}

	return nil
}

// ResolveTrackerID resolves an ID or alias to the canonical tracker ID.
func (r *ProviderRegistry) ResolveTrackerID(idOrAlias string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(idOrAlias))
	if norm == "" {
		return "", false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if canonical, isAlias := r.trackerAlias[norm]; isAlias {
		return canonical, true
	}
	if _, exists := r.trackers[norm]; exists {
		return norm, true
	}
	return "", false
}

// TrackerAliases returns a copy of all registered tracker alias -> canonical ID mappings.
func (r *ProviderRegistry) TrackerAliases() map[string]string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.trackerAlias) == 0 {
		return nil
	}
	copied := make(map[string]string, len(r.trackerAlias))
	for alias, canonical := range r.trackerAlias {
		copied[alias] = canonical
	}
	return copied
}

// GetTracker retrieves a registered tracker module by its canonical ID or alias.
func (r *ProviderRegistry) GetTracker(idOrAlias string) (contracts.TrackerModule, bool) {
	canonical, ok := r.ResolveTrackerID(idOrAlias)
	if !ok {
		return nil, false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	mod, exists := r.trackers[canonical]
	return mod, exists
}

// ResolveLibraryID resolves an ID or alias to the canonical library ID.
func (r *ProviderRegistry) ResolveLibraryID(idOrAlias string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(idOrAlias))
	if norm == "" {
		return "", false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if canonical, isAlias := r.libraryAlias[norm]; isAlias {
		return canonical, true
	}
	if _, exists := r.libraries[norm]; exists {
		return norm, true
	}
	return "", false
}

// GetLibrary retrieves a registered library module by its canonical ID or alias.
func (r *ProviderRegistry) GetLibrary(idOrAlias string) (contracts.LibraryModule, bool) {
	canonical, ok := r.ResolveLibraryID(idOrAlias)
	if !ok {
		return nil, false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	mod, exists := r.libraries[canonical]
	return mod, exists
}

// TrackerDescriptors returns descriptors for all registered trackers, sorted by ID.
func (r *ProviderRegistry) TrackerDescriptors() []contracts.ProviderDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()

	keys := make([]string, 0, len(r.trackers))
	for k := range r.trackers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	res := make([]contracts.ProviderDescriptor, 0, len(keys))
	for _, k := range keys {
		res = append(res, r.trackers[k].Describe())
	}
	return res
}

// LibraryDescriptors returns descriptors for all registered libraries, sorted by ID.
func (r *ProviderRegistry) LibraryDescriptors() []contracts.ProviderDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()

	keys := make([]string, 0, len(r.libraries))
	for k := range r.libraries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	res := make([]contracts.ProviderDescriptor, 0, len(keys))
	for _, k := range keys {
		res = append(res, r.libraries[k].Describe())
	}
	return res
}

// AllDescriptors returns descriptors for all registered providers, sorted by role then ID.
func (r *ProviderRegistry) AllDescriptors() []contracts.ProviderDescriptor {
	trackers := r.TrackerDescriptors()
	libraries := r.LibraryDescriptors()
	return append(trackers, libraries...)
}
