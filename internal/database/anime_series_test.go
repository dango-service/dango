package database_test

import (
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestLibraryClassifiesSeriesBeforeCountingAndPaging(t *testing.T) {
	db := newTestDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		if err := db.CreateUser(ctx, &model.User{ID: id, Username: id, Role: "member", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	series, distinct, legacy := "123", "456", "789"
	mal, ani := 12, 56
	for _, row := range []model.LibraryEntry{
		{UserID: "a", MediaType: "show", Title: "Classified by MAL", MALID: &mal},
		{UserID: "a", MediaType: "show", Title: "Classified by AniList", AniListID: &ani},
		{UserID: "a", MediaType: "show", Title: "Classified by tracker", TVDBID: &series},
		{UserID: "a", MediaType: "show", Title: "Live action", TVDBID: &distinct},
		{UserID: "a", MediaType: "novel", Title: "Classified by MAL", MALID: &mal},
		{UserID: "a", MediaType: "show", Title: "Legacy copy", TVDBID: &legacy},
		{UserID: "a", MediaType: "anime", Title: "Verified native series", TVDBID: &legacy},
		{UserID: "b", MediaType: "show", Title: "Another account", TVDBID: &series},
	} {
		if err := db.UpsertLibraryEntry(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := db.RecordAnimeSeries(ctx, "a", "tvdb:"+series); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		user, category string
		count          int
	}{{"a", "series", 1}, {"a", "anime", 4}, {"a", "reading", 1}, {"a", "all", 6}, {"b", "series", 1}, {"b", "anime", 0}} {
		rows, total, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: tc.user, MediaType: tc.category, CatalogCategories: true, Limit: 1})
		if err != nil || total != tc.count || len(rows) != min(1, tc.count) {
			t.Fatalf("%+v: total=%d rows=%d err=%v", tc, total, len(rows), err)
		}
		if tc.category == "series" && tc.user == "a" && rows[0].Title != "Live action" {
			t.Fatalf("unexpected series %s", rows[0].Title)
		}
	}
	rows, _, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: "a", MediaType: "anime", CatalogCategories: true, Search: "Classified by tracker"})
	if err != nil || len(rows) != 1 || rows[0].MediaType != "show" || rows[0].LibraryCategory != "anime" {
		t.Fatalf("lost source type or category: %+v %v", rows, err)
	}
	stats, err := db.GetLibraryStats(ctx, "a")
	if err != nil || stats.TotalAnime != 4 || stats.TotalShows != 1 || stats.TotalItems != 6 {
		t.Fatalf("stats %+v, %v", stats, err)
	}
}

