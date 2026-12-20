package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dango-service/dango/internal/model"
)

const watchlistPolicySQL = `
CREATE TABLE IF NOT EXISTS watchlist_policies (
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 connection_id TEXT NOT NULL REFERENCES user_connections(id) ON DELETE CASCADE,
 scope_key TEXT NOT NULL, server_url TEXT NOT NULL, profile_id TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 0,
 anime_only INTEGER NOT NULL DEFAULT 0, trackers TEXT NOT NULL DEFAULT '[]',
 revision INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(user_id,connection_id)
);
CREATE TABLE IF NOT EXISTS watchlist_runs (
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 connection_id TEXT NOT NULL REFERENCES user_connections(id) ON DELETE CASCADE,
 scope_key TEXT NOT NULL, status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
 result TEXT NOT NULL DEFAULT '{}', updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(user_id,connection_id)
);`

var ErrWatchlistPolicyConflict = errors.New("watchlist policy changed; refresh and retry")

func (d *DB) migrateWatchlistPolicies(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, watchlistPolicySQL); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var migrated bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM system_settings WHERE key='watchlist_policies_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id,c.user_id,c.server_type,c.server_url,c.remote_user_id,c.remote_username,u.plex_user FROM user_connections c JOIN users u ON u.id=c.user_id WHERE c.server_type='plex' AND c.is_active=1`)
	if err != nil {
		return err
	}
	type binding struct {
		conn model.MediaConnection
		user model.User
	}
	var bindings []binding
	for rows.Next() {
		var b binding
		if err := rows.Scan(&b.conn.ID, &b.conn.UserID, &b.conn.ServerType, &b.conn.ServerURL, &b.conn.RemoteUserID, &b.conn.RemoteUsername, &b.user.PlexUser); err != nil {
			rows.Close()
			return err
		}
		bindings = append(bindings, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, b := range bindings {
		auths, err := tx.QueryContext(ctx, `SELECT tracker FROM user_tracker_auth WHERE user_id=? AND is_enabled=1 AND sync_anime=1 AND access_token!='' AND (tracker IN ('anilist','myanimelist','mal') OR tracker='simkl' AND client_id!='') ORDER BY tracker`, b.conn.UserID)
		if err != nil {
			return err
		}
		names := []string{}
		for auths.Next() {
			var name string
			if err := auths.Scan(&name); err != nil {
				auths.Close()
				return err
			}
			if name == "mal" {
				name = "myanimelist"
			}
			names = append(names, name)
		}
		err = auths.Err()
		auths.Close()
		if err != nil {
			return err
		}
		profile := model.WatchlistProfileID(&b.conn, &b.user)
		scope := model.WatchlistScope{UserID: b.conn.UserID, ConnectionID: b.conn.ID, Provider: "plex", ProfileID: profile, ServerURL: b.conn.ServerURL}
		raw, _ := json.Marshal(names)
		if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_policies(user_id,connection_id,scope_key,server_url,profile_id,enabled,anime_only,trackers) VALUES(?,?,?,?,?,?,1,?) ON CONFLICT DO NOTHING`, b.conn.UserID, b.conn.ID, WatchlistScopeKey(scope), scope.ServerURL, profile, profile != "" && len(names) > 0, string(raw)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO system_settings(key,value) VALUES('watchlist_policies_v1','1')`); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) WatchlistPolicy(ctx context.Context, scope model.WatchlistScope) (model.WatchlistPolicy, error) {
	p := model.WatchlistPolicy{ConnectionID: scope.ConnectionID, Trackers: []string{}, ScopeKey: WatchlistScopeKey(scope), ServerURL: scope.ServerURL, ProfileID: scope.ProfileID}
	var raw, key string
	err := d.db.QueryRowContext(ctx, `SELECT scope_key,enabled,anime_only,trackers,revision FROM watchlist_policies WHERE user_id=? AND connection_id=?`, scope.UserID, scope.ConnectionID).Scan(&key, &p.Enabled, &p.AnimeOnly, &raw, &p.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if key != p.ScopeKey {
		p.Enabled = false
		p.Trackers = []string{}
		p.AnimeOnly = false
		return p, nil
	}
	if err := json.Unmarshal([]byte(raw), &p.Trackers); err != nil {
		return p, fmt.Errorf("invalid watchlist policy: %w", err)
	}
	return p, nil
}

func SaveWatchlistPolicyTx(ctx context.Context, tx *sql.Tx, user string, p model.WatchlistPolicy) error {
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_connections c JOIN users u ON u.id=c.user_id WHERE c.id=? AND c.user_id=? AND c.is_active=1 AND c.server_url=? AND COALESCE(NULLIF(c.remote_user_id,''),NULLIF(c.remote_username,''),CASE WHEN c.server_type='plex' THEN u.plex_user ELSE '' END)=?)`, p.ConnectionID, user, p.ServerURL, p.ProfileID).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return ErrWatchlistPolicyConflict
	}
	raw, err := json.Marshal(p.Trackers)
	if err != nil {
		return err
	}
	var r sql.Result
	if p.Revision == 0 {
		r, err = tx.ExecContext(ctx, `INSERT INTO watchlist_policies(user_id,connection_id,scope_key,server_url,profile_id,enabled,anime_only,trackers) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, user, p.ConnectionID, p.ScopeKey, p.ServerURL, p.ProfileID, p.Enabled, p.AnimeOnly, string(raw))
	} else {
		r, err = tx.ExecContext(ctx, `UPDATE watchlist_policies SET scope_key=?,server_url=?,profile_id=?,enabled=?,anime_only=?,trackers=?,revision=revision+1 WHERE user_id=? AND connection_id=? AND revision=?`, p.ScopeKey, p.ServerURL, p.ProfileID, p.Enabled, p.AnimeOnly, string(raw), user, p.ConnectionID, p.Revision)
	}
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrWatchlistPolicyConflict
	}
	return nil
}

