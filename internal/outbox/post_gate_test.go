package outbox_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
)

func TestPost01_ChronologicalOrderingAcrossFormatsFractionsAndTies(t *testing.T) {
	ctx := context.Background()

	t.Run("subsecond_and_boundary_999999999_go_bindings", func(t *testing.T) {
		_, raw, user := setupTestDB(t)
		repo := outbox.NewRepository(raw)

		base := time.Date(2026, 11, 25, 17, 33, 38, 0, time.UTC)
		t1 := base.Add(999999999 * time.Nanosecond) // .999999999
		t2 := base.Add(1*time.Second + 1*time.Nanosecond)
		// Insert out-of-progress order (ep 8 at t1, ep 2 at t2, ep 5 at t2 + 10ns)
		edits := []struct {
			id string
			ep int
			at any
		}{
			{id: "edit-8", ep: 8, at: t1},                                    // Go time.Time binding
			{id: "edit-2", ep: 2, at: t2.In(time.FixedZone("CET", 3600))},   // non-UTC Go binding
			{id: "edit-5", ep: 5, at: t2.Add(10 * time.Nanosecond).UTC()},   // 10ns later (< 24us julianday ULP)
		}
		for _, e := range edits {
			item := &model.OutboxItem{
				ID: e.id, IdempotencyKey: e.id, UserID: user, Tracker: "myanimelist",
				MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
				SeriesTitle: "Subsecond order", SeasonNumber: 1, EpisodeNumber: e.ep,
			}
			if err := repo.Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, `UPDATE sync_outbox SET created_at=?, updated_at=? WHERE id=?`, e.at, e.at, e.id); err != nil {
				t.Fatal(err)
			}
		}

		for _, want := range []string{"edit-8", "edit-2", "edit-5"} {
			ready, err := repo.FetchPending(ctx, 1)
			if err != nil || len(ready) != 1 || ready[0].ID != want {
				t.Fatalf("FetchPending = %+v, err=%v; want %s", ready, err, want)
			}
			claimed, err := repo.MarkProcessing(ctx, &ready[0])
			if err != nil || !claimed {
				t.Fatalf("MarkProcessing(%s) claimed=%v err=%v", want, claimed, err)
			}
			if err := repo.MarkCompleted(ctx, want); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("exact_timestamp_tie_preserves_insertion_order", func(t *testing.T) {
		_, raw, user := setupTestDB(t)
		repo := outbox.NewRepository(raw)

		sameInstant := time.Date(2026, 11, 25, 18, 0, 0, 123456789, time.UTC)
		for _, tc := range []struct {
			id string
			ep int
		}{
			{id: "first-8", ep: 8},
			{id: "second-2", ep: 2},
		} {
			item := &model.OutboxItem{
				ID: tc.id, IdempotencyKey: tc.id, UserID: user, Tracker: "myanimelist",
				MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
				SeriesTitle: "Exact tie", SeasonNumber: 1, EpisodeNumber: tc.ep,
			}
			if err := repo.Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, `UPDATE sync_outbox SET created_at=?, updated_at=? WHERE id=?`,
				sameInstant.Format(outbox.CanonicalTimestampLayout), sameInstant.Format(outbox.CanonicalTimestampLayout), tc.id); err != nil {
				t.Fatal(err)
			}
		}

		for _, want := range []string{"first-8", "second-2"} {
			ready, err := repo.FetchPending(ctx, 1)
			if err != nil || len(ready) != 1 || ready[0].ID != want {
				t.Fatalf("tie order = %+v, err=%v; want %s", ready, err, want)
			}
			if err := repo.MarkCompleted(ctx, want); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("sqlite_current_timestamp_and_mixed_backoff", func(t *testing.T) {
		_, raw, user := setupTestDB(t)
		repo := outbox.NewRepository(raw)

		past := &model.OutboxItem{
			ID: "sqlite-ts", IdempotencyKey: "sqlite-ts", UserID: user, Tracker: "myanimelist",
			MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
			SeriesTitle: "SQLite TS", SeasonNumber: 1, EpisodeNumber: 8,
		}
		if err := repo.Enqueue(ctx, past); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, `UPDATE sync_outbox SET created_at = datetime('now', '-5 minutes'), updated_at = datetime('now', '-5 minutes') WHERE id = ?`, past.ID); err != nil {
			t.Fatal(err)
		}

		later := &model.OutboxItem{
			ID: "later-lower", IdempotencyKey: "later-lower", UserID: user, Tracker: "myanimelist",
			MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
			SeriesTitle: "SQLite TS", SeasonNumber: 1, EpisodeNumber: 2,
		}
		if err := repo.Enqueue(ctx, later); err != nil {
			t.Fatal(err)
		}

		ready, err := repo.FetchReady(ctx, 10, time.Second)
		if err != nil || len(ready) != 2 || ready[0].ID != "sqlite-ts" || ready[1].ID != "later-lower" {
			t.Fatalf("FetchReady mixed formats = %+v, err=%v", ready, err)
		}
		if claimed, err := repo.MarkProcessing(ctx, &ready[0]); err != nil || !claimed {
			t.Fatalf("claim sqlite_ts: %v %v", claimed, err)
		}
		if err := repo.MarkFailed(ctx, ready[0].ID, errors.New("temp"), time.Hour); err != nil {
			t.Fatal(err)
		}
		// While sqlite-ts is in backoff, later-lower must wait
		ready, err = repo.FetchReady(ctx, 10, 0)
		if err != nil || len(ready) != 0 {
			t.Fatalf("later-lower overtook sqlite-ts in backoff: %+v err=%v", ready, err)
		}
	})
}

type fakeAliasDispatcher struct {
	reg *registry.ProviderRegistry
}

func (d *fakeAliasDispatcher) Dispatch(context.Context, *model.OutboxItem) error { return nil }
func (d *fakeAliasDispatcher) TrackerAliasResolver() (func(string) (string, bool), map[string]string) {
	return d.reg.ResolveTrackerID, d.reg.TrackerAliases()
}

type stubAliasTracker struct{}

func (s *stubAliasTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID:          "kitsu",
		Role:        contracts.RoleTracker,
		DisplayName: "Kitsu",
		Aliases:     []string{"kitsu-io"},
		Available:   true,
		Capabilities: contracts.Capabilities{
			MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeManga},
		},
	}
}
func (s *stubAliasTracker) OpenAccount(context.Context, contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return nil, nil
}

func TestPost03_TrackerAliasOrderingBackoffAndCustomModuleAliases(t *testing.T) {
	ctx := context.Background()

	t.Run("mixed_mal_and_myanimelist_legacy_sql_rows", func(t *testing.T) {
		_, raw, user := setupTestDB(t)
		repo := outbox.NewRepository(raw)

		// Simulate a legacy SQL row inserted directly with alias 'mal' (bypassing Enqueue)
		legacyAt := time.Now().UTC().Add(-2 * time.Minute).Format("2006-01-02 15:04:05 -0700 MST")
		if _, err := raw.ExecContext(ctx, `INSERT INTO sync_outbox
			(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status, created_at, updated_at)
			VALUES ('legacy-mal', 'legacy-mal', ?, 'mal', 'edit_manga', 'mal:188109', 'mal:188109', 'Legacy', 1, 29, 'pending', ?, ?)`,
			user, legacyAt, legacyAt); err != nil {
			t.Fatal(err)
		}

		// Enqueue canonical 'myanimelist' afterwards
		later := &model.OutboxItem{
			ID: "newer-canon", IdempotencyKey: "newer-canon", UserID: user, Tracker: "myanimelist",
			MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
			SeriesTitle: "Legacy", SeasonNumber: 1, EpisodeNumber: 30,
		}
		if err := repo.Enqueue(ctx, later); err != nil {
			t.Fatal(err)
		}

		// Claim legacy-mal and put it into backoff
		batch, err := repo.FetchPending(ctx, 10)
		if err != nil || len(batch) != 2 || batch[0].ID != "legacy-mal" {
			t.Fatalf("expected legacy-mal first, got %+v err=%v", batch, err)
		}
		if claimed, err := repo.MarkProcessing(ctx, &batch[0]); err != nil || !claimed {
			t.Fatalf("claim legacy-mal: %v %v", claimed, err)
		}
		if err := repo.MarkFailed(ctx, "legacy-mal", errors.New("upstream 503"), time.Hour); err != nil {
			t.Fatal(err)
		}

		// Canonical 'myanimelist' must NOT overtake legacy 'mal' in backoff
		ready, err := repo.FetchPending(ctx, 10)
		if err != nil || len(ready) != 0 {
			t.Fatalf("canonical task overtook legacy 'mal' in backoff: %+v err=%v", ready, err)
		}
		// Direct MarkProcessing attempt on already-fetched batch[1] must also fail
		if claimed, err := repo.MarkProcessing(ctx, &batch[1]); err != nil || claimed {
			t.Fatalf("already-fetched canonical task claimed despite alias backoff: claimed=%v err=%v", claimed, err)
		}

		// Independent user must not be blocked
		_, err = raw.ExecContext(ctx, `INSERT INTO users (id, username, display_name, role, enabled) VALUES ('other-u', 'other', 'Other', 'member', 1)`)
		if err != nil {
			t.Fatal(err)
		}
		otherUserTask := &model.OutboxItem{
			ID: "other-u-task", IdempotencyKey: "other-u-task", UserID: "other-u", Tracker: "myanimelist",
			MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
			SeriesTitle: "Legacy", SeasonNumber: 1, EpisodeNumber: 1,
		}
		if err := repo.Enqueue(ctx, otherUserTask); err != nil {
			t.Fatal(err)
		}
		ready, err = repo.FetchPending(ctx, 10)
		if err != nil || len(ready) != 1 || ready[0].ID != "other-u-task" {
			t.Fatalf("independent user blocked: %+v err=%v", ready, err)
		}
	})

	t.Run("reverse_order_canonical_then_alias_enqueue_normalizes", func(t *testing.T) {
		_, raw, user := setupTestDB(t)
		repo := outbox.NewRepository(raw)

		first := &model.OutboxItem{
			ID: "first-canon", IdempotencyKey: "first-canon", UserID: user, Tracker: "myanimelist",
			MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
			SeriesTitle: "Reverse", SeasonNumber: 1, EpisodeNumber: 10,
		}
		if err := repo.Enqueue(ctx, first); err != nil {
			t.Fatal(err)
		}
		batch, err := repo.FetchPending(ctx, 10)
		if err != nil || len(batch) != 1 {
			t.Fatalf("batch=%+v err=%v", batch, err)
		}
		if claimed, err := repo.MarkProcessing(ctx, &batch[0]); err != nil || !claimed {
			t.Fatalf("claim=%v err=%v", claimed, err)
		}
		if err := repo.MarkFailed(ctx, first.ID, errors.New("wait"), time.Hour); err != nil {
			t.Fatal(err)
		}

		// Second task enqueued with alias 'mal' gets canonicalized and still waits
		second := &model.OutboxItem{
			ID: "second-alias", IdempotencyKey: "second-alias", UserID: user, Tracker: "mal",
			MediaType: "edit_manga", MediaItemID: "mal:188109", TargetMediaID: "mal:188109",
			SeriesTitle: "Reverse", SeasonNumber: 1, EpisodeNumber: 11,
		}
		if err := repo.Enqueue(ctx, second); err != nil {
			t.Fatal(err)
		}
		if second.Tracker != "myanimelist" {
			t.Fatalf("expected Enqueue to canonicalize Tracker to 'myanimelist', got %q", second.Tracker)
		}
		ready, err := repo.FetchPending(ctx, 10)
		if err != nil || len(ready) != 0 {
			t.Fatalf("alias task overtook canonical predecessor in backoff: %+v err=%v", ready, err)
		}
	})

	t.Run("custom_module_alias_via_registry_and_engine", func(t *testing.T) {
		_, raw, user := setupTestDB(t)
		repo := outbox.NewRepository(raw)
		reg := registry.New()
		if err := reg.RegisterTracker(&stubAliasTracker{}); err != nil {
			t.Fatal(err)
		}
		_ = outbox.NewEngine(repo, &fakeAliasDispatcher{reg: reg})

		// Insert legacy SQL row using custom alias 'kitsu-io'
		if _, err := raw.ExecContext(ctx, `INSERT INTO sync_outbox
			(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status, next_retry_at)
			VALUES ('kitsu-old', 'kitsu-old', ?, 'kitsu-io', 'edit_anime', 'kitsu:42', 'kitsu:42', 'Custom', 1, 3, 'pending', ?)`,
			user, time.Now().UTC().Add(time.Hour).Format(outbox.CanonicalTimestampLayout)); err != nil {
			t.Fatal(err)
		}

		newer := &model.OutboxItem{
			ID: "kitsu-new", IdempotencyKey: "kitsu-new", UserID: user, Tracker: "kitsu-io",
			MediaType: "edit_anime", MediaItemID: "kitsu:42", TargetMediaID: "kitsu:42",
			SeriesTitle: "Custom", SeasonNumber: 1, EpisodeNumber: 4,
		}
		if err := repo.Enqueue(ctx, newer); err != nil {
			t.Fatal(err)
		}
		if newer.Tracker != "kitsu" {
			t.Fatalf("expected custom alias 'kitsu-io' to normalize to 'kitsu', got %q", newer.Tracker)
		}
		ready, err := repo.FetchPending(ctx, 10)
		if err != nil || len(ready) != 0 {
			t.Fatalf("canonical 'kitsu' overtook alias 'kitsu-io' in backoff: %+v err=%v", ready, err)
		}
	})
}
