package mappings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScopedLookupsIsolateSimultaneousMALCollisions(t *testing.T) {
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Same numeric MAL ID (52991) and colliding title in anime and manga datasets
	animeJSON := `[
		{"title": "Collision Work", "type": "anime", "mal_id": 52991, "anilist_id": 154587}
	]`
	mangaJSON := `[
		{"title": "Collision Work", "type": "manhwa", "mal_id": 52991, "anilist_id": 999888},
		{"title": "Collision Work", "type": "novel", "mal_id": 52991, "anilist_id": 777666}
	]`
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(animeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "manga_mapping.json"), []byte(mangaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := NewService(dir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected mappings service to load both datasets")
	}
	if entry := svc.FindByMALForType(52991, "novel"); entry == nil || entry.AniListID != 777666 {
		t.Fatalf("novel ID lookup borrowed a comic: %+v", entry)
	}
	if entry := svc.FindByTitleForType("Collision Work", "novel"); entry == nil || entry.AniListID != 777666 {
		t.Fatalf("novel title lookup borrowed a comic: %+v", entry)
	}

	// Reading variants must resolve to the manga entry, never the anime entry
	for _, readingType := range []string{"manga", "manhwa", "manhua", "oneshot"} {
		byMAL := svc.FindByMALForType(52991, readingType)
		if byMAL == nil || byMAL.AniListID != 999888 {
			t.Fatalf("FindByMALForType(52991, %q) = %+v; want AniListID=999888", readingType, byMAL)
		}
		byTitle := svc.FindByTitleForType("Collision Work", readingType)
		if byTitle == nil || byTitle.AniListID != 999888 {
			t.Fatalf("FindByTitleForType(%q) = %+v; want AniListID=999888", readingType, byTitle)
		}
	}

	// Anime must resolve to the anime entry
	animeByMAL := svc.FindByMALForType(52991, "anime")
	if animeByMAL == nil || animeByMAL.AniListID != 154587 {
		t.Fatalf("FindByMALForType(52991, anime) = %+v; want AniListID=154587", animeByMAL)
	}
	animeByTitle := svc.FindByTitleForType("Collision Work", "anime")
	if animeByTitle == nil || animeByTitle.AniListID != 154587 {
		t.Fatalf("FindByTitleForType(anime) = %+v; want AniListID=154587", animeByTitle)
	}

	// Opposite AniList ID must return nil for the wrong family
	if cross := svc.FindByAniListForType(154587, "manga"); cross != nil {
		t.Fatalf("FindByAniListForType(154587, manga) = %+v; want nil", cross)
	}
	if cross := svc.FindByAniListForType(999888, "anime"); cross != nil {
		t.Fatalf("FindByAniListForType(999888, anime) = %+v; want nil", cross)
	}
}

func TestResolveMatchesTMDBAndIMDbWithoutAniDB(t *testing.T) {
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	animeJSON := `[
		{"title": "No AniDB Anime", "type": "anime", "mal_id": 50001, "anilist_id": 150001, "tmdb_id": "204060", "imdb_id": "tt7654321"}
	]`
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(animeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := NewService(dir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected mappings service to load")
	}
	if got := svc.Resolve("", map[string]any{"tmdb_id": 204060}); got == nil || got.AniListID != 150001 {
		t.Fatalf("Resolve by tmdb_id = %+v; want AniListID=150001", got)
	}
	if got := svc.Resolve("", map[string]any{"imdb_id": "tt7654321"}); got == nil || got.MALID != 50001 {
		t.Fatalf("Resolve by imdb_id = %+v; want MALID=50001", got)
	}
	if got := svc.ResolveForTypeWithSeason("", "anime", 1, map[string]any{"tmdb_id": "204060"}); got == nil || got.AniListID != 150001 {
		t.Fatalf("ResolveForTypeWithSeason by tmdb_id = %+v; want AniListID=150001", got)
	}
}
