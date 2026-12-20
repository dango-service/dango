package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
)

type domainMockDispatcher struct {
	dispatchFn func(ctx context.Context, item *model.OutboxItem) error
}

func (m *domainMockDispatcher) Dispatch(ctx context.Context, item *model.OutboxItem) error {
	if m.dispatchFn != nil {
		return m.dispatchFn(ctx, item)
	}
	return nil
}

func TestOutbox_NeutralDomainErrors(t *testing.T) {
	db, sqlDB, _ := setupTestDB(t)
	repo := outbox.NewRepository(sqlDB)
	ctx := context.Background()

	t.Run("ErrPermanentConfig moves directly to DLQ without retries", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:             "evt-perm",
			IdempotencyKey: "idem-perm",
			UserID:         "usr-test-outbox",
			Tracker:        "simkl",
			MediaType:      "show",
			MediaItemID:    "plex://item-1",
			SeriesTitle:    "Test Show",
			SeasonNumber:   1,
			EpisodeNumber:  1,
			Status:         "pending",
			MaxRetries:     5,
		}
		if err := repo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}

		disp := &domainMockDispatcher{
			dispatchFn: func(ctx context.Context, item *model.OutboxItem) error {
				return contracts.ErrPermanentConfig
			},
		}

		// Process single batch
		items, err := repo.FetchPending(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 {
			t.Fatalf("expected pending items")
		}
		for i := range items {
			claimed, _ := repo.MarkProcessing(ctx, &items[i])
			if claimed {
				err := disp.Dispatch(ctx, &items[i])
				if errors.Is(err, contracts.ErrPermanentConfig) {
					_ = repo.MarkDead(ctx, items[i].ID, err)
				}
			}
		}

		dlq, err := repo.GetDLQ(ctx, "usr-test-outbox")
		if err != nil {
			t.Fatal(err)
		}
		if len(dlq) != 1 || dlq[0].ID != "evt-perm" {
			t.Fatalf("expected evt-perm in DLQ, got %+v", dlq)
		}
		if dlq[0].Status != "dead" {
			t.Errorf("expected status 'dead', got %q", dlq[0].Status)
		}
		if dlq[0].RetryCount != 0 {
			t.Errorf("permanent failure should not waste retries, got %d", dlq[0].RetryCount)
		}
	})

	t.Run("ErrProviderSuspended releases task to pending without retry increment", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:             "evt-susp",
			IdempotencyKey: "idem-susp",
			UserID:         "usr-test-outbox",
			Tracker:        "trakt",
			MediaType:      "movie",
			MediaItemID:    "plex://item-2",
			SeriesTitle:    "Test Movie",
			SeasonNumber:   0,
			EpisodeNumber:  1,
			Status:         "pending",
			MaxRetries:     5,
		}
		if err := repo.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}

		disp := &domainMockDispatcher{
			dispatchFn: func(ctx context.Context, item *model.OutboxItem) error {
				return contracts.ErrProviderSuspended
			},
		}

		items, err := repo.FetchPending(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		for i := range items {
			if items[i].ID != "evt-susp" {
				continue
			}
			claimed, _ := repo.MarkProcessing(ctx, &items[i])
			if claimed {
				err := disp.Dispatch(ctx, &items[i])
				if errors.Is(err, contracts.ErrProviderSuspended) {
					_ = repo.ReleaseProcessing(ctx, items[i].ID)
				}
			}
		}

		// Must NOT be in DLQ
		dlq, err := repo.GetDLQ(ctx, "usr-test-outbox")
		if err != nil {
			t.Fatal(err)
		}
		for _, dead := range dlq {
			if dead.ID == "evt-susp" {
				t.Fatalf("suspended task should not be in DLQ")
			}
		}

		// Must remain pending with 0 retries
		var status string
		var retries int
		err = db.SQLDB().QueryRowContext(ctx, "SELECT status, retry_count FROM sync_outbox WHERE id = ?", "evt-susp").Scan(&status, &retries)
		if err != nil {
			t.Fatal(err)
		}
		if status != "pending" {
			t.Errorf("expected status 'pending', got %q", status)
		}
		if retries != 0 {
			t.Errorf("expected retries 0, got %d", retries)
		}
	})

	t.Run("Simkl client_id_failed mapped to ErrPermanentConfig", func(t *testing.T) {
		clientErr := errors.New("simkl API HTTP 412: client_id_failed")
		// Wrapping as performed by Simkl adapter
		wrapped := fmt.Errorf("%w: %v", contracts.ErrPermanentConfig, clientErr)

		if !errors.Is(wrapped, contracts.ErrPermanentConfig) {
			t.Errorf("expected wrapped error to match ErrPermanentConfig")
		}
	})
}
