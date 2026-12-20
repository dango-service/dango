package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func novelLookupKey(item *model.OutboxItem) string {
	if item == nil {
		return ""
	}
	mediaID := strings.ToLower(strings.TrimSpace(item.MediaItemID))
	if strings.Contains(mediaID, ":") && !strings.HasPrefix(mediaID, "title:") {
		return "id:" + mediaID
	}
	title := strings.ToLower(strings.Join(strings.Fields(item.SeriesTitle), " "))
	if title == "" {
		return ""
	}
	return "title:" + title
}

func novelLookupTracker(tracker string) string {
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "myanimelist" {
		return "mal"
	}
	return tracker
}

// GetNovelCatalogLookup returns a remembered reading match or a recent confirmed
// miss. The persisted table name predates support for every reading media type.
// Misses expire after one day so a later reading can discover new entries.
func (d *DB) GetNovelCatalogLookup(ctx context.Context, item *model.OutboxItem, tracker string) (targetID string, missing bool, err error) {
	key := novelLookupKey(item)
	if key == "" || item == nil || item.UserID == "" {
		return "", false, nil
	}
	var status string
	var checkedAt time.Time
	err = d.db.QueryRowContext(ctx, `SELECT target_id, status, checked_at FROM novel_catalog_lookups
		WHERE user_id = ? AND source_key = ? AND tracker = ?`, item.UserID, key, novelLookupTracker(tracker)).Scan(&targetID, &status, &checkedAt)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("dango: get novel catalog lookup: %w", err)
	}
	if status == "missing" {
		return "", time.Since(checkedAt) < 24*time.Hour, nil
	}
	if status != "found" {
		return "", false, nil
	}
	return targetID, false, nil
}

func (d *DB) SaveNovelCatalogLookup(ctx context.Context, item *model.OutboxItem, tracker, targetID string) error {
	key := novelLookupKey(item)
	if key == "" || item == nil || item.UserID == "" {
		return nil
	}
	status := "found"
	if targetID == "" {
		status = "missing"
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO novel_catalog_lookups(user_id, source_key, tracker, target_id, status, checked_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(user_id, source_key, tracker) DO UPDATE SET
		target_id = excluded.target_id, status = excluded.status, checked_at = excluded.checked_at`,
		item.UserID, key, novelLookupTracker(tracker), targetID, status, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("dango: save novel catalog lookup: %w", err)
	}
	return nil
}
