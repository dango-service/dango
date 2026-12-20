package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// GetPosterImage returns an image saved across daemon rebuilds. Access time is
// refreshed at most hourly to avoid a write for every browser view.
func (d *DB) GetPosterImage(ctx context.Context, key string) ([]byte, string, error) {
	var data []byte
	var contentType string
	var usedAt int64
	err := d.db.QueryRowContext(ctx, `SELECT image_data, content_type, last_used_at FROM poster_images WHERE cache_key = ?`, key).Scan(&data, &contentType, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("dango: get poster image: %w", err)
	}
	if time.Now().Unix()-usedAt > int64(time.Hour.Seconds()) {
		_, _ = d.db.ExecContext(ctx, `UPDATE poster_images SET last_used_at = ? WHERE cache_key = ?`, time.Now().Unix(), key)
	}
	return data, contentType, nil
}

func (d *DB) PutPosterImage(ctx context.Context, key, contentType string, data []byte) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO poster_images(cache_key, content_type, image_data, last_used_at) VALUES(?,?,?,?)
		ON CONFLICT(cache_key) DO UPDATE SET content_type=excluded.content_type, image_data=excluded.image_data, last_used_at=excluded.last_used_at`, key, contentType, data, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("dango: save poster image: %w", err)
	}
	return nil
}

func (d *DB) PrunePosterImages(ctx context.Context, before time.Time) (int64, error) {
	result, err := d.db.ExecContext(ctx, `DELETE FROM poster_images WHERE last_used_at < ?`, before.Unix())
	if err != nil {
		return 0, fmt.Errorf("dango: prune poster images: %w", err)
	}
	return result.RowsAffected()
}

func (d *DB) DeletePosterImages(ctx context.Context) (int64, error) {
	result, err := d.db.ExecContext(ctx, `DELETE FROM poster_images`)
	if err != nil {
		return 0, fmt.Errorf("dango: delete poster images: %w", err)
	}
	return result.RowsAffected()
}
