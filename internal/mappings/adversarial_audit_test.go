package mappings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMappingsAdversarialParsingAndSeasonResolution(t *testing.T) {
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mangaJSON := `[
		{"title": "Death Note", "type": "manga", "mal_id": 21, "anilist_id": 30021, "volumes": {"1": 7, "note": "ignored", "2": 16}}
	]`
	animeJSON := `{
		"$meta": {"schema_version": "3.0.3"},
		"tvdb_movie:35789": {
			"anilist:821": {"1": "1"},
			"mal:821": {"1": "1"}
		},
		"tvdb_show:348545:s1": {
			"mal:38000": {"1-26": "1-26"},
			"anilist:101922": {"1-26": "1-26"}
		},
		"tvdb_show:348545:s3": {
			"mal:47778": {"1-11": "1-11"},
			"anilist:142329": {"1-11": "1-11"}
		},
		"mal:21": {
			"anilist:21": {"1-": "1-"},
			"tvdb_show:81797:s1": {"1-8": "1-8"}
		},
		"anidb:3450:R": {
			"anilist:1410": {"13-24": "1-11"}
		},
		"anidb:13473:R": {
			"anilist:100780": {"1-3": "1-12|-4"}
		},
		"anilist:95": {
			"tmdb_show:37546:s1": {"1-50": "1-25|2"}
		},
		"anilist:400": {
			"tvdb_show:75911:s1": {"1-24": "1-15,17-22,24-26"}
		},
		"anilist:188034": {
			"tvdb_show:262098:s0": {"1-4": "66-68,70-75,77-79|-3"}
		}
	}`
	if err := os.WriteFile(filepath.Join(mappingsDir, "manga_mapping.json"), []byte(mangaJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(animeJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := NewService(dir, nil)
	if !svc.IsLoaded() {
		t.Fatal("expected mappings service to load")
	}

	// 1. tvdb_movie indexed and discoverable
	if movie := svc.FindByTVDB("35789"); movie == nil || movie.MALID != 821 || movie.AniListID != 821 {
		t.Fatalf("tvdb_movie:35789 lookup failed: %+v", movie)
	}

	// 2. Partial corrupt keys in volumes must not wipe valid integer volume boundaries
	manga := svc.FindByMALForType(21, "manga")
	if manga == nil || CalculateVolume(manga, 12) != 2 {
		t.Fatalf("manga volumes failed with non-int sibling key: %+v", manga)
	}

	// 3. MAL ID collision isolated between manga and anime
	anime := svc.FindByMALForType(21, "anime")
	if anime == nil || anime.AniListID != 21 {
		t.Fatalf("anime mal:21 collided or missing: %+v", anime)
	}

	// 4. ResolveForTypeWithSeason picks Season 3 instead of Season 1
	s3 := svc.ResolveForTypeWithSeason("Kimetsu", "anime", 3, map[string]any{"tvdb_id": "348545"})
	if s3 == nil || s3.MALID != 47778 {
		t.Fatalf("expected season 3 MAL 47778, got %+v", s3)
	}

	// 5. Unequal closed range must NOT clamp ep 24 onto ep 11
	mismatch := svc.FindByAniDB("3450")
	if mismatch == nil {
		t.Fatal("missing anidb:3450")
	}
	if _, ep23, ok23 := mismatch.FindTarget("anilist", 23); !ok23 || ep23 != 11 {
		t.Fatalf("ep 23 expected 11, got %d ok=%t", ep23, ok23)
	}
	if _, ep24, ok24 := mismatch.FindTarget("anilist", 24); ok24 {
		t.Fatalf("ep 24 out of target range 1-11 should return false, got %d", ep24)
	}

	// 6. Negative pipe ratio (1-3 -> 1-12|-4)
	splitNeg := svc.FindByAniDB("13473")
	for src, want := range map[int]int{1: 4, 2: 8, 3: 12} {
		if _, got, ok := splitNeg.FindTarget("anilist", src); !ok || got != want {
			t.Fatalf("1-12|-4 ep %d want %d, got %d ok=%t", src, want, got, ok)
		}
	}

	// 7. Positive pipe ratio (1-50 -> 1-25|2)
	mergePos := svc.FindByAniListForType(95, "anime")
	for src, want := range map[int]int{1: 1, 2: 1, 3: 2, 4: 2, 49: 25, 50: 25} {
		if _, got, ok := mergePos.FindTarget("tmdb_show", src); !ok || got != want {
			t.Fatalf("1-25|2 ep %d want %d, got %d ok=%t", src, want, got, ok)
		}
	}

	// 8. Comma-separated target episodes (1-24 -> 1-15,17-22,24-26)
	comma := svc.FindByAniListForType(400, "anime")
	for src, want := range map[int]int{1: 1, 15: 15, 16: 17, 21: 22, 22: 24, 24: 26} {
		if _, got, ok := comma.FindTarget("tvdb_show", src); !ok || got != want {
			t.Fatalf("comma range ep %d want %d, got %d ok=%t", src, want, got, ok)
		}
	}

	// 9. Comma + negative pipe ratio (1-4 -> 66-68,70-75,77-79|-3)
	commaPipe := svc.FindByAniListForType(188034, "anime")
	for src, want := range map[int]int{1: 68, 2: 72, 3: 75, 4: 79} {
		if _, got, ok := commaPipe.FindTarget("tvdb_show", src); !ok || got != want {
			t.Fatalf("comma+pipe ep %d want %d, got %d ok=%t", src, want, got, ok)
		}
	}
}

func TestRealServerDatasetMappingsRegressionAudit(t *testing.T) {
	realDataDir := filepath.Join("..", "..", "data")
	if _, err := os.Stat(filepath.Join(realDataDir, "mappings", "anime_mapping.json")); err != nil {
		t.Skip("cloned real server mappings not present")
	}

	svc := NewService(realDataDir, nil)
	if !svc.IsLoaded() || svc.Count() < 90000 {
		t.Fatalf("expected real datasets loaded, count=%d", svc.Count())
	}

	// Verify real MAL ID collision mal:21 (One Piece anime vs Death Note manga)
	opAnime := svc.FindByMALForType(21, "anime")
	dnManga := svc.FindByMALForType(21, "manga")
	if opAnime == nil || opAnime.AniListID != 21 || dnManga == nil || dnManga.AniListID != 30021 {
		t.Fatalf("mal:21 isolation broken: anime=%+v manga=%+v", opAnime, dnManga)
	}

	// Verify real tvdb_movie:35789
	if mv := svc.FindByTVDB("35789"); mv == nil || mv.MALID != 821 {
		t.Fatalf("real tvdb_movie:35789 missing: %+v", mv)
	}

	// Verify real comma-mapped Aria / anilist:400 -> tvdb_show:75911:s1 (ep 16 -> 17, ep 22 -> 24)
	if aria := svc.FindByAniListForType(400, "anime"); aria == nil {
		t.Fatal("real anilist:400 missing")
	} else if _, ep16, ok := aria.FindTarget("tvdb_show", 16); !ok || ep16 != 17 {
		t.Fatalf("real anilist:400 ep 16 want 17, got %d ok=%t", ep16, ok)
	}

	// Verify real pipe-ratio anime anidb:13473 -> anilist:100780 (ep 3 -> 12)
	if sp := svc.FindByAniDB("13473"); sp == nil {
		t.Fatal("real anidb:13473 missing")
	} else if _, ep3, ok := sp.FindTarget("anilist", 3); !ok || ep3 != 12 {
		t.Fatalf("real anidb:13473 ep 3 want 12, got %d ok=%t", ep3, ok)
	}

	// Verify Kimetsu s3 via ResolveForTypeWithSeason
	if kny3 := svc.ResolveForTypeWithSeason("Kimetsu no Yaiba", "anime", 3, map[string]any{"tvdb_id": "348545"}); kny3 == nil || kny3.MALID != 47778 {
		t.Fatalf("real Kimetsu s3 lookup got %+v", kny3)
	}
}
