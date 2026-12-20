package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

// Review kind is explicit; it cannot be mistaken for episode mapping or cause
// creation of a playback outbox task with tracker=dango.
func IsWatchlistImportReview(review *model.ReviewItem) bool {
	if review == nil {
		return false
	}
	var meta struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal([]byte(review.SourceScope), &meta) == nil && meta.Kind == "watchlist_import"
}

func (d *DB) WatchlistReviewEntry(ctx context.Context, user, review string) (model.WatchlistImportEntry, error) {
	var e model.WatchlistImportEntry
	var raw string
	err := d.db.QueryRowContext(ctx, `SELECT import_entry FROM watchlist_origins WHERE user_id=? AND review_id=?`, user, review).Scan(&raw)
	if err != nil {
		return e, err
	}
	err = json.Unmarshal([]byte(raw), &e)
	return e, err
}

func (d *DB) AcceptedWatchlistEntry(ctx context.Context, scope model.WatchlistScope, native string) (*model.WatchlistImportEntry, error) {
	var raw string
	err := d.db.QueryRowContext(ctx, `SELECT approved_entry FROM watchlist_origins WHERE scope_key=? AND source_entry_id=? AND decision='approved'`, WatchlistScopeKey(scope), native).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || err == nil && raw == "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var e model.WatchlistImportEntry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return nil, err
	}
	return &e, nil
}

// ApproveWatchlistImport resumes only a local planning operation with explicit
// catalog identity or an existing local entry selected by its owner. No global
// playback override or episode coordinate is inferred from this decision.
func (d *DB) ApproveWatchlistImport(ctx context.Context, user, review string, e model.WatchlistImportEntry, localID string) (model.WatchlistImportResult, error) {
	var result model.WatchlistImportResult
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var scope model.WatchlistScope
	scope.UserID = user
	var origin, key, native, decision string
	err = tx.QueryRowContext(ctx, `SELECT id,scope_key,provider,connection_id,profile_id,source_entry_id,decision FROM watchlist_origins WHERE user_id=? AND review_id=?`, user, review).Scan(&origin, &key, &scope.Provider, &scope.ConnectionID, &scope.ProfileID, &native, &decision)
	if err != nil {
		return result, err
	}
	if decision == "approved" {
		return result, nil
	}
	if decision != "review" {
		return result, errors.New("watchlist review is no longer pending")
	}
	ids, err := NormalizeWatchlistIdentities(e.IDs)
	if err != nil {
		return result, err
	}
	e.IDs = ids
	e.SourceEntryID = native
	e.ReviewReason = ""
	e.State = "active"
	work := ""
	if localID != "" {
		var valid bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entries WHERE id=? AND user_id=? AND media_type=?)`, localID, user, e.MediaType).Scan(&valid); err != nil {
			return result, err
		}
		if !valid {
			return result, errors.New("select an entry owned by the review user")
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM watchlist_works WHERE user_id=? AND library_entry_id=? LIMIT 1`, user, localID).Scan(&work)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
		if work == "" {
			work = uuid.NewString()
			if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_works(id,user_id,media_type,library_entry_id) VALUES(?,?,?,?)`, work, user, e.MediaType, localID); err != nil {
				return result, err
			}
		}
	} else {
		if len(ids) == 0 {
			return result, errors.New("select an existing Dango entry or a typed catalog ID")
		}
		var conflict string
		work, conflict, err = resolveWatchlistWorkTx(ctx, tx, user, e, ids, "")
		if err != nil {
			return result, err
		}
		if conflict != "" {
			return result, errors.New(conflict)
		}
		if work == "" {
			work = uuid.NewString()
			if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_works(id,user_id,media_type) VALUES(?,?,?)`, work, user, e.MediaType); err != nil {
				return result, err
			}
		}
		for _, id := range ids {
			if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_identities(user_id,media_type,provider,catalog_id,work_id) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, user, e.MediaType, id.Provider, id.ID, work); err != nil {
				return result, err
			}
		}
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return result, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET decision='approved',work_id=?,approved_entry=? WHERE id=?`, work, string(raw), origin); err != nil {
		return result, err
	}
	result, err = applyWatchlistEntryTx(ctx, tx, scope, key, e)
	if err != nil {
		return model.WatchlistImportResult{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE user_reviews SET status='approved',target_id=? WHERE id=? AND user_id=?`, localID, review, user); err != nil {
		return model.WatchlistImportResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WatchlistImportResult{}, err
	}
	return result, nil
}

func (d *DB) RejectWatchlistImport(ctx context.Context, user, review string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var origin, key, raw, decision string
	if err = tx.QueryRowContext(ctx, `SELECT id,scope_key,import_entry,decision FROM watchlist_origins WHERE user_id=? AND review_id=?`, user, review).Scan(&origin, &key, &raw, &decision); err != nil {
		return err
	}
	if decision == "rejected" {
		return nil
	}
	if decision != "review" {
		return errors.New("watchlist review is no longer pending")
	}
	var e model.WatchlistImportEntry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return err
	}
	// Contradictory identifiers cannot establish an alias. Rejecting their source
	// occurrence still persists; only consistent typed IDs get source tombstones.
	if ids, err := NormalizeWatchlistIdentities(e.IDs); err == nil {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_rejections(scope_key,media_type,provider,catalog_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, key, e.MediaType, id.Provider, id.ID); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET decision='rejected' WHERE id=?`, origin); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE user_reviews SET status='rejected' WHERE id=? AND user_id=?`, review, user); err != nil {
		return err
	}
	return tx.Commit()
}
