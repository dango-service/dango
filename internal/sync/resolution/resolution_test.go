package resolution

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

func TestSourceTitleVariantsUseOnlyTheMatchingProfilesWork(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "titles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, user := range []string{"alice", "bob"} {
		if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, PasswordHash: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	id := "1295026"
	entry := &model.LibraryEntry{UserID: "alice", MediaType: "anime", SourceVideoFormat: "movie", Title: "100 METERS", OriginalTitle: "ひゃくえむ。", TMDBID: &id}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{UserID: "alice", MediaType: "movie", MediaItemID: "tmdb:1295026", SeriesTitle: "100 METERS"}
	got, err := SourceTitleVariants(ctx, db, item, &mappings.Entry{Title: "100 METERS", Synonyms: []string{"100M"}})
	want := []string{"ひゃくえむ。", "100 METERS", "100M"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v: %v", got, want, err)
	}
	item.UserID = "bob"
	got, err = SourceTitleVariants(ctx, db, item, nil)
	if err != nil || !reflect.DeepEqual(got, []string{"100 METERS"}) {
		t.Fatalf("other profile leaked source titles: %#v %v", got, err)
	}
	item.UserID, item.MediaType = "alice", "show"
	got, err = SourceTitleVariants(ctx, db, item, nil)
	if err != nil || !reflect.DeepEqual(got, []string{"100 METERS"}) {
		t.Fatalf("wrong media type leaked source titles: %#v %v", got, err)
	}
}

func TestUntypedAnimeLibraryEntryDoesNotSupplyMovieOrSeriesAliases(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "ambiguous.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "reader", Username: "reader", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	id := "123"
	if err := db.UpsertLibraryEntry(ctx, &model.LibraryEntry{UserID: "reader", MediaType: "anime", Title: "Other work", OriginalTitle: "Wrong alias", TMDBID: &id}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"movie", "anime", "show"} {
		item := &model.OutboxItem{UserID: "reader", MediaType: kind, MediaItemID: "tmdb:123", SeriesTitle: "Correct work"}
		got, err := SourceTitleVariants(ctx, db, item, nil)
		if err != nil || !reflect.DeepEqual(got, []string{"Correct work"}) {
			t.Fatalf("%s: aliases=%v err=%v", kind, got, err)
		}
	}
}

func TestReviewKeepsSourceCategoryAndMovieFormat(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "review-format.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "u", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{UserID: "u", MediaType: "movie", SourceCategory: "anime", VideoFormat: "movie", MediaItemID: "tmdb:123", SeriesTitle: "Film", SeasonNumber: 0, EpisodeNumber: 1, IdempotencyKey: "play"}
	if err := CreateEpisodeMappingReview(ctx, db, item, "trakt"); err != nil {
		t.Fatal(err)
	}
	items, err := db.GetReviews(ctx, "u")
	if err != nil || len(items) != 1 {
		t.Fatalf("reviews=%+v err=%v", items, err)
	}
	var scope map[string]any
	if err := json.Unmarshal([]byte(items[0].SourceScope), &scope); err != nil {
		t.Fatal(err)
	}
	if scope["media_type"] != "anime" || scope["video_format"] != "movie" || items[0].Season != 0 {
		t.Fatalf("review lost source format: %+v %+v", items[0], scope)
	}
}

func TestSearchTitleVariantsIncludesOfficialTitlesAndDeduplicates(t *testing.T) {
	item := &model.OutboxItem{SeriesTitle: "Título localizado"}
	mapped := &mappings.Entry{
		Title:    "Título oficial",
		Synonyms: []string{"Official English Title", "Título localizado", "official english title"},
	}

	got := SearchTitleVariants(item, mapped)
	want := []string{"Título oficial", "Official English Title", "Título localizado"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SearchTitleVariants() = %#v, want %#v", got, want)
	}
}

func TestSearchTitleVariantsHandlesMissingMapping(t *testing.T) {
	item := &model.OutboxItem{SeriesTitle: "  Shōgun   "}
	got := SearchTitleVariants(item, nil)
	want := []string{"Shōgun"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SearchTitleVariants() = %#v, want %#v", got, want)
	}
}
