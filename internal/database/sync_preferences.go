package database

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dango-service/dango/internal/model"
)

// SaveSyncPreferences commits the entire Settings form or none of it.
func (d *DB) SaveSyncPreferences(ctx context.Context, settings *model.SyncSettings, rules *model.SyncRules, values map[string]string) error {
	raw, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertSyncSettings(ctx, tx, settings); err != nil {
		return err
	}
	all := make(map[string]string, len(values)+1)
	for key, value := range values {
		all[key] = value
	}
	all["sync_rules_"+settings.UserID] = string(raw)
	for key, value := range all {
		if _, err := tx.ExecContext(ctx, `INSERT INTO system_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=CURRENT_TIMESTAMP`, key, value); err != nil {
			return fmt.Errorf("persist sync preference %s: %w", key, err)
		}
	}
	return tx.Commit()
}
