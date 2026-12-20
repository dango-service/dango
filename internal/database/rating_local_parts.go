package database

import (
	"context"
	"errors"
	"strings"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// A local part has no invented catalog identity. Its native rating destinations
// are selected explicitly in rating groups; unsupported trackers stay unmapped.
func (d *DB) CreateLocalRatingPart(ctx context.Context, user, title, kind string, score *float64) (*model.LibraryEntry, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 300 {
		return nil, errors.New("a part needs a title of at most 300 characters")
	}
	if kind != "anime" && kind != "show" && kind != "movie" && kind != "manga" {
		return nil, errors.New("invalid local part media type")
	}
	if score != nil {
		if err := ValidateScore(*score); err != nil {
			return nil, err
		}
	}
	id := uuid.NewString()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO library_entries(id,user_id,media_type,title,status,score) VALUES(?,?,?,?,'PLANNING',?)`, id, user, kind, title, nullableScore(score)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rating_local_parts(library_id) VALUES(?)`, id); err != nil {
		return nil, err
	}
	if score != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rating_explicit_edits(user_id,library_id,edit_key,score) VALUES(?,?,?,?)`, user, id, "local-part:"+id, *score); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_rating_sources(library_entry_id,source) VALUES(?,'dango')`, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d.GetLibraryEntryByID(ctx, user, id)
}
