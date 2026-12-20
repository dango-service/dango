package database_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	_ "modernc.org/sqlite"
)

func TestOpenMigratesLegacyOutboxTimestampsAndTrackerAliases(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Seed database with initial schema, then inject legacy Go-bound timestamps and 'mal' aliases
	first, err := database.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	raw := first.SQLDB()
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx, `INSERT INTO users (id, username, display_name, role, enabled) VALUES ('u1', 'u1', 'User 1', 'member', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO sync_outbox
		(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status, next_retry_at, created_at, updated_at)
		VALUES ('ev-1', 'k1', 'u1', 'mal', 'edit_manga', 'mal:188109', 'mal:188109', 'Work', 1, 4, 'pending',
		        '2026-11-25 19:33:38.1234567 +0100 CET',
		        '2026-11-25 18:33:38.0775653 +0100 CET m=+0.0042',
		        '2026-11-25 17:33:39')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO sync_timeline
		(id, idempotency_key, user_id, tracker, media_type, media_item_id, target_media_id, series_title, season_number, episode_number, status, created_at, updated_at)
		VALUES ('ev-tl', 'ktl', 'u1', 'MAL', 'manga', 'mal:188109', 'mal:188109', 'Work', 1, 3, 'completed',
		        '2026-11-25 17:30:00.5 +0000 UTC',
		        '2026-11-25 17:30:01 +0000 UTC')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO sync_undo_suppressions (user_id, tracker, idempotency_key, event_id) VALUES ('u1', 'mal', 'k-sup', 'ev-sup')`); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open to trigger startup migrations
	reopened, err := database.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	var tracker, createdAt, updatedAt, nextRetry string
	if err := reopened.SQLDB().QueryRowContext(ctx, `SELECT tracker, CAST(created_at AS TEXT), CAST(updated_at AS TEXT), CAST(next_retry_at AS TEXT) FROM sync_outbox WHERE id='ev-1'`).
		Scan(&tracker, &createdAt, &updatedAt, &nextRetry); err != nil {
		t.Fatal(err)
	}
	if tracker != "myanimelist" {
		t.Fatalf("expected migrated tracker 'myanimelist', got %q", tracker)
	}
	// +0100 18:33:38.0775653 -> UTC 17:33:38.077565300Z
	if createdAt != "2026-11-25T17:33:38.077565300Z" {
		t.Fatalf("expected UTC preserved created_at, got %q", createdAt)
	}
	if updatedAt != "2026-11-25T17:33:39.000000000Z" {
		t.Fatalf("expected normalized updated_at, got %q", updatedAt)
	}
	if nextRetry != "2026-11-25T18:33:38.123456700Z" {
		t.Fatalf("expected UTC preserved next_retry_at, got %q", nextRetry)
	}

	var tlTracker, tlCreated string
	if err := reopened.SQLDB().QueryRowContext(ctx, `SELECT tracker, CAST(created_at AS TEXT) FROM sync_timeline WHERE id='ev-tl'`).
		Scan(&tlTracker, &tlCreated); err != nil {
		t.Fatal(err)
	}
	if tlTracker != "myanimelist" || tlCreated != "2026-11-25T17:30:00.500000000Z" {
		t.Fatalf("timeline migration got tracker=%q created=%q", tlTracker, tlCreated)
	}

	var supTracker sql.NullString
	if err := reopened.SQLDB().QueryRowContext(ctx, `SELECT tracker FROM sync_undo_suppressions WHERE event_id='ev-sup'`).Scan(&supTracker); err != nil {
		t.Fatal(err)
	}
	if supTracker.String != "myanimelist" {
		t.Fatalf("suppression tracker=%q, want 'myanimelist'", supTracker.String)
	}
}
