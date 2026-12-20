package outbox_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
)

func setupTestDB(t *testing.T) (*database.DB, *sql.DB, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "outbox_test.db")

	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Insert parent user for foreign keys
	user := &model.User{
		ID:          "usr-test-outbox",
		Username:    "outboxuser",
		DisplayName: "Outbox User",
		Role:        "member",
		Enabled:     true,
	}
	if err := db.CreateUser(context.Background(), user); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	// Open raw sql.DB handle for repo
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open raw sql: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	return db, rawDB, user.ID
}

func TestAnimeMovieAndSeriesProgressDoNotSuppressEachOther(t *testing.T) {
	ctx := context.Background()
	db, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	movie := &model.OutboxItem{ID: "film", IdempotencyKey: "film", UserID: userID, Tracker: "anilist", MediaType: "anime", VideoFormat: "movie", MediaItemID: "tmdb:123", TargetMediaID: "anilist:456", SeriesTitle: "Fixture", SeasonNumber: 1, EpisodeNumber: 1}
	queued, err := repo.EnqueueWithResult(ctx, movie)
	if err != nil || !queued {
		t.Fatalf("movie queued=%v err=%v", queued, err)
	}
	if err := repo.MarkCompleted(ctx, movie.ID); err != nil {
		t.Fatal(err)
	}
	series := &model.OutboxItem{ID: "series", IdempotencyKey: "series", UserID: userID, Tracker: "anilist", MediaType: "anime", VideoFormat: "series", MediaItemID: "tvdb:123", TargetMediaID: "anilist:456", SeriesTitle: "Fixture", SeasonNumber: 1, EpisodeNumber: 1}
	queued, err = repo.EnqueueWithResult(ctx, series)
	if err != nil || !queued {
		t.Fatalf("series suppressed by film: queued=%v err=%v", queued, err)
	}
	loaded, err := repo.FetchPending(ctx, 10)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("pending=%+v err=%v", loaded, err)
	}
	if covered, err := repo.HasHigherProgress(ctx, &loaded[0]); err != nil || covered {
		t.Fatalf("worker suppressed series by film: %v %v", covered, err)
	}
	if format, err := db.GetVideoFormat(ctx, series.ID); err != nil || format != "series" {
		t.Fatalf("persisted format=%q err=%v", format, err)
	}
}

func TestExplicitVideoOccurrenceDoesNotReuseLegacyReceipt(t *testing.T) {
	ctx := context.Background()
	db, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	legacyKey := outbox.GenerateIdempotencyKey(userID, "anime", "Fixture", 1, 1)
	legacy := &model.OutboxItem{ID: "legacy", IdempotencyKey: legacyKey, UserID: userID, Tracker: "anilist", MediaType: "anime", MediaItemID: "mal:123", SeriesTitle: "Fixture", SeasonNumber: 1, EpisodeNumber: 1}
	if err := repo.Enqueue(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkCompleted(ctx, legacy.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	next := &model.OutboxItem{ID: "new-play", IdempotencyKey: model.DirectVideoOccurrencePrefix + "fixture", UserID: userID, Tracker: "anilist", MediaType: "anime", VideoFormat: "series", OccurrenceWorkID: "mal:123", OccurrenceReceivedAt: now, MediaItemID: "mal:123", SeriesTitle: "Fixture", SeasonNumber: 1, EpisodeNumber: 1}
	if err := db.SavePlaybackObservation(ctx, next.ID, &model.PlaybackObservation{SourceKey: next.IdempotencyKey, WatchedAt: &now}); err != nil {
		t.Fatal(err)
	}
	queued, err := repo.EnqueueWithResult(ctx, next)
	if err != nil || !queued || next.IdempotencyKey == legacyKey {
		t.Fatalf("new playback was suppressed: queued=%v key=%q err=%v", queued, next.IdempotencyKey, err)
	}
}

func TestVideoOccurrenceUsesFirstCommittedReceiptAcrossDestinations(t *testing.T) {
	ctx := context.Background()
	db, raw, userID := setupTestDB(t)
	repo := outbox.NewRepository(raw)
	firstAt := time.Date(2026, 12, 6, 18, 30, 0, 0, time.UTC)
	laterAt := firstAt.Add(time.Second)
	for i, tracker := range []string{"anilist", "myanimelist"} {
		when := firstAt
		if i == 1 {
			when = laterAt
		}
		item := &model.OutboxItem{ID: tracker, IdempotencyKey: model.DirectVideoOccurrencePrefix + "shared", UserID: userID, Tracker: tracker, MediaType: "anime", VideoFormat: "series", OccurrenceWorkID: "mal:123", OccurrenceReceivedAt: when, MediaItemID: "mal:123", SeriesTitle: "Fixture", SeasonNumber: 1, EpisodeNumber: 1}
		if err := db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: item.IdempotencyKey, WatchedAt: &when}); err != nil {
			t.Fatal(err)
		}
		if queued, err := repo.EnqueueWithResult(ctx, item); err != nil || !queued {
			t.Fatalf("%s queued=%v err=%v", tracker, queued, err)
		}
		obs, err := db.GetPlaybackObservation(ctx, item.ID)
		if err != nil || obs == nil || obs.WatchedAt == nil || !obs.WatchedAt.Equal(firstAt) {
			t.Fatalf("%s receipt=%+v err=%v", tracker, obs, err)
		}
	}
}

