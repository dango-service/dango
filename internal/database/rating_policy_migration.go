package database

import (
	"database/sql"
	"fmt"
)

// Seed only provable manual edits, once. Observations, scan copies and mutable
// library updated_at timestamps cannot establish user intent or its order.
func migrateExplicitRatingEdits(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var done bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM system_settings WHERE key='rating_explicit_edits_v1')`).Scan(&done); err != nil {
		return err
	}
	if done {
		return tx.Commit()
	}
	_, err = tx.Exec(`WITH events AS (
		SELECT id,user_id,media_type,media_item_id,idempotency_key,status FROM sync_outbox
		UNION ALL SELECT t.id,t.user_id,t.media_type,t.media_item_id,t.idempotency_key,t.status FROM sync_timeline t
		WHERE NOT EXISTS(SELECT 1 FROM sync_outbox o WHERE o.id=t.id)
	) INSERT INTO rating_explicit_edits(user_id,library_id,edit_key,score)
	SELECT l.user_id,l.id,c.correction_group_id,c.score FROM sync_rating_changes c
	JOIN events e ON e.id=c.event_id JOIN library_entries l ON l.id=c.library_entry_id AND l.user_id=e.user_id
	WHERE e.idempotency_key LIKE 'library-rating:%' AND c.correction_group_id<>'' AND COALESCE(l.score,0)=c.score
	AND e.status NOT IN ('undone','superseded','review_rejected','deleted')
	AND (REPLACE(e.media_type,'rate_','')=l.media_type OR
	 (REPLACE(e.media_type,'rate_','') IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')
	 AND l.media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')))
	AND (e.media_item_id='anilist:'||l.anilist_id OR e.media_item_id='mal:'||l.mal_id
	 OR (l.media_type<>'anime' AND (e.media_item_id='tvdb:'||l.tvdb_id OR e.media_item_id='tmdb:'||l.tmdb_id OR e.media_item_id='imdb:'||l.imdb_id)))
	GROUP BY l.user_id,l.id,c.correction_group_id ORDER BY MIN(c.rowid)
	ON CONFLICT(user_id,edit_key) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("migrate explicit rating edits: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO system_settings(key,value) VALUES('rating_explicit_edits_v1','1')`); err != nil {
		return err
	}
	return tx.Commit()
}
