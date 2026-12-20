package database_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestUnlinkedRatingRespectsLaterManualCatalogAuthority(t *testing.T) {
	for _, test := range []struct {
		name, kind, source, target, localKind, provider, id string
		taskScore, manualScore                              float64
		otherUser, duplicate, wantCurrent                   bool
	}{
		{name: "AniList anime", kind: "anime", source: "anilist:123", localKind: "anime", provider: "anilist", id: "123", taskScore: 3, manualScore: 10},
		{name: "MAL anime", kind: "anime", source: "mal:123", localKind: "anime", provider: "mal", id: "123", taskScore: 3, manualScore: 10},
		{name: "native target fallback", kind: "anime", source: "plex:item", target: "anilist:123", localKind: "anime", provider: "anilist", id: "123", taskScore: 3, manualScore: 10},
		{name: "reading family", kind: "manga", source: "mal:123", localKind: "novel", provider: "mal", id: "123", taskScore: 3, manualScore: 10},
		{name: "TVDB series", kind: "show", source: "tvdb:100", localKind: "series", provider: "tvdb", id: "100", taskScore: 3, manualScore: 10},
		{name: "TMDB movie", kind: "movie", source: "tmdb:100", localKind: "movie", provider: "tmdb", id: "100", taskScore: 3, manualScore: 10},
		{name: "IMDb movie", kind: "movie", source: "imdb:tt123", localKind: "movie", provider: "imdb", id: "tt123", taskScore: 3, manualScore: 10},
		{name: "manual clear", kind: "anime", source: "anilist:123", localKind: "anime", provider: "anilist", id: "123", taskScore: 3, manualScore: 0},
		{name: "same value in duplicate rows", kind: "anime", source: "anilist:123", localKind: "anime", provider: "anilist", id: "123", taskScore: 10, manualScore: 10, duplicate: true, wantCurrent: true},
		{name: "different user", kind: "anime", source: "anilist:123", localKind: "anime", provider: "anilist", id: "123", taskScore: 3, manualScore: 10, otherUser: true, wantCurrent: true},
		{name: "different family", kind: "anime", source: "mal:123", localKind: "manga", provider: "mal", id: "123", taskScore: 3, manualScore: 10, wantCurrent: true},
		{name: "same title is insufficient", kind: "anime", source: "plex:item", target: "unmapped", localKind: "anime", provider: "anilist", id: "123", taskScore: 3, manualScore: 10, wantCurrent: true},
		{name: "prefer source identity", kind: "anime", source: "anilist:123", target: "mal:999", localKind: "anime", provider: "mal", id: "999", taskScore: 3, manualScore: 10, wantCurrent: true},
		{name: "whole show is not an anime season", kind: "anime", source: "tvdb:100", target: "simkl:77", localKind: "anime", provider: "tvdb", id: "100", taskScore: 3, manualScore: 10, wantCurrent: true},
	} {
		for _, archived := range []bool{false, true} {
			suffix := "/pending"
			if archived {
				suffix = "/archived"
			}
			t.Run(test.name+suffix, func(t *testing.T) {
				db := newTestDB(t)
				ctx := context.Background()
				for _, id := range []string{"user", "other"} {
					if err := db.CreateUser(ctx, &model.User{ID: id, Username: id}); err != nil {
						t.Fatal(err)
					}
				}
				item := &model.OutboxItem{ID: "unlinked", UserID: "user", Tracker: "anilist", IdempotencyKey: "plex-rating:before-library", MediaType: "rate_" + test.kind, MediaItemID: test.source, TargetMediaID: test.target, SeriesTitle: "Same title"}
				if err := db.SaveRatingChange(ctx, item.ID, test.taskScore, false); err != nil {
					t.Fatal(err)
				}
				repo := outbox.NewRepository(db.SQLDB())
				if err := repo.Enqueue(ctx, item); err != nil {
					t.Fatal(err)
				}
				if archived {
					if err := repo.MarkCompleted(ctx, item.ID); err != nil {
						t.Fatal(err)
					}
					if _, err := repo.PruneByStatus(ctx, item.UserID, "completed", time.Now().Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				owner := "user"
				if test.otherUser {
					owner = "other"
				}
				copies := 1
				if test.duplicate {
					copies = 2
				}
				for index := 0; index < copies; index++ {
					entry := &model.LibraryEntry{UserID: owner, MediaType: test.localKind, Title: "Same title", Status: "CURRENT", Progress: index}
					catalog, _ := strconv.Atoi(test.id)
					switch test.provider {
					case "anilist":
						entry.AniListID = &catalog
					case "mal":
						entry.MALID = &catalog
					case "tvdb":
						entry.TVDBID = &test.id
					case "tmdb":
						entry.TMDBID = &test.id
					case "imdb":
						entry.IMDBID = &test.id
					}
					if index == 0 {
						if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
							t.Fatal(err)
						}
					} else {
						entry.ID = "duplicate-rating-row"
						_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO library_entries(id,user_id,media_type,title,status,progress,anilist_id,mal_id,tvdb_id,tmdb_id,imdb_id)
							SELECT ?,user_id,media_type,title,status,progress,anilist_id,mal_id,tvdb_id,tmdb_id,imdb_id FROM library_entries WHERE user_id=? LIMIT 1`, entry.ID, owner)
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := db.UpdateLibraryEntryScore(ctx, owner, entry.ID, test.manualScore); err != nil {
						t.Fatal(err)
					}
				}
				current, err := db.IsRatingChangeCurrent(ctx, item.ID)
				if err != nil || current != test.wantCurrent {
					t.Fatalf("current=%t want=%t err=%v", current, test.wantCurrent, err)
				}
			})
		}
	}
}

func TestOnlyNewExplicitRatingIntentMayDifferFromManualScore(t *testing.T) {
	for _, linked := range []bool{false, true} {
		for _, prefix := range []string{"library-rating:", "plex-rating:", "jellyfin-rating:", "dango-fullscan:", "dango-playback-rating:"} {
			suffix := "/unlinked"
			if linked {
				suffix = "/linked"
			}
			t.Run(prefix+suffix, func(t *testing.T) {
				db, entry := ratingAuthorityFixture(t)
				ctx := context.Background()
				id := 123
				if _, err := db.SQLDB().ExecContext(ctx, `UPDATE library_entries SET anilist_id=? WHERE id=?`, id, entry.ID); err != nil {
					t.Fatal(err)
				}
				if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 10); err != nil {
					t.Fatal(err)
				}
				item := &model.OutboxItem{ID: "new-task", UserID: entry.UserID, Tracker: "anilist", MediaType: "rate_anime", MediaItemID: "anilist:123", TargetMediaID: "anilist:123", IdempotencyKey: prefix + "new", SeriesTitle: entry.Title}
				if err := db.SaveRatingChange(ctx, item.ID, 9, false); err != nil {
					t.Fatal(err)
				}
				if linked {
					if err := db.SaveLibraryRatingEdit(ctx, item.ID, "new", entry.ID, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
					t.Fatal(err)
				}
				current, err := db.IsRatingChangeCurrent(ctx, item.ID)
				if err != nil || current != (prefix == "library-rating:") {
					loaded, _ := db.GetOutboxItemByID(ctx, item.ID)
					var editedAt time.Time
					_ = db.SQLDB().QueryRowContext(ctx, `SELECT updated_at FROM library_rating_sources WHERE library_entry_id=?`, entry.ID).Scan(&editedAt)
					t.Fatalf("new task current=%t want explicit=%t err=%v queued=%v loaded=%+v authorityAt=%v", current, prefix == "library-rating:", err, item.CreatedAt, loaded, editedAt)
				}
				if prefix == "library-rating:" {
					if err := db.UpdateLibraryEntryScore(ctx, entry.UserID, entry.ID, 9); err != nil {
						t.Fatal(err)
					}
					if current, err := db.IsRatingChangeCurrent(ctx, item.ID); err != nil || !current {
						t.Fatalf("explicit task became obsolete after saving its value: %t %v", current, err)
					}
				}
			})
		}
	}
}

func TestLegacyManualRatingAlsoOutranksQueuedImports(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "unlinked", true: "linked"}[linked], func(t *testing.T) {
			db, entry := ratingAuthorityFixture(t)
			ctx := context.Background()
			// A database created before rating provenance was tracked.
			if _, err := db.SQLDB().ExecContext(ctx, `UPDATE library_entries SET anilist_id=123,score=10 WHERE id=?`, entry.ID); err != nil {
				t.Fatal(err)
			}
			item := &model.OutboxItem{ID: "legacy-source-task", UserID: entry.UserID, Tracker: "anilist", MediaType: "rate_anime", MediaItemID: "anilist:123", TargetMediaID: "anilist:123", IdempotencyKey: "plex-rating:connection:item:old", SeriesTitle: entry.Title}
			if err := db.SaveRatingChange(ctx, item.ID, 3, false); err != nil {
				t.Fatal(err)
			}
			if linked {
				if err := db.SaveLibraryRatingEdit(ctx, item.ID, "legacy", entry.ID, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			if current, err := db.IsRatingChangeCurrent(ctx, item.ID); err != nil || current {
				t.Fatalf("legacy manual10 lost authority to queued Plex3: current=%t err=%v", current, err)
			}
		})
	}
}
