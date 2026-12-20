package mappings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/mappings"
)

func TestAniBridgeV3_DetectiveConanSeason25Episode3(t *testing.T) {
	// Exact AniBridge v3 cluster structure from mappings.min.json for Detective Conan S25.
	// Includes both orders (tvdb_show root first and mal/anilist/anidb first) to verify
	// reverse edges never overwrite the authoritative tvdb_show:72454:s25 root entry.
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{
			name: "mal_anilist_before_tvdb_root",
			payload: `{
				"anidb:266:R": {"tvdb_show:72454:s25": {"804-886": "1-83"}},
				"anilist:235": {"mal:235": {"1-1218": "1-1218"}, "tvdb_show:72454:s25": {"804-886": "1-83"}},
				"mal:235": {"anilist:235": {"1-1218": "1-1218"}, "tvdb_show:72454:s25": {"804-886": "1-83"}},
				"tvdb_show:72454:s25": {"anidb:266:R": {"1-83": "804-886"}, "anilist:235": {"1-83": "804-886"}, "mal:235": {"1-83": "804-886"}}
			}`,
		},
		{
			name: "tvdb_root_before_reverse_clusters",
			payload: `{
				"tvdb_show:72454:s25": {"anidb:266:R": {"1-83": "804-886"}, "anilist:235": {"1-83": "804-886"}, "mal:235": {"1-83": "804-886"}},
				"mal:235": {"anilist:235": {"1-1218": "1-1218"}, "tvdb_show:72454:s25": {"804-886": "1-83"}},
				"anilist:235": {"mal:235": {"1-1218": "1-1218"}, "tvdb_show:72454:s25": {"804-886": "1-83"}},
				"anidb:266:R": {"tvdb_show:72454:s25": {"804-886": "1-83"}}
			}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "mappings", "anime_mapping.json"), []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			svc := mappings.NewService(dir, nil)
			if !svc.IsLoaded() {
				t.Fatal("expected AniBridge v3 mappings to load")
			}

			for _, tracker := range []string{"anilist", "mal", "myanimelist"} {
				entry, targetID, targetSeason, targetEpisode, needsReview := svc.ResolveEpisodeMappingByProvider("tvdb", "72454", tracker, 25, 3)
				if entry == nil || needsReview || targetID != "235" || targetSeason != 25 || targetEpisode != 806 {
					t.Fatalf("%s S25E03 => entry=%v targetID=%q season=%d episode=%d review=%t (want id=235 ep=806 review=false)",
						tracker, entry != nil, targetID, targetSeason, targetEpisode, needsReview)
				}
			}

			// Simkl has no explicit AniBridge node here, but consistent ranges across trackers still project S25E03 -> 806.
			entry, _, _, simklEp, simklReview := svc.ResolveEpisodeMappingByProvider("tvdb", "72454", "simkl", 25, 3)
			if entry == nil || simklReview || simklEp != 806 {
				t.Fatalf("simkl S25E03 => entry=%v episode=%d review=%t (want ep=806 review=false)", entry != nil, simklEp, simklReview)
			}

			// Out-of-range episode (S25E90) must flag review instead of guessing.
			_, outID, _, _, outReview := svc.ResolveEpisodeMappingByProvider("tvdb", "72454", "anilist", 25, 90)
			if !outReview || outID != "" {
				t.Fatalf("expected out-of-range S25E90 to require review, got id=%q review=%t", outID, outReview)
			}
		})
	}
}

func TestOutOfRangeSeasonAboveOneDoesNotHijackSeasonZeroSpecial(t *testing.T) {
	payload := `{
		"tvdb_show:72454:s0": {
			"anilist:212994": {"84": "1"},
			"mal:7471": {"84": "1"}
		},
		"tvdb_show:72454:s25": {
			"anilist:235": {"1-83": "804-886"},
			"mal:235": {"1-83": "804-886"}
		},
		"tvdb_show:431162:s0": {
			"anilist:170508": {"1-24": "1-24"},
			"mal:56975": {"1-24": "1-24"}
		},
		"tvdb_show:431162:s3": {
			"anilist:195516": {"1-12": "1-12"},
			"mal:61987": {"1-12": "1-12"}
		}
	}`
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mappings", "anime_mapping.json"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := mappings.NewService(dir, nil)
	for _, tc := range []struct {
		tvdbID  string
		season  int
		episode int
	}{
		{"72454", 25, 84},
		{"431162", 3, 13},
	} {
		for _, tracker := range []string{"anilist", "myanimelist"} {
			_, id, mappedSeason, _, review := svc.ResolveEpisodeMappingByProvider("tvdb", tc.tvdbID, tracker, tc.season, tc.episode)
			if !review || id != "" {
				t.Fatalf("tvdb:%s S%02dE%02d (%s) leaked into id=%q season=%d review=%t (want review=true, id=\"\")",
					tc.tvdbID, tc.season, tc.episode, tracker, id, mappedSeason, review)
			}
		}
	}
}
