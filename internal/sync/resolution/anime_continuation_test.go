package resolution

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

func continuationService(t *testing.T, data string) *mappings.Service {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mappings", "mappings_anime.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return mappings.NewService(dir, nil)
}

func TestCanContinueAnimeMapping(t *testing.T) {
	regular := continuationService(t, `{"tvdb_show:470347:s1":{"anilist:202250":{"1-6":"1-6"},"mal:62922":{"1-6":"1-6"}}}`)
	item := &model.OutboxItem{MediaType: "anime", MediaItemID: "tvdb:470347", SeasonNumber: 1, EpisodeNumber: 7}
	if !CanContinueAnimeMapping(regular, item, "mal", "62922", 0, "currently_airing") {
		t.Fatal("ongoing episode 7 should continue")
	}
	if !CanContinueAnimeMapping(regular, item, "anilist", "202250", 12, "FINISHED") {
		t.Fatal("finished episode 7 of 12 should continue")
	}
	if CanContinueAnimeMapping(regular, item, "mal", "62922", 6, "finished_airing") {
		t.Fatal("episode past finished total should be reviewed")
	}
	if CanContinueAnimeMapping(regular, item, "mal", "999", 12, "finished_airing") {
		t.Fatal("wrong destination ID accepted")
	}
	item.EpisodeNumber = 500
	if !ExceedsKnownAnimeTotal(regular, item, "mal", "62922", 12) || ExceedsKnownAnimeTotal(regular, item, "mal", "999", 12) || ExceedsKnownAnimeTotal(regular, item, "mal", "62922", 0) {
		t.Fatal("known total must reject only the confirmed 1:1 destination")
	}
	if CanContinueAnimeMapping(regular, item, "mal", "62922", 0, "currently_airing") || CanContinueAnimeMapping(regular, item, "mal", "62922", 12, "currently_airing") {
		t.Fatal("unbounded episode 500 accepted as a continuation")
	}
	item.EpisodeNumber = 7
	item.SeasonNumber = 0
	if CanContinueAnimeMapping(regular, item, "mal", "62922", 12, "finished_airing") {
		t.Fatal("special accepted")
	}
	item.SeasonNumber = 1

	offset := continuationService(t, `{"tvdb_show:470347:s1":{"mal:62922":{"1-6":"7-12"}}}`)
	if CanContinueAnimeMapping(offset, item, "mal", "62922", 24, "finished_airing") {
		t.Fatal("offset mapping accepted")
	}
	split := continuationService(t, `{"tvdb_show:470347:s1":{"mal:62922":{"1-6":"1-6","7-12":"7-12"}}}`)
	item.EpisodeNumber = 13
	if CanContinueAnimeMapping(split, item, "mal", "62922", 24, "finished_airing") {
		t.Fatal("split mapping accepted")
	}
}