func (d *DB) RecordWatchlistRun(ctx context.Context, scope model.WatchlistScope, result model.WatchlistImportResult, runErr error) error {
	status := "completed"
	message := ""
	if result.HasMore {
		status = "partial"
	}
	if runErr != nil {
		status = "failed"
		message = runErr.Error()
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO watchlist_runs(user_id,connection_id,scope_key,status,error,result) VALUES(?,?,?,?,?,?) ON CONFLICT(user_id,connection_id) DO UPDATE SET scope_key=excluded.scope_key,status=excluded.status,error=excluded.error,result=excluded.result,updated_at=CURRENT_TIMESTAMP`, scope.UserID, scope.ConnectionID, WatchlistScopeKey(scope), status, message, string(raw))
	return err
}

// Return no credentials or raw source payloads to the browser.
func (d *DB) WatchlistDiagnostics(ctx context.Context, scope model.WatchlistScope) (map[string]any, error) {
	view := map[string]any{"status": "never", "entries": []map[string]string{}}
	var status, message, raw, updated string
	err := d.db.QueryRowContext(ctx, `SELECT status,error,result,updated_at FROM watchlist_runs WHERE user_id=? AND connection_id=? AND scope_key=?`, scope.UserID, scope.ConnectionID, WatchlistScopeKey(scope)).Scan(&status, &message, &raw, &updated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		var result model.WatchlistImportResult
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			return nil, err
		}
		view["status"], view["error"], view["updated_at"], view["result"] = status, message, updated, result
	}
	rows, err := d.db.QueryContext(ctx, `SELECT COALESCE(json_extract(import_entry,'$.Title'),''),decision,diagnostic,review_id FROM watchlist_origins WHERE scope_key=? ORDER BY updated_at DESC,id LIMIT 10`, WatchlistScopeKey(scope))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []map[string]string{}
	for rows.Next() {
		var title, decision, diagnostic, review string
		if err := rows.Scan(&title, &decision, &diagnostic, &review); err != nil {
			return nil, err
		}
		entries = append(entries, map[string]string{"title": title, "decision": decision, "diagnostic": diagnostic, "review_id": review})
	}
	view["entries"] = entries
	return view, rows.Err()
}

// Route changes suspend, rather than discard, durable planning work.
func (d *DB) WatchlistIntentPolicyEnabled(ctx context.Context, event string) (bool, error) {
	var user string
	if err := d.db.QueryRowContext(ctx, `SELECT user_id FROM sync_outbox WHERE id=?`, event).Scan(&user); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var inherited bool
	if user != "" {
		rules, err := d.GetSyncRules(ctx, user)
		if err != nil {
			return false, err
		}
		if rules.WatchlistSync != nil {
			if !*rules.WatchlistSync {
				return false, nil
			}
			inherited = true
		}
	}
	var exists bool
	if err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_intents WHERE event_id=?)`, event).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return true, nil
	}
	if !inherited {
		var enabled bool
		err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_intents i JOIN watchlist_origins o ON o.work_id=i.work_id JOIN watchlist_policies p ON p.user_id=o.user_id AND p.connection_id=o.connection_id AND p.scope_key=o.scope_key JOIN user_connections c ON c.id=p.connection_id JOIN users u ON u.id=c.user_id WHERE i.event_id=? AND p.enabled=1 AND c.is_active=1 AND u.enabled=1 AND c.server_url=p.server_url AND COALESCE(NULLIF(c.remote_user_id,''),NULLIF(c.remote_username,''),CASE WHEN c.server_type='plex' THEN u.plex_user ELSE '' END)=p.profile_id AND EXISTS(SELECT 1 FROM json_each(p.trackers) WHERE value=i.tracker) AND o.decision IN ('imported','approved') AND COALESCE(json_extract(o.import_entry,'$.State'),'') NOT IN ('removed','excluded'))`, event).Scan(&enabled)
		return enabled, err
	}
	rows, err := d.db.QueryContext(ctx, `SELECT c.id,c.server_type,c.server_url,COALESCE(p.profile_id,o.profile_id),o.scope_key,i.tracker,COALESCE(json_extract(o.import_entry,'$.Payload'),'{}')
		FROM watchlist_intents i
		JOIN watchlist_origins o ON o.work_id=i.work_id
		LEFT JOIN watchlist_policies p ON p.user_id=o.user_id AND p.connection_id=o.connection_id AND p.scope_key=o.scope_key
		JOIN user_connections c ON c.id=o.connection_id
		JOIN users u ON u.id=o.user_id
		WHERE i.event_id=? AND c.is_active=1 AND u.enabled=1 AND o.decision IN ('imported','approved') AND COALESCE(json_extract(o.import_entry,'$.State'),'') NOT IN ('removed','excluded')
		AND COALESCE(NULLIF(c.remote_user_id,''),NULLIF(c.remote_username,''),CASE WHEN c.server_type='plex' THEN u.plex_user ELSE '' END)=COALESCE(p.profile_id,o.profile_id)`, event)
	if err != nil {
		return false, err
	}
	type origin struct {
		scope                model.WatchlistScope
		scopeKey, tracker, raw string
	}
	var origins []origin
	for rows.Next() {
		o := origin{scope: model.WatchlistScope{UserID: user}}
		if err := rows.Scan(&o.scope.ConnectionID, &o.scope.Provider, &o.scope.ServerURL, &o.scope.ProfileID, &o.scopeKey, &o.tracker, &o.raw); err != nil {
			rows.Close()
			return false, err
		}
		origins = append(origins, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	for _, o := range origins {
		if WatchlistScopeKey(o.scope) != o.scopeKey {
			continue
		}
		var entry struct{ LibraryIDs []string }
		if err := json.Unmarshal([]byte(o.raw), &entry); err != nil {
			return false, err
		}
		trackers, err := d.WatchlistRouteTrackers(ctx, o.scope, entry.LibraryIDs)
		if err != nil {
			return false, err
		}
		for _, tracker := range trackers {
			if tracker == o.tracker {
				return true, nil
			}
		}
	}
	return false, nil
}
