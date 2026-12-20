package database

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

// Reflect enabled legacy imports until the user explicitly saves the new switch.
func (d *DB) WatchlistSyncEnabled(ctx context.Context, user string, rules *model.SyncRules) (bool, error) {
	if rules.WatchlistSync != nil {
		return *rules.WatchlistSync, nil
	}
	var enabled bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_policies p JOIN user_connections c ON c.id=p.connection_id WHERE p.user_id=? AND p.enabled=1 AND c.is_active=1 AND c.server_url=p.server_url)`, user).Scan(&enabled)
	return enabled, err
}

// WatchlistRouteTrackers reuses explicit playback routes from this connection.
// Cloud titles without a library use the union of that connection's routes;
// a title with known libraries never falls back to unrelated libraries.
func (d *DB) WatchlistRouteTrackers(ctx context.Context, scope model.WatchlistScope, libraries []string) ([]string, error) {
	raw, err := d.GetSetting(ctx, "sync_routing_"+scope.UserID)
	if err != nil {
		return nil, err
	}
	routes := map[string][]string{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &routes); err != nil {
			return nil, err
		}
	}
	wanted, names := map[string]bool{}, map[string]bool{}
	for _, library := range libraries {
		wanted[library] = true
	}
	for key, trackers := range routes {
		provider, connection, library, ok := model.ParseLibraryRouteKey(key)
		if !ok || provider != scope.Provider || connection != scope.ConnectionID {
			continue
		}
		if len(wanted) > 0 && !wanted[library] {
			continue
		}
		for _, tracker := range trackers {
			names[strings.ToLower(tracker)] = true
		}
	}
	// Read legacy ID routes only when the source proves membership.
	for _, library := range libraries {
		if _, explicit := routes[model.LibraryRouteKey(scope.Provider, scope.ConnectionID, library)]; explicit {
			continue
		}
		for _, tracker := range routes[library] {
			names[strings.ToLower(tracker)] = true
		}
	}
	result := []string{}
	for name := range names {
		if name == "mal" {
			name = "myanimelist"
		}
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

func (d *DB) SyncInheritedWatchlistPolicy(ctx context.Context, scope model.WatchlistScope, policy model.WatchlistPolicy) (model.WatchlistPolicy, error) {
	trackers, err := d.WatchlistRouteTrackers(ctx, scope, nil)
	if err != nil {
		return policy, err
	}
	old, _ := json.Marshal(policy.Trackers)
	next, _ := json.Marshal(trackers)
	if policy.Enabled && !policy.AnimeOnly && string(old) == string(next) {
		return policy, nil
	}
	policy.Enabled, policy.AnimeOnly, policy.Trackers = true, false, trackers
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return policy, err
	}
	defer tx.Rollback()
	if err := SaveWatchlistPolicyTx(ctx, tx, scope.UserID, policy); err != nil {
		return policy, err
	}
	if err := tx.Commit(); err != nil {
		return policy, err
	}
	return d.WatchlistPolicy(ctx, scope)
}