func TestFetchReadyClaimsAgedReadingItem(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	item := &model.OutboxItem{
		IdempotencyKey: "aged-reading", UserID: userID, Tracker: "myanimelist",
		MediaType: "manga", MediaItemID: "anilist:217992", TargetMediaID: "unmapped",
		SeriesTitle: "Haciendome rico con la caza automatica", SeasonNumber: 1, EpisodeNumber: 27,
	}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `UPDATE sync_outbox SET updated_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Hour), item.ID); err != nil {
		t.Fatal(err)
	}
	ready, err := repo.FetchReady(ctx, 20, 3*time.Second)
	if err != nil || len(ready) != 1 {
		t.Fatalf("aged manga task not ready: items=%+v err=%v", ready, err)
	}
	claimed, err := repo.MarkProcessing(ctx, &ready[0])
	if err != nil || !claimed {
		t.Fatalf("aged manga task could not be claimed: claimed=%t err=%v", claimed, err)
	}
}

func TestMarkProcessingClaimsLegacySQLiteTimestamp(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	item := &model.OutboxItem{
		IdempotencyKey: "legacy-sqlite-time", UserID: userID, Tracker: "anilist",
		MediaType: "anime", MediaItemID: "tvdb:475306", TargetMediaID: "anilist:209219",
		SeriesTitle: "Tensei Goblin", SeasonNumber: 1, EpisodeNumber: 7,
	}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `UPDATE sync_outbox SET updated_at = CURRENT_TIMESTAMP WHERE id = ?`, item.ID); err != nil {
		t.Fatal(err)
	}
	ready, err := repo.FetchReady(ctx, 20, 0)
	if err != nil || len(ready) != 1 {
		t.Fatalf("legacy task ready=%d err=%v, want 1", len(ready), err)
	}
	claimed, err := repo.MarkProcessing(ctx, &ready[0])
	if err != nil || !claimed {
		t.Fatalf("legacy task not claimed: claimed=%t err=%v", claimed, err)
	}
}

func TestOutbox_IdempotencyAndCoalescing(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)

	idempotencyKey := outbox.GenerateIdempotencyKey(userID, "anime", "154587", 1, 10)

	item1 := &model.OutboxItem{
		IdempotencyKey: idempotencyKey,
		UserID:         userID,
		Tracker:        "anilist",
		MediaType:      "anime",
		MediaItemID:    "154587",
		SeriesTitle:    "Sousou no Frieren",
		SeasonNumber:   1,
		EpisodeNumber:  10,
	}

	// 1. Initial enqueue
	if err := repo.Enqueue(ctx, item1); err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}

	// 2. Fetch pending
	items, err := repo.FetchPending(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 item, got %d (err: %v)", len(items), err)
	}
	if items[0].EpisodeNumber != 10 {
		t.Errorf("expected episode 10, got %d", items[0].EpisodeNumber)
	}

	// 3. Coalescing: new playback event arrives for episode 11 before episode 10 was dispatched
	item2 := &model.OutboxItem{
		IdempotencyKey: idempotencyKey,
		UserID:         userID,
		Tracker:        "anilist",
		MediaType:      "anime",
		MediaItemID:    "154587",
		SeriesTitle:    "Sousou no Frieren",
		SeasonNumber:   1,
		EpisodeNumber:  11,
	}
	if err := repo.Enqueue(ctx, item2); err != nil {
		t.Fatalf("failed to coalesce enqueue: %v", err)
	}

	// Should still be only 1 item, but updated to episode 11
	itemsAfter, err := repo.FetchPending(ctx, 10)
	if err != nil || len(itemsAfter) != 1 {
		t.Fatalf("expected 1 coalesced item, got %d", len(itemsAfter))
	}
	if itemsAfter[0].EpisodeNumber != 11 {
		t.Errorf("expected coalesced episode 11, got %d", itemsAfter[0].EpisodeNumber)
	}
}

func TestDeadPlaybackIsNotRequeuedByAnotherPoll(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	key := outbox.GenerateIdempotencyKey(userID, "anime", "jellyfin:episode-6", 1, 6)
	item := &model.OutboxItem{
		IdempotencyKey: key, UserID: userID, Tracker: "myanimelist",
		MediaType: "anime", MediaItemID: "jellyfin:episode-6",
		SeriesTitle: "Space Mercenary", SeasonNumber: 1, EpisodeNumber: 6,
	}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkDead(ctx, item.ID, errors.New("catalog search rejected")); err != nil {
		t.Fatal(err)
	}
	duplicate := *item
	duplicate.ID = ""
	if err := repo.Enqueue(ctx, &duplicate); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE idempotency_key = ? AND tracker = ?`, key, item.Tracker).Scan(&count); err != nil || count != 1 {
		t.Fatalf("repeated poll created %d tasks: %v", count, err)
	}
	// Another source ID is not proof of a duplicate occurrence. Retrying one
	// event leaves only it active and retains the other failed event for review.
	other := *item
	other.ID = ""
	other.IdempotencyKey = outbox.GenerateIdempotencyKey(userID, "anime", "plex:episode-6", 1, 6)
	other.MediaItemID = "plex:episode-6"
	if err := repo.Enqueue(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkDead(ctx, other.ID, errors.New("catalog search rejected")); err != nil {
		t.Fatal(err)
	}
	if err := repo.RetryDLQ(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	var pending, duplicates int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND tracker = ? AND status = 'pending'`, userID, item.Tracker).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE id = ? AND status = 'dead'`, other.ID).Scan(&duplicates); err != nil || pending != 1 || duplicates != 1 {
		t.Fatalf("retry left pending=%d retained failures=%d: %v", pending, duplicates, err)
	}
}

