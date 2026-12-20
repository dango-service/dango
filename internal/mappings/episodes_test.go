package mappings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompileEpisodeBlockExpressions(t *testing.T) {
	t.Run("comma lists and open trailing ranges", func(t *testing.T) {
		blk, err := CompileEpisodeBlock("map", "1,3,5-8", "10-")
		if err != nil {
			t.Fatal(err)
		}
		for src, want := range map[int]int{1: 10, 3: 11, 5: 12, 6: 13, 8: 15} {
			got, ok := blk.Match(src)
			if !ok || got != want {
				t.Fatalf("ep %d: got (%d, %v), want (%d, true)", src, got, ok, want)
			}
		}
		for _, miss := range []int{2, 4, 9} {
			if _, ok := blk.Match(miss); ok {
				t.Fatalf("ep %d should not match", miss)
			}
		}
	})

	t.Run("comma list to comma list", func(t *testing.T) {
		blk, err := CompileEpisodeBlock("map", "1,3,5-6", "20,22,25-26")
		if err != nil {
			t.Fatal(err)
		}
		for src, want := range map[int]int{1: 20, 3: 22, 5: 25, 6: 26} {
			got, ok := blk.Match(src)
			if !ok || got != want {
				t.Fatalf("ep %d: got (%d, %v), want (%d, true)", src, got, ok, want)
			}
		}
	})

	t.Run("AniBridge positive ratio aggregates multiple source episodes", func(t *testing.T) {
		blk, err := CompileEpisodeBlock("map", "22-26", "1|5")
		if err != nil {
			t.Fatal(err)
		}
		for ep := 22; ep <= 26; ep++ {
			got, ok := blk.Match(ep)
			if !ok || got != 1 {
				t.Fatalf("ep %d: got (%d, %v), want (1, true)", ep, got, ok)
			}
		}
		if _, ok := blk.Match(27); ok {
			t.Fatal("ep 27 should not match")
		}
	})

	t.Run("AniBridge negative ratio spans multi-part target", func(t *testing.T) {
		blk, err := CompileEpisodeBlock("map", "1", "1-4|-4")
		if err != nil {
			t.Fatal(err)
		}
		got, ok := blk.Match(1)
		if !ok || got != 4 {
			t.Fatalf("ep 1: got (%d, %v), want (4, true)", got, ok)
		}
	})

	t.Run("skip block matches without remapping", func(t *testing.T) {
		blk, err := CompileEpisodeBlock("skip", "1-17,20", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, ep := range []int{1, 10, 17, 20} {
			got, ok := blk.Match(ep)
			if !ok || got != 0 {
				t.Fatalf("ep %d: got (%d, %v), want (0, true)", ep, got, ok)
			}
		}
		if _, ok := blk.Match(18); ok {
			t.Fatal("ep 18 should not match skip block")
		}
	})

	t.Run("invalid blocks are rejected cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			act, src, dst string
		}{
			{"map", "1-4", "1-2"},      // unequal without ratio
			{"map", "1-", "1,2"},       // open source with comma target
			{"map", "1-5", "1|0"},      // zero ratio
			{"map", "1-5|2", "1-5"},    // ratio in source
			{"map", "1-,5", "1-5"},     // open segment before trailing segment
			{"bogus", "1-5", "1-5"},    // unsupported action
		} {
			if _, err := CompileEpisodeBlock(tc.act, tc.src, tc.dst); err == nil {
				t.Fatalf("expected error for %+v", tc)
			}
		}
	})
}

func TestExplicitCatalogIDNeverFallsBackToTitleLookup(t *testing.T) {
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{
		"anilist:99468": {"mal:35860": {"1-12": "1-12"}, "tvdb_show:333333:s1": {"1-12": "1-12"}}
	}`
	animePath := filepath.Join(mappingsDir, "anime_mapping.json")
	if err := os.WriteFile(animePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	mangaPath := filepath.Join(mappingsDir, "manga_mapping.json")
	mangaJSON := `[{"title":"Karakai Jouzu no Takagi-san","type":"manga","anilist_id":85533,"mal_id":78537}]`
	if err := os.WriteFile(mangaPath, []byte(mangaJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := NewService(dir, nil)
	if err := svc.LoadFromDisk(); err != nil {
		t.Fatal(err)
	}

	// Unmatched explicit MAL manga ID must not resolve to the parent manga title or the anime!
	if got := svc.ResolveForTypeWithSeason("Karakai Jouzu no Takagi-san", "manga", 1, map[string]any{"mal_id": 108187}); got != nil {
		t.Fatalf("ResolveForTypeWithSeason fell back to title despite explicit mal_id: %+v", got)
	}
	if got := svc.ResolveWithSeason("Karakai Jouzu no Takagi-san", 1, map[string]any{"mal_id": 108187}); got != nil {
		t.Fatalf("ResolveWithSeason fell back to title despite explicit mal_id: %+v", got)
	}
	// Empty identifiers still resolve by title as expected.
	if got := svc.ResolveForTypeWithSeason("Karakai Jouzu no Takagi-san", "manga", 1, nil); got == nil || got.MALID != 78537 {
		t.Fatalf("expected title fallback without explicit ID, got %+v", got)
	}
}
