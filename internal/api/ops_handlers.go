package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

// ============================================================================
// Daemon Status & Operations
// ============================================================================

// Linux reports resident pages for this process independently of the Go heap.
func residentMemoryMiB() *float64 {
	if runtime.GOOS != "linux" {
		return nil
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return nil
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return nil
	}
	mib := float64(pages) * float64(os.Getpagesize()) / (1024 * 1024)
	return &mib
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	allocMiB := fmt.Sprintf("%.1f", float64(mem.Alloc)/(1024*1024))
	sysMiB := fmt.Sprintf("%.1f", float64(mem.Sys)/(1024*1024))

	metrics := map[string]int{
		"total_scrobbles": 0,
		"pending":         0,
		"processing":      0,
		"completed":       0,
		"failed":          0,
		"dead":            0,
	}

	profileStats := make(map[string]int)
	hasPlex, hasJellyfin, hasSilo := false, false, false
	if u != nil {
		if m, err := s.db.GetOutboxMetrics(r.Context(), u.ID); err == nil {
			metrics = m
			profileStats["pending"] = m["pending"]
			profileStats["processing"] = m["processing"]
		}
		if conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID); err == nil {
			count := 0
			for _, c := range conns {
				if c.IsActive {
					count++
				}
				if c.ServerType == "plex" && c.IsActive {
					hasPlex = true
				}
				if c.ServerType == "silo" && c.IsActive {
					hasSilo = true
				}
				if c.ServerType == "jellyfin" && c.IsActive {
					hasJellyfin = true
				}
			}
			profileStats["active_servers"] = count
		}
	}

	resp := map[string]any{
		"status":              "online",
		"version":             s.currentVersionString(),
		"sync_paused":         s.isPaused.Load(),
		"dry_run":             s.isDryRun.Load(),
		"plex_configured":     hasPlex,
		"jellyfin_configured": hasJellyfin,
		"silo_configured":     hasSilo,
		"current_user":        u,
		"metrics":             metrics,
		"profile_stats":       profileStats,
		"system_ram": map[string]any{
			"alloc_mib":    allocMiB,
			"resident_mib": residentMemoryMiB(),
			"sys_mib":      sysMiB,
		},
	}

	writeJSON(w, http.StatusOK, resp)
}

// ============================================================================
// Manual Overrides Handlers
// ============================================================================

func (s *Server) handleOverrides(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	items, err := s.db.GetOverrides(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load overrides")
		return
	}
	if items == nil {
		items = []model.OverrideRule{}
	}
	for i := range items {
		if title, lookupErr := s.db.GetOverrideSourceTitle(r.Context(), items[i]); lookupErr == nil {
			items[i].SourceTitle = title
		}
		if items[i].SourceTitle == "" && s.mappingsSvc != nil {
			var mapped *mappings.Entry
			var scope struct {
				MediaType    string `json:"media_type"`
				SourceSeason *int   `json:"source_season"`
			}
			_ = json.Unmarshal([]byte(items[i].SourceScope), &scope)
			switch items[i].SourceProvider {
			case "tvdb", "tvdb_show":
				if scope.SourceSeason != nil {
					mapped = s.mappingsSvc.FindByTVDB(items[i].SourceID, *scope.SourceSeason)
				} else {
					mapped = s.mappingsSvc.FindByTVDB(items[i].SourceID, 1)
				}
			case "tmdb", "tmdb_show":
				if scope.SourceSeason != nil {
					mapped = s.mappingsSvc.FindByTMDB(items[i].SourceID, *scope.SourceSeason)
				} else {
					mapped = s.mappingsSvc.FindByTMDB(items[i].SourceID, 1)
				}
			case "anilist":
				if id, parseErr := strconv.Atoi(items[i].SourceID); parseErr == nil {
					if scope.MediaType != "" {
						mapped = s.mappingsSvc.FindByAniListForType(id, scope.MediaType)
					} else {
						mapped = s.mappingsSvc.FindByAniList(id)
					}
				}
			case "mal", "myanimelist":
				if id, parseErr := strconv.Atoi(items[i].SourceID); parseErr == nil {
					if scope.MediaType != "" {
						mapped = s.mappingsSvc.FindByMALForType(id, scope.MediaType)
					} else {
						mapped = s.mappingsSvc.FindByMAL(id)
					}
				}
			}
			if mapped != nil {
				items[i].SourceTitle = mapped.Title
			}
		}
	}
	writeJSON(w, http.StatusOK, items)
}

// ============================================================================
// Formatting & Scoping Helpers
// ============================================================================

func resolveUserScope(u *model.User, r *http.Request) string {
	if u == nil {
		return ""
	}
	if u.Role == "admin" {
		userParam := strings.TrimSpace(r.URL.Query().Get("user"))
		if userParam == "" || userParam == "all" {
			return ""
		}
		if strings.EqualFold(userParam, "me") || strings.EqualFold(userParam, "current") {
			return u.ID
		}
		return userParam
	}
	return u.ID
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	if s.logBuf == nil {
		writeJSON(w, http.StatusOK, []LogEntry{})
		return
	}

	lvl := r.URL.Query().Get("level")
	mod := r.URL.Query().Get("module")
	if lvl != "" || mod != "" {
		writeJSON(w, http.StatusOK, s.logBuf.GetFiltered(lvl, mod))
		return
	}

	writeJSON(w, http.StatusOK, s.logBuf.GetAll())
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !(s.cfg != nil && s.cfg.DevMode) && AuthKindFromContext(r.Context()) == authKindAPIToken {
		writeError(w, http.StatusForbidden, "API tokens cannot access live logs")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "Streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Send initial comment to flush headers immediately through proxies.
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	if s.logBuf == nil {
		return
	}
	ch, unsubscribe := s.logBuf.Subscribe()
	defer unsubscribe()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case entry, ok := <-ch:
			if !ok {
				return
			}
			payload, err := json.Marshal(entry)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: log\ndata: %s\n\n", payload); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync matching settings")
		return
	}

	settings, err := s.db.GetSyncSettings(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Failed to load sync settings")
		return
	}
	settings.AllowRollback, settings.MirrorSeriesInAnime = false, false
	// JSON is valid YAML 1.2. This is an honest diagnostic export, not a file
	// that the environment/flag based daemon pretends to load at startup.
	encoded, err := json.MarshalIndent(map[string]any{
		"kind": "dango-settings-diagnostic", "import_supported": false,
		"server":   map[string]any{"port": s.cfg.Port, "data_dir": s.cfg.DataDir, "debug": s.cfg.Debug, "dev_mode": s.cfg.DevMode},
		"database": map[string]any{"engine": "sqlite-wal", "path": s.cfg.DBPath},
		"sync":     settings, "rules": rules, "dry_run": s.isDryRun.Load(),
		"triggers":  s.loadSyncTriggerSettings(r.Context(), u.ID),
		"retention": s.loadSyncMaintenanceSettings(r.Context(), u.ID),
		"mappings":  s.loadMappingRefreshSettings(r.Context()),
	}, "", "  ")
	if err != nil {
		writeError(w, 500, "Failed to encode settings export")
		return
	}
	yamlConfig := "# Diagnostic snapshot; configure Dango through Settings and environment variables.\n" + string(encoded) + "\n"

	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(yamlConfig))
}
