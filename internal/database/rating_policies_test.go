package database_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func TestRatingGroupRevisionTracksChoicesNotRenames(t *testing.T) {
	db, user, id, parts := policyFixture(t, model.RatingPolicy{ValueSource: "joint"})
	ctx := context.Background()
	g, err := db.RatingGroup(ctx, user, id)
	if err != nil {
		t.Fatal(err)
	}
	original := g.Revision
	g.Title = "Renamed without changing the chosen rating"
	if _, err := db.SaveRatingGroup(ctx, user, *g); err != nil {
		t.Fatal(err)
	}
	g, err = db.RatingGroup(ctx, user, id)
	if err != nil {
		t.Fatal(err)
	}
	if g.Revision != original {
		t.Fatal("renaming invalidated the rating decision")
	}
	zero := 0.0
	g.ManualScore = &zero
	if _, err := db.SaveRatingGroup(ctx, user, *g); err != nil {
		t.Fatal(err)
	}
	g, err = db.RatingGroup(ctx, user, id)
	if err != nil {
		t.Fatal(err)
	}
	if g.Revision != original+1 {
		t.Fatal("explicit clear was confused with an unspecified group rating")
	}
	item := policyTask(t, db, user, parts[0], "before-move", "group-rating:before-move", 9)
	remote := 5.0
	if _, err := db.PlanRating(ctx, item, 9, &remote); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveRatingGroup(ctx, user, model.RatingGroup{Tracker: "trakt", MediaType: "show", TargetID: "trakt:99", Title: "Separate native entry", Members: []model.RatingGroupMember{{LibraryID: parts[0].ID, Weight: 1}}}); err != nil {
		t.Fatal(err)
	}
	managed, current, err := db.IsRatingPolicyEventCurrent(ctx, item.ID)
	if err != nil || !managed || current {
		t.Fatalf("old group decision survived member move: %v %v %v", managed, current, err)
	}
}

