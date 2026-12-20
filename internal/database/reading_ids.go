package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/dango-service/dango/internal/model"
)

var ErrReadingLinkConflict = errors.New("catalog link conflicts with an existing verified reading edition")

func (d *DB) ConfirmReadingIDPair(ctx context.Context, userID, kind string, aniID, malID int) error {
	if userID == "" || aniID <= 0 || malID <= 0 {
		return nil
	}
	class := model.ReadingFormatClass(kind)
	if class == "" {
		return errors.New("unknown reading format")
	}
	result, err := d.db.ExecContext(ctx, `INSERT INTO verified_reading_links(user_id, format_class, anilist_id, mal_id)
		VALUES (?, ?, ?, ?) ON CONFLICT(user_id, format_class, anilist_id) DO UPDATE SET mal_id = excluded.mal_id WHERE verified_reading_links.mal_id = excluded.mal_id`, userID, class, aniID, malID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrReadingLinkConflict
	}
	return err
}

func (d *DB) ReadingMALID(ctx context.Context, userID, kind string, aniID int) (int, error) {
	var malID int
	err := d.db.QueryRowContext(ctx, `SELECT mal_id FROM verified_reading_links WHERE user_id = ? AND format_class = ? AND anilist_id = ?`, userID, model.ReadingFormatClass(kind), aniID).Scan(&malID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return malID, err
}
