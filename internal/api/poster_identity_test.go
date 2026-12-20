package api

import (
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestPosterCacheIdentitySurvivesMetadataRefresh(t *testing.T) {
	id := 123
	entry := &model.LibraryEntry{MediaType: "anime", Title: "Spanish title", PosterURL: "https://example.org/old.jpg", AniListID: &id}
	before := posterCacheIdentity(entry)
	entry.Title = "Updated title"
	entry.PosterURL = "https://example.org/new.jpg"
	if after := posterCacheIdentity(entry); after != before {
		t.Fatalf("metadata refresh invalidated catalog poster: %q != %q", after, before)
	}
	id = 456
	if after := posterCacheIdentity(entry); after == before {
		t.Fatal("different catalog identity reused a season poster")
	}
}
