package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/dango-service/dango/internal/model"
)

func (s *Server) replaceMediaBinding(ctx context.Context, old, next *model.MediaConnection) error {
	// A new binding ID isolates in-flight scans and their checkpoints from the replacement.
	tx, err := s.db.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE user_connections SET id=?,server_name=?,server_url=?,server_token=?,remote_user_id=?,remote_username=?,webhook_secret=?,allowed_libs=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND user_id=? AND server_type=? AND remote_user_id=? AND server_url=?`, next.ID, next.ServerName, next.ServerURL, next.ServerToken, next.RemoteUserID, next.RemoteUsername, next.WebhookSecret, next.AllowedLibs, old.ID, old.UserID, old.ServerType, old.RemoteUserID, old.ServerURL)
	if err != nil {
		return fmt.Errorf("could not replace media profile: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return fmt.Errorf("media connection changed; reconnect")
	}
	// Routes are the only library selection. A different server/profile must not
	// inherit the old scope's enabled libraries, even if their IDs are identical.
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key=?`, "sync_routing_"+old.UserID).Scan(&raw)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if raw != "" {
		var routes map[string][]string
		if err := json.Unmarshal([]byte(raw), &routes); err != nil {
			return fmt.Errorf("Invalid saved library routes: %w", err)
		}
		changed := false
		for key := range routes {
			provider, connection, _, ok := model.ParseLibraryRouteKey(key)
			if ok && provider == old.ServerType && connection == old.ID {
				delete(routes, key)
				changed = true
			}
		}
		if changed {
			encoded, err := json.Marshal(routes)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE system_settings SET value=?,updated_at=CURRENT_TIMESTAMP WHERE key=?`, string(encoded), "sync_routing_"+old.UserID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
