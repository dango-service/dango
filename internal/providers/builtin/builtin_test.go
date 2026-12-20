package builtin

import (
	"net/http"
	"testing"

	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
)

func TestRegisterBuiltinTrackers_CompletenessAndResolution(t *testing.T) {
	reg := registry.New()

	modules, err := RegisterBuiltinTrackers(reg, nil, []byte("01234567890123456789012345678901"), http.DefaultClient, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected registration failure: %v", err)
	}
	if modules == nil {
		t.Fatalf("expected non-nil BuiltinModules")
	}

	// Verify all 4 trackers are present
	trackers := reg.TrackerDescriptors()
	if len(trackers) != 4 {
		t.Errorf("got %d trackers, want 4", len(trackers))
	}

	// Verify the three built-in libraries are present.
	libraries := reg.LibraryDescriptors()
	if len(libraries) != 3 {
		t.Errorf("got %d libraries, want 3", len(libraries))
	}

	// Test alias resolution
	cases := []struct {
		input      string
		expectedID string
		isTracker  bool
	}{
		{"anilist", "anilist", true},
		{"mal", "myanimelist", true},
		{"myanimelist", "myanimelist", true},
		{"simkl", "simkl", true},
		{"trakt", "trakt", true},
		{"plex", "plex", false},
		{"plex-server", "plex", false},
		{"jellyfin", "jellyfin", false},
		{"emby", "jellyfin", false},
		{"silo", "silo", false},
		{"silo-server", "silo", false},
	}

	for _, tc := range cases {
		if tc.isTracker {
			id, ok := reg.ResolveTrackerID(tc.input)
			if !ok || id != tc.expectedID {
				t.Errorf("ResolveTrackerID(%q) = (%q, %v); want (%q, true)", tc.input, id, ok, tc.expectedID)
			}
			mod, exists := reg.GetTracker(tc.input)
			if !exists || mod == nil || mod.Describe().ID != tc.expectedID {
				t.Errorf("GetTracker(%q) failed or returned wrong ID", tc.input)
			}
		} else {
			id, ok := reg.ResolveLibraryID(tc.input)
			if !ok || id != tc.expectedID {
				t.Errorf("ResolveLibraryID(%q) = (%q, %v); want (%q, true)", tc.input, id, ok, tc.expectedID)
			}
			mod, exists := reg.GetLibrary(tc.input)
			if !exists || mod == nil || mod.Describe().ID != tc.expectedID {
				t.Errorf("GetLibrary(%q) failed or returned wrong ID", tc.input)
			}
		}
	}

	// Verify all descriptors have valid non-empty capabilities
	for _, desc := range reg.AllDescriptors() {
		if desc.ID == "" {
			t.Errorf("descriptor has empty ID")
		}
		if desc.DisplayName == "" {
			t.Errorf("descriptor %q has empty DisplayName", desc.ID)
		}
		if len(desc.Capabilities.MediaTypes) == 0 {
			t.Errorf("descriptor %q has no media types declared", desc.ID)
		}
		if desc.Role != contracts.RoleTracker && desc.Role != contracts.RoleLibrary {
			t.Errorf("descriptor %q has unknown role %q", desc.ID, desc.Role)
		}
	}
}
