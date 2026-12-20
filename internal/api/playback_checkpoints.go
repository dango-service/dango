package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

// One upstream scan can serve several destinations. Resume from the earliest
// applicable watermark and confirm them together only after durable enqueue.
type playbackCheckpoints struct {
	legacyKey string
	routes    map[string]string
	signature string
}
type playbackWatermark struct {
	Scope string `json:"scope"`
	Until int64  `json:"until"`
}

func (s *Server) playbackCheckpoints(ctx context.Context, key string, conn *model.MediaConnection, trackers []model.TrackerAuth) (playbackCheckpoints, error) {
	checkpoints := playbackCheckpoints{legacyKey: key, routes: map[string]string{}}
	raw, err := s.db.GetSetting(ctx, "sync_routing_"+conn.UserID)
	if err != nil {
		return checkpoints, err
	}
	var routing map[string][]string
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &routing); err != nil {
			return checkpoints, err
		}
	}
	for _, tracker := range trackers {
		if !tracker.IsEnabled || (!tracker.SyncShows && !tracker.SyncAnime) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(tracker.Tracker))
		if name == "mal" {
			name = "myanimelist"
		}
		libraries := []string{}
		explicit := false
		for key, allowed := range routing {
			if isDirectRoute(key) {
				continue
			}
			provider, id, _, scoped := model.ParseLibraryRouteKey(key)
			if scoped && (provider != conn.ServerType || id != conn.ID) {
				continue
			}
			explicit = true
			for _, route := range allowed {
				if trackerIDPrefix(route) == trackerIDPrefix(name) {
					libraries = append(libraries, key)
					break
				}
			}
		}
		if explicit && len(libraries) == 0 {
			continue
		}
		slices.Sort(libraries)
		checkpoints.routes[name] = checkpointSignature([]any{conn.ServerURL, conn.RemoteUserID, conn.AllowedLibs, tracker.SyncAnime, tracker.SyncShows, libraries})
	}
	checkpoints.signature = checkpointSignature(checkpoints.routes)
	return checkpoints, nil
}

func checkpointSignature(value any) string {
	encoded, _ := json.Marshal(value)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (p playbackCheckpoints) load(ctx context.Context, db *database.DB) (string, error) {
	raw, err := db.GetSetting(ctx, p.legacyKey+"_destinations")
	if err != nil {
		return "", err
	}
	if raw == "" {
		return db.GetSetting(ctx, p.legacyKey)
	}
	var saved map[string]playbackWatermark
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		return "", err
	}
	var earliest int64
	for name, scope := range p.routes {
		mark, ok := saved[name]
		if !ok || scope != mark.Scope {
			return "", nil
		}
		if earliest == 0 || mark.Until < earliest {
			earliest = mark.Until
		}
	}
	if earliest == 0 {
		return "", nil
	}
	return strconv.FormatInt(earliest, 10), nil
}

func (p playbackCheckpoints) save(ctx context.Context, db *database.DB, until int64) error {
	marks := map[string]playbackWatermark{}
	for name, scope := range p.routes {
		marks[name] = playbackWatermark{Scope: scope, Until: until}
	}
	encoded, err := json.Marshal(marks)
	if err != nil {
		return err
	}
	// Keep the legacy aggregate for diagnostics and older deployments. A new
	// destination must never inherit an existing destination's watermark.
	tx, err := db.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const save = `INSERT INTO system_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)
        ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`
	result, err := tx.ExecContext(ctx, save+" WHERE CAST(excluded.value AS INTEGER)>=CAST(system_settings.value AS INTEGER)", p.legacyKey, strconv.FormatInt(until, 10))
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		return nil
	}
	if _, err = tx.ExecContext(ctx, save, p.legacyKey+"_destinations", string(encoded)); err != nil {
		return fmt.Errorf("save playback destinations: %w", err)
	}
	return tx.Commit()
}