func TestLibraryUsesCompletedTrackerSyncForSeriesCategory(t *testing.T) {
	for _, tc := range []struct {
		name, tracker, kind, target, source, status string
		otherUser, wantAnime                        bool
	}{
		{name: "AniList playback", tracker: "anilist", kind: "anime", target: "anilist:102", source: "tvdb:42", status: "completed", wantAnime: true},
		{name: "MAL playback", tracker: "myanimelist", kind: "show", target: "mal:567", source: "tvdb:42", status: "completed", wantAnime: true},
		{name: "Manual edit linked to the library row", tracker: "anilist", kind: "edit_anime", target: "anilist:102", source: "mal:567", status: "completed", wantAnime: true},
		{name: "Different adaptation with same title", tracker: "anilist", kind: "anime", target: "anilist:102", source: "tvdb:43", status: "completed"},
		{name: "Rating linked to the library row", tracker: "anilist", kind: "rate_anime", target: "anilist:102", source: "mal:567", status: "completed", wantAnime: true},
		{name: "Planning linked to the library row", tracker: "anilist", kind: "plan_anime", target: "anilist:102", source: "mal:567", status: "completed", wantAnime: true},
		{name: "Dry run", tracker: "anilist", kind: "anime", target: "anilist:102", source: "tvdb:42", status: "simulated"},
		{name: "Pending", tracker: "anilist", kind: "anime", target: "anilist:102", source: "tvdb:42", status: "pending"},
		{name: "Reading catalog", tracker: "anilist", kind: "novel", target: "anilist:102", source: "tvdb:42", status: "completed"},
		{name: "Movie namespace", tracker: "anilist", kind: "movie", target: "anilist:102", source: "tvdb:42", status: "completed"},
		{name: "Unresolved destination", tracker: "anilist", kind: "show", target: "mal:567", source: "tvdb:42", status: "completed"},
		{name: "Malformed destination", tracker: "anilist", kind: "anime", target: "anilist:102x", source: "tvdb:42", status: "completed"},
		{name: "Different user", tracker: "anilist", kind: "anime", target: "anilist:102", source: "tvdb:42", status: "completed", otherUser: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := t.Context()
			for _, user := range []string{"owner", "other"} {
				if err := db.CreateUser(ctx, &model.User{ID: user, Username: user}); err != nil {
					t.Fatal(err)
				}
			}
			tvdb := "42"
			row := &model.LibraryEntry{UserID: "owner", MediaType: "show", Title: "Shared title", TVDBID: &tvdb, Progress: 3}
			if err := db.UpsertLibraryEntry(ctx, row); err != nil {
				t.Fatal(err)
			}
			user := "owner"
			if tc.otherUser {
				user = "other"
			}
			event := &model.OutboxItem{ID: "event", IdempotencyKey: "key", UserID: user, Tracker: tc.tracker, MediaType: tc.kind, MediaItemID: tc.source, TargetMediaID: tc.target, SeriesTitle: row.Title, SeasonNumber: 1, EpisodeNumber: 3}
			repo := outbox.NewRepository(db.SQLDB())
			switch tc.kind {
			case "edit_anime":
				if err := db.SaveManualCorrection(ctx, event.ID, "group", row.ID, "CURRENT", "CURRENT", 3); err != nil {
					t.Fatal(err)
				}
			case "rate_anime":
				if err := db.SaveRatingChange(ctx, event.ID, 8, false); err != nil {
					t.Fatal(err)
				}
				if err := db.SaveLibraryRatingEdit(ctx, event.ID, "group", row.ID, nil); err != nil {
					t.Fatal(err)
				}
			case "plan_anime":
				if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO watchlist_works(id,user_id,media_type,library_entry_id) VALUES('work',?,'anime',?)`, user, row.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO watchlist_intents(user_id,tracker,media_type,target_id,work_id,event_id) VALUES(?,?,'anime',?,'work',?)`, user, tc.tracker, tc.target, event.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.Enqueue(ctx, event); err != nil {
				t.Fatal(err)
			}
			switch tc.status {
			case "simulated":
				if err := repo.MarkSimulated(ctx, event.ID); err != nil {
					t.Fatal(err)
				}
			case "completed":
				if err := repo.MarkCompleted(ctx, event.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.PruneByStatus(ctx, user, "completed", time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			wantAnime, wantSeries := 0, 1
			if tc.wantAnime {
				wantAnime, wantSeries = 1, 0
			}
			for category, want := range map[string]int{"series": wantSeries, "anime": wantAnime} {
				items, count, err := db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: "owner", CatalogCategories: true, MediaType: category})
				if err != nil || count != want || len(items) != want {
					t.Fatalf("filter %s: %v, count %d, err %v", category, items, count, err)
				}
				if want == 1 && (items[0].ID != row.ID || items[0].Progress != 3) {
					t.Fatalf("unexpected library entry %+v", items[0])
				}
			}
			stats, err := db.GetLibraryStats(ctx, "owner")
			if err != nil || stats.TotalAnime != wantAnime || stats.TotalShows != wantSeries {
				t.Fatalf("stats %+v, err %v", stats, err)
			}
		})
	}
}
