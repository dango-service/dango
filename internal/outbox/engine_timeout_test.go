package outbox

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

type timeoutThenSuccessDispatcher struct{}

func (timeoutThenSuccessDispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) error {
	if item.SeriesTitle == "blocked" {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func TestTimedOutDispatchDoesNotBlockNextTask(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "u", DisplayName: "User", Role: "member", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db.SQLDB())
	for _, title := range []string{"blocked", "next"} {
		if err := repo.Enqueue(ctx, &model.OutboxItem{
			IdempotencyKey: title, UserID: "u", Tracker: "myanimelist", MediaType: "manga",
			MediaItemID: "anilist:" + title, SeriesTitle: title, SeasonNumber: 1, EpisodeNumber: 27,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET updated_at = ?`, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(repo, timeoutThenSuccessDispatcher{})
	engine.dispatchTimeout = 20 * time.Millisecond
	engine.processBatch(ctx)

	var status string
	var attempts int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT status, retry_count FROM sync_outbox WHERE series_title = 'blocked'`).Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || attempts != 1 {
		t.Fatalf("blocked task: status=%s attempts=%d; want pending with one timeout", status, attempts)
	}
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE series_title = 'next'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "completed" {
		t.Fatalf("next task status=%s; want completed", status)
	}
}

func TestStartRecoversRecentlyInterruptedDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	db, err := database.Open(filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "u", DisplayName: "User", Role: "member", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db.SQLDB())
	item := &model.OutboxItem{IdempotencyKey: "interrupted", UserID: "u", Tracker: "myanimelist", MediaType: "manga", MediaItemID: "anilist:217992", SeriesTitle: "interrupted", SeasonNumber: 1, EpisodeNumber: 27}
	if err := repo.Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET status = 'processing', updated_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Minute), item.ID); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(repo, timeoutThenSuccessDispatcher{})
	engine.Start(ctx)
	defer func() { cancel(); engine.Stop() }()
	var status string
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT status FROM sync_outbox WHERE id = ?`, item.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("recently interrupted task status=%s; want pending", status)
	}
}
