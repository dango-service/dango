package resolution

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

func TestCommunityMappingDoesNotLeakAnimeToLiveActionShowOrUnmappedID(t *testing.T) {
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	animeJSON := `[
		{"title": "One Piece", "type": "anime", "tvdb_id": "81797", "mal_id": 21, "anilist_id": 21}
	]`
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(animeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := mappings.NewService(dir, nil)

	liveActionShow := &model.OutboxItem{
		MediaType:   "show",
		MediaItemID: "tvdb:392256",
		SeriesTitle: "One Piece",
	}
	if got := CommunityMapping(svc, liveActionShow); got != nil {
		t.Fatalf("expected nil mapping for live-action show with unmapped tvdb ID, got %+v", got)
	}

	unmappedMALAnime := &model.OutboxItem{
		MediaType:   "anime",
		MediaItemID: "mal:9999999",
		SeriesTitle: "One Piece",
	}
	if got := CommunityMapping(svc, unmappedMALAnime); got != nil {
		t.Fatalf("expected nil mapping for explicit unmapped MAL ID, got %+v", got)
	}
}