func TestGroupedRatingUndoRequiresFreshExplicitChoice(t *testing.T) {
	db, user, _, parts := policyFixture(t, model.RatingPolicy{ValueSource: "latest"})
	ctx := context.Background()
	remote := 5.0
	item := policyTask(t, db, user, parts[1], "rated-part", "library-rating:rated-part", 7)
	decision, err := db.PlanRating(ctx, item, 7, &remote)
	if err != nil || decision.Skip || decision.Review {
		t.Fatalf("initial decision %+v %v", decision, err)
	}
	if err := db.MarkEventUndone(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	copy := policyTask(t, db, user, parts[1], "scan-after-undo", "dango-fullscan:after-undo", 7)
	decision, err = db.PlanRating(ctx, copy, 7, &remote)
	if err != nil || !decision.Skip {
		t.Fatalf("scan replayed undone decision %+v %v", decision, err)
	}
	if _, err := db.RecordExplicitRatingEdit(ctx, user, parts[1].ID, "new-manual-choice", 7); err != nil {
		t.Fatal(err)
	}
	fresh := policyTask(t, db, user, parts[1], "fresh-after-undo", "library-rating:fresh-after-undo", 7)
	decision, err = db.PlanRating(ctx, fresh, 7, &remote)
	if err != nil || decision.Skip || decision.Review {
		t.Fatalf("new explicit decision suppressed %+v %v", decision, err)
	}
}

func TestExplicitLedgerProtectsBeforeNativePolicyResolution(t *testing.T) {
	db, user, _, parts := policyFixture(t, model.RatingPolicy{ValueSource: "latest"})
	ctx := context.Background()
	key := "library-rating:unresolved-manual"
	if _, err := db.RecordExplicitRatingEdit(ctx, user, parts[1].ID, key, 7); err != nil {
		t.Fatal(err)
	}
	item := policyTask(t, db, user, parts[1], "unresolved-manual", key, 7)
	policyTask(t, db, user, parts[1], "late-passive-copy", "dango-fullscan:late-passive-copy", 6)
	if current, err := db.IsRatingChangeCurrent(ctx, item.ID); err != nil || !current {
		t.Fatalf("passive sidecar overrode unresolved explicit edit: %v %v", current, err)
	}
	if _, err := db.RecordExplicitRatingEdit(ctx, user, parts[1].ID, "resubmit-identical-score", 7); err != nil {
		t.Fatal(err)
	}
	if current, err := db.IsRatingChangeCurrent(ctx, item.ID); err != nil || current {
		t.Fatalf("older explicit task survived a new same-score choice: %v %v", current, err)
	}
}

func TestGroupedRatingNormalizesBeforeOverwriteConfirmation(t *testing.T) {
	db, user, _, parts := policyFixture(t, model.RatingPolicy{ValueSource: "latest", Overwrite: "ask"})
	ctx := context.Background()
	score := 7.5
	remote := 8.0
	if _, err := db.RecordExplicitRatingEdit(ctx, user, parts[1].ID, "rounded-edit", score); err != nil {
		t.Fatal(err)
	}
	item := policyTask(t, db, user, parts[1], "rounded-rating", "library-rating:rounded-rating", score)
	decision, err := db.PlanRating(ctx, item, score, &remote, func(float64) float64 { return 8 })
	if err != nil || decision.Review || decision.Skip || decision.Score != 8 {
		t.Fatalf("equivalent native score asked for overwrite %+v %v", decision, err)
	}
}

func TestExplicitRatingMigrationIsScopedAndRunsOnlyOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	user := "upgrade-user"
	if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, Enabled: true, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	id := 123
	score := 8.0
	entry := &model.LibraryEntry{UserID: user, MediaType: "anime", Title: "Anime", MALID: &id, Score: &score}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, key, kind string }{{"manual-a", "library-rating:a", "rate_anime"}, {"manual-b", "library-rating:b", "rate_anime"}, {"scan", "dango-fullscan:copy", "rate_anime"}, {"wrong-family", "library-rating:wrong", "rate_manga"}} {
		item := &model.OutboxItem{ID: tc.id, UserID: user, Tracker: "trakt", MediaType: tc.kind, MediaItemID: "mal:123", IdempotencyKey: tc.key}
		if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveRatingChange(ctx, item.ID, score, false); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveLibraryRatingEdit(ctx, item.ID, tc.id, entry.ID, &score); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SQLDB().ExecContext(ctx, "DELETE FROM system_settings WHERE key='rating_explicit_edits_v1'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for start := 0; start < 2; start++ {
		db, err = database.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		var last string
		if err := db.SQLDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM rating_explicit_edits").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if err := db.SQLDB().QueryRowContext(ctx, "SELECT edit_key FROM rating_explicit_edits ORDER BY seq DESC LIMIT 1").Scan(&last); err != nil {
			t.Fatal(err)
		}
		if count != 2 || last != "manual-b" {
			t.Fatalf("start %d count=%d last=%s", start, count, last)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func policyFixture(t *testing.T, policy model.RatingPolicy) (*database.DB, string, string, []*model.LibraryEntry) {
	t.Helper()
	db := newTestDB(t)
	ctx := context.Background()
	user := "rating-policy-user"
	if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, Role: "admin", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	parent := "100"
	parts := []*model.LibraryEntry{}
	for i, score := range []float64{9, 7} {
		mal := 100 + i
		part := &model.LibraryEntry{UserID: user, MediaType: "anime", Title: fmt.Sprintf("Part %d", i+1), TVDBID: &parent, MALID: &mal, Score: &score}
		if err := db.UpsertLibraryEntry(ctx, part); err != nil {
			t.Fatal(err)
		}
		if _, err := db.RecordExplicitRatingEdit(ctx, user, part.ID, fmt.Sprintf("edit-%d", i), score); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, part)
	}
	id, err := db.SaveRatingGroup(ctx, user, model.RatingGroup{Tracker: "trakt", MediaType: "show", TargetID: "trakt:40", Title: "Whole anime", Members: []model.RatingGroupMember{{LibraryID: parts[0].ID, Weight: 3}, {LibraryID: parts[1].ID, Weight: 1}}, Override: policy})
	if err != nil {
		t.Fatal(err)
	}
	return db, user, id, parts
}
func policyTask(t *testing.T, db *database.DB, user string, part *model.LibraryEntry, id, key string, score float64) *model.OutboxItem {
	t.Helper()
	ctx := context.Background()
	item := &model.OutboxItem{ID: id, UserID: user, Tracker: "trakt", MediaType: "rate_anime", MediaItemID: fmt.Sprintf("mal:%d", *part.MALID), TargetMediaID: "trakt:40", SeriesTitle: part.Title, IdempotencyKey: key}
	if err := db.SaveRatingChange(ctx, id, score, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryRatingEdit(ctx, id, key, part.ID, part.Score); err != nil {
		t.Fatal(err)
	}
	if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func TestGroupedRatingLatestIsExplicitEditNotScanOrder(t *testing.T) {
	db, user, group, parts := policyFixture(t, model.RatingPolicy{ValueSource: "latest"})
	ctx := context.Background()
	remote := 5.0
	old := policyTask(t, db, user, parts[0], "old-part", "dango-fullscan:newest-row", 9)
	decision, err := db.PlanRating(ctx, old, 9, &remote)
	if err != nil || !decision.Skip {
		t.Fatalf("scan of older part won: %+v %v", decision, err)
	}
	newer := policyTask(t, db, user, parts[1], "latest-part", "dango-fullscan:earlier-row", 7)
	decision, err = db.PlanRating(ctx, newer, 7, &remote)
	if err != nil || decision.Skip || decision.Review || decision.Score != 7 {
		t.Fatalf("latest explicit score lost: %+v %v", decision, err)
	}
	policyTask(t, db, user, parts[1], "stale-scan-copy", "dango-fullscan:stale-score", 6)
	if current, err := db.IsRatingChangeCurrent(ctx, newer.ID); err != nil || !current {
		t.Fatalf("later passive scan sidecar superseded an explicit rating: current=%v %v", current, err)
	}
	// Metadata/progress refresh and another scan are not explicit rating edits.
	refresh := *parts[0]
	refresh.Progress = 50
	refresh.Score = nil
	if err := db.UpsertLibraryEntry(ctx, &refresh); err != nil {
		t.Fatal(err)
	}
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM rating_explicit_edits`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	var edits int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM rating_explicit_edits`).Scan(&edits); err != nil || edits != 2 {
		t.Fatalf("scan created intent: %d %v", edits, err)
	}
	copy := policyTask(t, db, user, parts[0], "late-copy", "dango-playback-rating:late", 9)
	decision, err = db.PlanRating(ctx, copy, 9, &remote)
	if err != nil || !decision.Skip {
		t.Fatalf("playback copy won: %+v %v", decision, err)
	}
	if _, err := db.RecordExplicitRatingEdit(ctx, user, parts[0].ID, "edit-again-same-score", 9); err != nil {
		t.Fatal(err)
	}
	fresh := policyTask(t, db, user, parts[0], "explicit-again", "library-rating:explicit-again", 9)
	decision, err = db.PlanRating(ctx, fresh, 9, &remote)
	if err != nil || decision.Skip || decision.Score != 9 {
		t.Fatalf("explicit resubmission did not become latest: %+v %v", decision, err)
	}
	g, err := db.RatingGroup(ctx, user, group)
	if err != nil || g.Members[0].LibraryID == g.Members[1].LibraryID {
		t.Fatalf("part identity collapsed: %+v %v", g, err)
	}
}

func TestGroupedRatingPolicyValueSources(t *testing.T) {
	for _, tc := range []struct {
		mode         string
		weighted     bool
		want         float64
		review, skip bool
	}{{"latest", false, 7, false, false}, {"joint", false, 8.5, false, false}, {"selected", false, 9, false, false}, {"average", false, 8, false, false}, {"average", true, 8.5, false, false}, {"ask", false, 7, true, false}, {"none", false, 7, false, true}} {
		t.Run(fmt.Sprintf("%s-%v", tc.mode, tc.weighted), func(t *testing.T) {
			db, user, group, parts := policyFixture(t, model.RatingPolicy{ValueSource: tc.mode, Weighted: &tc.weighted})
			ctx := context.Background()
			g, err := db.RatingGroup(ctx, user, group)
			if err != nil {
				t.Fatal(err)
			}
			score := 8.5
			g.ManualScore = &score
			g.SelectedLibraryID = parts[0].ID
			if _, err := db.SaveRatingGroup(ctx, user, *g); err != nil {
				t.Fatal(err)
			}
			item := policyTask(t, db, user, parts[1], "source-choice", "library-rating:source-choice", 7)
			remote := 3.0
			decision, err := db.PlanRating(ctx, item, 7, &remote)
			if err != nil || decision.Review != tc.review || decision.Skip != tc.skip || !tc.skip && decision.Score != tc.want {
				t.Fatalf("got %+v err=%v want %+v", decision, err, tc)
			}
		})
	}
}

func TestGroupedRatingConfirmationRechecksRemoteAndSurvivesRetry(t *testing.T) {
	db, user, _, parts := policyFixture(t, model.RatingPolicy{ValueSource: "latest", Overwrite: "ask"})
	ctx := context.Background()
	remote := 10.0
	item := policyTask(t, db, user, parts[1], "needs-confirm", "library-rating:needs-confirm", 7)
	decision, err := db.PlanRating(ctx, item, 7, &remote)
	if err != nil || !decision.Review {
		t.Fatalf("missing confirmation: %+v %v", decision, err)
	}
	if err := outbox.NewRepository(db.SQLDB()).MarkForReview(ctx, item.ID, fmt.Errorf("confirmation")); err != nil {
		t.Fatal(err)
	}
	if err := db.ResolveRatingConflict(ctx, user, item.ID, 7, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		decision, err = db.PlanRating(ctx, item, 7, &remote)
		if err != nil || decision.Review || decision.Skip || decision.Score != 7 {
			t.Fatalf("approval lost on retry %d: %+v %v", i, decision, err)
		}
	}
	remote = 9
	decision, err = db.PlanRating(ctx, item, 7, &remote)
	if err != nil || !decision.Review {
		t.Fatalf("changed remote was overwritten without confirmation: %+v %v", decision, err)
	}
}

func TestGroupedRatingPreferencesInheritanceAndImportDoesNotCreateIntent(t *testing.T) {
	db, user, group, parts := policyFixture(t, model.RatingPolicy{})
	ctx := context.Background()
	if err := db.SaveRatingPolicySetting(ctx, user, model.RatingPolicySetting{Scope: "global", Policy: model.RatingPolicy{ValueSource: "average", Overwrite: "preserve", Import: "all"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingPolicySetting(ctx, user, model.RatingPolicySetting{Scope: "tracker", Key: "trakt", Policy: model.RatingPolicy{Overwrite: "unrated"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingPolicySetting(ctx, user, model.RatingPolicySetting{Scope: "group", Key: group, Policy: model.RatingPolicy{Overwrite: "always"}}); err != nil {
		t.Fatal(err)
	}
	p, err := db.EffectiveRatingPolicy(ctx, user, "trakt", group)
	if err != nil || p.ValueSource != "average" || p.Import != "all" || p.Overwrite != "always" {
		t.Fatalf("inheritance=%+v %v", p, err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE rating_groups SET remote_score=6 WHERE id=?`, group); err != nil {
		t.Fatal(err)
	}
	if err := db.ImportRatingGroup(ctx, user, group); err != nil {
		t.Fatal(err)
	}
	for _, part := range parts {
		entry, err := db.GetLibraryEntryByID(ctx, user, part.ID)
		if err != nil || entry.Score == nil || *entry.Score != 6 {
			t.Fatalf("import %+v %v", entry, err)
		}
	}
	var edits int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM rating_explicit_edits`).Scan(&edits); err != nil || edits != 2 {
		t.Fatalf("import changed explicit order: %d %v", edits, err)
	}
}

func TestAnimePartsWithSharedShowKeepIndependentRatingsAndCovers(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	user := "parts-owner"
	if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, Role: "admin", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	parent := "431162"
	year := 2023
	firstID, secondID := 101, 102
	score := 10.0
	a := &model.LibraryEntry{UserID: user, MediaType: "anime", Title: "Shared parent title", Year: &year, TVDBID: &parent, MALID: &firstID, Score: &score, PosterURL: "first.jpg"}
	b := &model.LibraryEntry{UserID: user, MediaType: "anime", Title: "Shared parent title", OriginalTitle: "Three specials", Year: &year, TVDBID: &parent, MALID: &secondID, PosterURL: "specials.jpg"}
	if err := db.UpsertLibraryEntry(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertLibraryEntry(ctx, b); err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID {
		t.Fatal("specials reused parent row")
	}
	first, err := db.GetLibraryEntryByID(ctx, user, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.GetLibraryEntryByID(ctx, user, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Score == nil || *first.Score != 10 || first.PosterURL != "first.jpg" || second.Score != nil || second.PosterURL != "specials.jpg" {
		t.Fatalf("parts inherited metadata: first=%+v second=%+v", first, second)
	}
}