func TestAnimeProgressDeduplicatesAcrossMediaServersByTarget(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	first := &model.OutboxItem{
		IdempotencyKey: outbox.GenerateIdempotencyKey(userID, "anime", "plex-episode", 1, 6),
		UserID:         userID, Tracker: "myanimelist", MediaType: "anime",
		MediaItemID: "tvdb:459942", TargetMediaID: "mal:60948",
		SeriesTitle: "Space Mercenary", SeasonNumber: 1, EpisodeNumber: 6,
	}
	if err := repo.Enqueue(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkCompleted(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	duplicate := *first
	duplicate.ID = ""
	duplicate.IdempotencyKey = outbox.GenerateIdempotencyKey(userID, "anime", "jellyfin-episode", 1, 6)
	duplicate.MediaItemID = "tvdb:12018302"
	if err := repo.Enqueue(ctx, &duplicate); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND tracker = 'myanimelist'`, userID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("same target created %d tracker writes: %v", count, err)
	}
	duplicate.ID = ""
	duplicate.EpisodeNumber = 7
	duplicate.IdempotencyKey = outbox.GenerateIdempotencyKey(userID, "anime", "jellyfin-episode", 1, 7)
	if err := repo.Enqueue(ctx, &duplicate); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ? AND tracker = 'myanimelist'`, userID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("next episode left %d tracker writes: %v", count, err)
	}
}

func TestOutbox_ReadingBurstKeepsHighestAndWaitsForQuiet(t *testing.T) {
	ctx := context.Background()
	db, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	for _, chapter := range []int{32, 34, 33} {
		item := &model.OutboxItem{IdempotencyKey: fmt.Sprintf("chapter-%d", chapter), UserID: userID,
			Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:193207",
			SeriesTitle: "Same work", SeasonNumber: 1, EpisodeNumber: chapter}
		if err := repo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := repo.FetchPending(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].EpisodeNumber != 34 {
		t.Fatalf("pending burst: %+v, %v", pending, err)
	}
	ready, err := repo.FetchReady(ctx, 10, 3*time.Second)
	if err != nil || len(ready) != 0 {
		t.Fatalf("burst dispatched before quiet period: %+v, %v", ready, err)
	}
	if _, err := rawDB.Exec(`UPDATE sync_outbox SET updated_at = ? WHERE id = ?`, time.Now().UTC().Add(-4*time.Second), pending[0].ID); err != nil {
		t.Fatal(err)
	}
	ready, err = repo.FetchReady(ctx, 10, 3*time.Second)
	if err != nil || len(ready) != 1 || ready[0].EpisodeNumber != 34 {
		t.Fatalf("highest chapter not ready: %+v, %v", ready, err)
	}
	if err := repo.MarkCompleted(ctx, ready[0].ID); err != nil {
		t.Fatal(err)
	}
	older := &model.OutboxItem{IdempotencyKey: "chapter-23", UserID: userID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:193207", SeriesTitle: "Same work", SeasonNumber: 1, EpisodeNumber: 23}
	if err := repo.Enqueue(ctx, older); err != nil {
		t.Fatal(err)
	}
	higher, err := repo.HasHigherProgress(ctx, older)
	if err != nil || !higher {
		t.Fatalf("older chapter would regress tracker: %v, %v", higher, err)
	}
	repeated := &model.OutboxItem{IdempotencyKey: "chapter-34-again", UserID: userID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:193207", SeriesTitle: "Same work", SeasonNumber: 1, EpisodeNumber: 34}
	if err := repo.Enqueue(ctx, repeated); err != nil {
		t.Fatal(err)
	}
	covered, err := repo.HasHigherProgress(ctx, repeated)
	if err != nil || !covered {
		t.Fatalf("completed chapter should cover a duplicate: %v, %v", covered, err)
	}
	if err := repo.MarkSuperseded(ctx, older.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkSuperseded(ctx, repeated.ID); err != nil {
		t.Fatal(err)
	}
	events, err := db.GetOutboxEvents(ctx, userID, 10, 0)
	if err != nil || len(events) != 1 || events[0].EpisodeNumber != 34 {
		t.Fatalf("superseded chapter leaked into timeline: %+v, %v", events, err)
	}
}

func TestOutbox_AnimeBurstSeparatesDestinations(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	for _, tc := range []struct {
		target  string
		episode int
	}{{"anilist:100", 4}, {"anilist:100", 5}, {"anilist:200", 6}} {
		item := &model.OutboxItem{IdempotencyKey: fmt.Sprintf("%s-%d", tc.target, tc.episode), UserID: userID,
			Tracker: "anilist", MediaType: "anime", MediaItemID: "tvdb:10", TargetMediaID: tc.target,
			SeriesTitle: "Series", SeasonNumber: 1, EpisodeNumber: tc.episode}
		if err := repo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	items, err := repo.FetchPending(ctx, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("destinations merged incorrectly: %+v, %v", items, err)
	}
}

func TestOutbox_WorkerDoesNotClaimStaleChapter(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	first := &model.OutboxItem{IdempotencyKey: "chapter-32", UserID: userID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:10", EpisodeNumber: 32}
	if err := repo.Enqueue(ctx, first); err != nil {
		t.Fatal(err)
	}
	before, err := repo.FetchPending(ctx, 1)
	if err != nil || len(before) != 1 {
		t.Fatalf("fetch first chapter: %+v, %v", before, err)
	}
	next := &model.OutboxItem{IdempotencyKey: "chapter-34", UserID: userID, Tracker: "anilist", MediaType: "manga", MediaItemID: "anilist:10", EpisodeNumber: 34}
	if err := repo.Enqueue(ctx, next); err != nil {
		t.Fatal(err)
	}
	claimed, err := repo.MarkProcessing(ctx, &before[0])
	if err != nil || claimed {
		t.Fatalf("claimed stale chapter: %v, %v", claimed, err)
	}
	after, err := repo.FetchPending(ctx, 1)
	if err != nil || len(after) != 1 || after[0].EpisodeNumber != 34 {
		t.Fatalf("new chapter was lost: %+v, %v", after, err)
	}
	claimed, err = repo.MarkProcessing(ctx, &after[0])
	if err != nil || !claimed {
		t.Fatalf("could not claim latest chapter: %v, %v", claimed, err)
	}
}

func TestOutbox_RetryAndDLQ(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)

	item := &model.OutboxItem{
		IdempotencyKey: "key-dlq-test",
		UserID:         userID,
		Tracker:        "myanimelist",
		MediaType:      "anime",
		MediaItemID:    "51535",
		SeriesTitle:    "Attack on Titan",
		SeasonNumber:   4,
		EpisodeNumber:  28,
		MaxRetries:     2, // Low max retries to test transition to DLQ
	}

	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}

	items, _ := repo.FetchPending(ctx, 1)
	taskID := items[0].ID

	// First failure (retry 1 < max 2 -> stays pending with backoff)
	backoff := 100 * time.Millisecond
	if err := repo.MarkFailed(ctx, taskID, errors.New("rate limited 429"), backoff); err != nil {
		t.Fatalf("failed to mark failed: %v", err)
	}

	dlqItems, _ := repo.GetDLQ(ctx, userID)
	if len(dlqItems) != 0 {
		t.Errorf("task should not be in DLQ after first failure")
	}

	// Wait for backoff to elapse
	time.Sleep(120 * time.Millisecond)

	// Second failure (retry 2 >= max 2 -> moves to 'dead' DLQ)
	if err := repo.MarkFailed(ctx, taskID, errors.New("rate limited 429 again"), backoff); err != nil {
		t.Fatalf("failed to mark failed 2nd time: %v", err)
	}

	dlqItems, err := repo.GetDLQ(ctx, userID)
	if err != nil || len(dlqItems) != 1 {
		t.Fatalf("expected 1 item in DLQ, got %d (err: %v)", len(dlqItems), err)
	}
	if dlqItems[0].Status != "dead" || dlqItems[0].RetryCount != 2 {
		t.Errorf("unexpected DLQ item: %+v", dlqItems[0])
	}

	// Test Resurrect / Retry DLQ
	if err := repo.RetryDLQ(ctx, taskID); err != nil {
		t.Fatalf("failed to retry DLQ: %v", err)
	}

	// Should be back in pending and gone from DLQ
	dlqAfter, _ := repo.GetDLQ(ctx, userID)
	if len(dlqAfter) != 0 {
		t.Errorf("DLQ should be empty after retry")
	}

	pendingAfter, _ := repo.FetchPending(ctx, 1)
	if len(pendingAfter) != 1 || pendingAfter[0].Status != "pending" {
		t.Errorf("expected item to be pending again, got %+v", pendingAfter)
	}
}

func TestOutbox_PruneByStatus(t *testing.T) {
	ctx := context.Background()
	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	now := time.Now().UTC()
	items := []struct {
		id     string
		status string
	}{
		{"completed-old", "completed"},
		{"dead-old", "dead"},
		{"pending-old", "pending"},
	}
	for _, item := range items {
		if err := repo.Enqueue(ctx, &model.OutboxItem{ID: item.id, IdempotencyKey: item.id, UserID: userID, Tracker: "simkl", MediaType: "anime", MediaItemID: "1", Status: item.status}); err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, `UPDATE sync_outbox SET updated_at = ? WHERE id = ?`, now.Add(-48*time.Hour), item.id); err != nil {
			t.Fatal(err)
		}
	}
	pruned, err := repo.PruneByStatus(ctx, userID, "completed", now.Add(-time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("completed prune = %d, err=%v; want 1", pruned, err)
	}
	pruned, err = repo.PruneByStatus(ctx, userID, "dead", now.Add(-time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("dead prune = %d, err=%v; want 1", pruned, err)
	}
	if _, err := repo.PruneByStatus(ctx, userID, "pending", now); err == nil {
		t.Fatal("expected pruning a non-terminal status to fail")
	}
	var remaining int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE user_id = ?`, userID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining outbox rows = %d; want the pending row preserved", remaining)
	}
}

type mockDispatcher struct {
	mu         sync.Mutex
	dispatched []string
	shouldFail bool
}

func (m *mockDispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shouldFail {
		return errors.New("dispatch error")
	}
	m.dispatched = append(m.dispatched, item.ID)
	return nil
}

func TestOutbox_EngineWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, rawDB, userID := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	disp := &mockDispatcher{}

	engine := outbox.NewEngine(repo, disp)
	engine.Start(ctx)
	defer engine.Stop()

	// Enqueue 2 items
	_ = repo.Enqueue(ctx, &model.OutboxItem{
		IdempotencyKey: "item-1",
		UserID:         userID,
		Tracker:        "anilist",
		MediaType:      "anime",
		MediaItemID:    "1",
		SeriesTitle:    "Test Anime 1",
		EpisodeNumber:  1,
	})
	_ = repo.Enqueue(ctx, &model.OutboxItem{
		IdempotencyKey: "item-2",
		UserID:         userID,
		Tracker:        "kitsu",
		MediaType:      "anime",
		MediaItemID:    "2",
		SeriesTitle:    "Test Anime 2",
		EpisodeNumber:  2,
	})

	// Wait for engine to process
	time.Sleep(2500 * time.Millisecond)

	disp.mu.Lock()
	count := len(disp.dispatched)
	disp.mu.Unlock()

	if count != 2 {
		t.Errorf("expected 2 items dispatched by engine, got %d", count)
	}
}

func TestOutbox_PauseResumeAndDryRun(t *testing.T) {
	_, rawDB, _ := setupTestDB(t)
	repo := outbox.NewRepository(rawDB)
	disp := &mockDispatcher{}

	engine := outbox.NewEngine(repo, disp)

	if engine.IsPaused() {
		t.Errorf("expected engine to not be paused initially")
	}
	engine.Pause()
	if !engine.IsPaused() {
		t.Errorf("expected engine to be paused")
	}
	engine.Resume()
	if engine.IsPaused() {
		t.Errorf("expected engine to be resumed")
	}

	if engine.IsDryRun() {
		t.Errorf("expected dry-run to be disabled initially")
	}
	engine.SetDryRun(true)
	if !engine.IsDryRun() {
		t.Errorf("expected dry-run to be enabled")
	}
	engine.SetDryRun(false)
	if engine.IsDryRun() {
		t.Errorf("expected dry-run to be disabled")
	}
}
