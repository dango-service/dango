package registry

import (
	"context"
	"sync"
	"testing"

	"github.com/dango-service/dango/internal/providers/contracts"
)

type fakeTracker struct {
	desc contracts.ProviderDescriptor
}

func (f *fakeTracker) Describe() contracts.ProviderDescriptor {
	return f.desc
}

func (f *fakeTracker) OpenAccount(ctx context.Context, binding contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return nil, nil
}

type fakeLibrary struct {
	desc contracts.ProviderDescriptor
}

func (f *fakeLibrary) Describe() contracts.ProviderDescriptor {
	return f.desc
}

func (f *fakeLibrary) OpenConnection(ctx context.Context, binding contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return nil, nil
}

func TestRegistry_RegisterAndResolveTracker(t *testing.T) {
	reg := New()

	mal := &fakeTracker{
		desc: contracts.ProviderDescriptor{
			ID:          "myanimelist",
			Role:        contracts.RoleTracker,
			DisplayName: "MyAnimeList",
			Aliases:     []string{"mal"},
			Capabilities: contracts.Capabilities{
				MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeManga},
			},
			Available: true,
		},
	}

	if err := reg.RegisterTracker(mal); err != nil {
		t.Fatalf("unexpected registration error: %v", err)
	}

	// Lookup by canonical ID
	mod, ok := reg.GetTracker("myanimelist")
	if !ok || mod == nil {
		t.Fatalf("expected to find tracker by canonical ID")
	}
	if mod.Describe().DisplayName != "MyAnimeList" {
		t.Errorf("got %q, want MyAnimeList", mod.Describe().DisplayName)
	}

	// Lookup by alias
	modByAlias, ok := reg.GetTracker("mal")
	if !ok || modByAlias == nil {
		t.Fatalf("expected to find tracker by alias")
	}
	if modByAlias.Describe().ID != "myanimelist" {
		t.Errorf("got ID %q, want myanimelist", modByAlias.Describe().ID)
	}

	// Case and whitespace insensitivity
	canonical, ok := reg.ResolveTrackerID("  MAL  ")
	if !ok || canonical != "myanimelist" {
		t.Errorf("got %q (%v), want myanimelist", canonical, ok)
	}
}

func TestRegistry_RejectsDuplicateAndCollisions(t *testing.T) {
	reg := New()

	t1 := &fakeTracker{
		desc: contracts.ProviderDescriptor{
			ID:   "anilist",
			Role: contracts.RoleTracker,
			Capabilities: contracts.Capabilities{
				MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime},
			},
		},
	}
	if err := reg.RegisterTracker(t1); err != nil {
		t.Fatal(err)
	}

	// Duplicate ID
	if err := reg.RegisterTracker(t1); err == nil {
		t.Errorf("expected error registering duplicate ID, got nil")
	}

	// Alias colliding with existing ID
	t2 := &fakeTracker{
		desc: contracts.ProviderDescriptor{
			ID:      "other",
			Role:    contracts.RoleTracker,
			Aliases: []string{"anilist"},
			Capabilities: contracts.Capabilities{
				MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime},
			},
		},
	}
	if err := reg.RegisterTracker(t2); err == nil {
		t.Errorf("expected error when alias conflicts with registered ID, got nil")
	}
}

func TestRegistry_RejectsInconsistentMetadata(t *testing.T) {
	reg := New()

	// Missing ID
	if err := reg.RegisterTracker(&fakeTracker{desc: contracts.ProviderDescriptor{}}); err == nil {
		t.Errorf("expected error on empty ID, got nil")
	}

	// Wrong role
	wrongRole := &fakeTracker{
		desc: contracts.ProviderDescriptor{
			ID:   "badrole",
			Role: contracts.RoleLibrary,
			Capabilities: contracts.Capabilities{
				MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime},
			},
		},
	}
	if err := reg.RegisterTracker(wrongRole); err == nil {
		t.Errorf("expected error on wrong role, got nil")
	}

	// Empty media types
	noMedia := &fakeTracker{
		desc: contracts.ProviderDescriptor{
			ID:   "nomedia",
			Role: contracts.RoleTracker,
		},
	}
	if err := reg.RegisterTracker(noMedia); err == nil {
		t.Errorf("expected error on empty media types, got nil")
	}
}

func TestRegistry_LibraryRegistration(t *testing.T) {
	reg := New()

	plex := &fakeLibrary{
		desc: contracts.ProviderDescriptor{
			ID:          "plex",
			Role:        contracts.RoleLibrary,
			DisplayName: "Plex Media Server",
			Aliases:     []string{"plex-server"},
			Available:   true,
		},
	}

	if err := reg.RegisterLibrary(plex); err != nil {
		t.Fatalf("unexpected library registration error: %v", err)
	}

	mod, ok := reg.GetLibrary("plex-server")
	if !ok || mod == nil {
		t.Fatalf("expected library found by alias")
	}
	if mod.Describe().ID != "plex" {
		t.Errorf("got %q, want plex", mod.Describe().ID)
	}
}

func TestRegistry_ConcurrentAccess(t *testing.T) {
	reg := New()
	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tr := &fakeTracker{
				desc: contracts.ProviderDescriptor{
					ID:   string(rune('a' + idx)),
					Role: contracts.RoleTracker,
					Capabilities: contracts.Capabilities{
						MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime},
					},
				},
			}
			_ = reg.RegisterTracker(tr)
			_, _ = reg.GetTracker("a")
			_ = reg.TrackerDescriptors()
		}(i)
	}

	wg.Wait()
}
