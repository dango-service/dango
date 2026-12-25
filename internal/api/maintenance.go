package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

const maintenanceSettingsPrefix = "sync_maintenance_"
const mappingRefreshSettingsKey = "mapping_refresh_schedule"

type syncMaintenanceSettings struct {
	CompletedRetention  string `json:"completed_retention"`
	DeadRetention       string `json:"dead_retention"`
	BackupRetentionDays int    `json:"backup_retention_days"`
}

type mappingRefreshSettings struct {
	Schedule string `json:"rebuild_schedule"`
	AnimeURL string `json:"anime_mappings_url"`
	MangaURL string `json:"manga_mappings_url"`
}

func defaultSyncMaintenanceSettings() syncMaintenanceSettings {
	return syncMaintenanceSettings{CompletedRetention: "720h", DeadRetention: "720h", BackupRetentionDays: 30}
}

func defaultMappingRefreshSettings() mappingRefreshSettings {
	return mappingRefreshSettings{
		Schedule: "0 4 * * 0",
		AnimeURL: mappings.DefaultAnimeMappingURL,
		MangaURL: mappings.DefaultMangaMappingURL,
	}
}

func (s *Server) loadSyncMaintenanceSettings(ctx context.Context, userID string) syncMaintenanceSettings {
	settings := defaultSyncMaintenanceSettings()
	raw, err := s.db.GetSetting(ctx, maintenanceSettingsPrefix+userID)
	if err != nil || raw == "" {
		return settings
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return defaultSyncMaintenanceSettings()
	}
	if _, err := parseRetentionDuration(settings.CompletedRetention); err != nil {
		settings.CompletedRetention = "720h"
	}
	if _, err := parseRetentionDuration(settings.DeadRetention); err != nil {
		settings.DeadRetention = "720h"
	}
	if settings.BackupRetentionDays < 0 || settings.BackupRetentionDays > 3650 {
		settings.BackupRetentionDays = 30
	}
	return settings
}

func (s *Server) loadMappingRefreshSettings(ctx context.Context) mappingRefreshSettings {
	settings := defaultMappingRefreshSettings()
	raw, err := s.db.GetSetting(ctx, mappingRefreshSettingsKey)
	if err != nil || raw == "" {
		return settings
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return defaultMappingRefreshSettings()
	}
	if _, err := parseCronSchedule(settings.Schedule); err != nil {
		settings.Schedule = "0 4 * * 0"
	}
	if !validHTTPURL(settings.AnimeURL) {
		settings.AnimeURL = mappings.DefaultAnimeMappingURL
	}
	if !validHTTPURL(settings.MangaURL) {
		settings.MangaURL = mappings.DefaultMangaMappingURL
	}
	settings.MangaURL = mappings.NormalizeSourceURL("manga", settings.MangaURL)
	return settings
}

func parseRetentionDuration(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "0" {
		return 0, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < 0 || duration > 10*365*24*time.Hour {
		return 0, fmt.Errorf("retention must be 0 or a duration up to 10 years")
	}
	return duration, nil
}

func validHTTPURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != "" && parsed.User == nil
}

type cronField struct {
	values   map[int]bool
	wildcard bool
}

type cronSchedule struct {
	minute, hour, day, month, weekday cronField
}

func parseCronSchedule(expression string) (cronSchedule, error) {
	expression = strings.TrimSpace(expression)
	switch expression {
	case "@hourly":
		expression = "0 * * * *"
	case "@daily", "@midnight":
		expression = "0 0 * * *"
	case "@weekly":
		expression = "0 0 * * 0"
	case "@monthly":
		expression = "0 0 1 * *"
	}
	parts := strings.Fields(expression)
	if len(parts) != 5 {
		return cronSchedule{}, errors.New("cron schedule must contain five fields")
	}
	limits := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	fields := make([]cronField, 5)
	for i, part := range parts {
		field, err := parseCronField(part, limits[i][0], limits[i][1])
		if err != nil {
			return cronSchedule{}, fmt.Errorf("cron field %d: %w", i+1, err)
		}
		fields[i] = field
	}
	// Cron treats day-of-month and day-of-week as an OR when both are explicit.
	if fields[4].values[7] {
		fields[4].values[0] = true
	}
	return cronSchedule{minute: fields[0], hour: fields[1], day: fields[2], month: fields[3], weekday: fields[4]}, nil
}

func parseCronField(input string, min, max int) (cronField, error) {
	field := cronField{values: make(map[int]bool), wildcard: input == "*"}
	for _, item := range strings.Split(input, ",") {
		base, stepText, hasStep := strings.Cut(item, "/")
		step := 1
		if hasStep {
			parsed, err := strconv.Atoi(stepText)
			if err != nil || parsed < 1 {
				return field, errors.New("step must be a positive integer")
			}
			step = parsed
		}
		start, end := min, max
		switch {
		case base == "*":
		case strings.Contains(base, "-"):
			startText, endText, _ := strings.Cut(base, "-")
			var err error
			start, err = strconv.Atoi(startText)
			if err != nil {
				return field, errors.New("invalid range start")
			}
			end, err = strconv.Atoi(endText)
			if err != nil || start > end {
				return field, errors.New("invalid range end")
			}
		default:
			value, err := strconv.Atoi(base)
			if err != nil || value < min || value > max {
				return field, fmt.Errorf("value must be between %d and %d", min, max)
			}
			start = value
			if hasStep {
				end = max
			} else {
				end = value
			}
		}
		if start < min || end > max {
			return field, fmt.Errorf("range must be between %d and %d", min, max)
		}
		for value := start; value <= end; value += step {
			field.values[value] = true
		}
	}
	if len(field.values) == 0 {
		return field, errors.New("field selects no values")
	}
	return field, nil
}

func (c cronSchedule) matches(at time.Time) bool {
	minuteOK := c.minute.values[at.Minute()]
	hourOK := c.hour.values[at.Hour()]
	monthOK := c.month.values[int(at.Month())]
	dayOK := c.day.values[at.Day()]
	weekday := int(at.Weekday())
	weekdayOK := c.weekday.values[weekday]
	if !c.day.wildcard && !c.weekday.wildcard {
		return minuteOK && hourOK && monthOK && (dayOK || weekdayOK)
	}
	return minuteOK && hourOK && monthOK && dayOK && weekdayOK
}

type libraryListSnapshot struct {
	Version   int                   `json:"version"`
	CreatedAt time.Time             `json:"created_at"`
	UserID    string                `json:"user_id"`
	Username  string                `json:"username"`
	Items     []*model.LibraryEntry `json:"items"`
}

func (s *Server) writeLibrarySnapshot(ctx context.Context, user *model.User) error {
	if user == nil || user.ID == "" {
		return errors.New("cannot snapshot an empty user")
	}
	all := make([]*model.LibraryEntry, 0)
	for offset := 0; ; offset += 100 {
		items, total, err := s.db.GetLibraryEntries(ctx, database.LibraryFilter{UserID: user.ID, MediaType: "all", Status: "ALL", SortBy: "title_asc", Limit: 100, Offset: offset})
		if err != nil {
			return fmt.Errorf("load library entries: %w", err)
		}
		all = append(all, items...)
		if len(all) >= total || len(items) == 0 {
			break
		}
	}
	now := time.Now().UTC()
	snapshot := libraryListSnapshot{Version: 1, CreatedAt: now, UserID: user.ID, Username: user.Username, Items: all}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("encode library snapshot: %w", err)
	}
	dir := filepath.Join(s.cfg.DataDir, "backups", "lists", filepath.Base(user.ID))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create library snapshot directory: %w", err)
	}
	name := now.Format("20060102T150405.000000000Z") + ".json"
	path := filepath.Join(dir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write library snapshot: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("finalize library snapshot: %w", err)
	}
	return nil
}

func (s *Server) pruneLibrarySnapshots(userID string, retentionDays int, now time.Time) (int, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	dir := filepath.Join(s.cfg.DataDir, "backups", "lists", filepath.Base(userID))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

type scheduledUserState struct {
	pollEvery, fullEvery time.Duration
	nextPoll, nextFull   time.Time
	nextWatchlist        time.Time
}

func (s *Server) StartBackgroundTasks(ctx context.Context) {
	s.backgroundOnce.Do(func() {
		s.backgroundWG.Add(1)
		go func() {
			defer s.backgroundWG.Done()
			s.runBackgroundTasks(ctx)
		}()
	})
}

func (s *Server) PrepareReadingMappings(ctx context.Context) error {
	settings := s.loadMappingRefreshSettings(ctx)
	return s.mappingsSvc.EnsureReadingDataset(ctx, settings.MangaURL)
}

func (s *Server) StopBackgroundTasks() {
	s.backgroundWG.Wait()
	s.backgroundTasksWG.Wait()
}

func (s *Server) runBackgroundTasks(ctx context.Context) {
	s.recoverCatalogAnimeReviews(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	states := make(map[string]scheduledUserState)
	running := &sync.Map{}
	var lastMaintenance time.Time
	var lastMappingMinute string

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if _, failures := s.resumePendingReviewDecisions(ctx, "", false); len(failures) > 0 {
				s.Log("ERROR", fmt.Sprintf("[OUTBOX] resume approved reviews: %v", failures))
			}
			users, err := s.db.GetAllUsers(ctx)
			if err != nil {
				s.Log("ERROR", fmt.Sprintf("scheduled sync: load users: %v", err))
				continue
			}
			active := make(map[string]bool, len(users))
			for i := range users {
				user := &users[i]
				if !user.Enabled {
					continue
				}
				active[user.ID] = true
				triggers := s.loadSyncTriggerSettings(ctx, user.ID)
				state := states[user.ID]
				pollEvery := time.Duration(triggers.PollInterval) * time.Second
				fullEvery := time.Duration(triggers.ScanInterval) * time.Second
				rules, rulesErr := s.db.GetSyncRules(ctx, user.ID)
				watchlistOnly := rulesErr == nil && rules.WatchlistSync != nil && *rules.WatchlistSync && !containsString(triggers.ScanModes, "poll")
				if !watchlistOnly {
					state.nextWatchlist = time.Time{}
				} else if state.nextWatchlist.IsZero() || !now.Before(state.nextWatchlist) {
					state.nextWatchlist = now.Add(pollEvery)
					s.launchScheduledWatchlist(ctx, user, running)
				}
				if state.pollEvery != pollEvery {
					state.pollEvery, state.nextPoll = pollEvery, now.Add(pollEvery)
				}
				if state.fullEvery != fullEvery {
					state.fullEvery, state.nextFull = fullEvery, now.Add(fullEvery)
				}
				if !containsString(triggers.ScanModes, "poll") {
					state.nextPoll = time.Time{}
				} else if state.nextPoll.IsZero() {
					state.nextPoll = now.Add(pollEvery)
				} else if !now.Before(state.nextPoll) {
					state.nextPoll = now.Add(pollEvery)
					s.launchScheduledScan(ctx, user, "poll", running)
				}
				if !containsString(triggers.ScanModes, "periodic") {
					state.nextFull = time.Time{}
				} else if state.nextFull.IsZero() {
					state.nextFull = now.Add(fullEvery)
				} else if !now.Before(state.nextFull) {
					state.nextFull = now.Add(fullEvery)
					s.launchScheduledScan(ctx, user, "periodic", running)
				}
				states[user.ID] = state
			}
			for userID := range states {
				if !active[userID] {
					delete(states, userID)
				}
			}

			if lastMaintenance.IsZero() || now.Sub(lastMaintenance) >= time.Hour {
				s.runRetentionMaintenance(ctx, users, now)
				lastMaintenance = now
			}
			minute := now.Format("2006-01-02 15:04")
			if minute != lastMappingMinute {
				lastMappingMinute = minute
				s.runMappingRefreshIfDue(ctx, users, now)
			}
		}
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func (s *Server) launchScheduledScan(ctx context.Context, user *model.User, kind string, running *sync.Map) {
	key := user.ID + ":" + kind
	if _, loaded := running.LoadOrStore(key, struct{}{}); loaded {
		s.Log("WARN", fmt.Sprintf("scheduled %s scan skipped for %q because the previous run is still active", kind, user.Username))
		return
	}
	s.backgroundTasksWG.Add(1)
	userCopy := *user
	go func() {
		defer s.backgroundTasksWG.Done()
		defer running.Delete(key)
		sources := []string{""}
		if conns, err := s.db.GetConnectionsByUserID(ctx, userCopy.ID); err == nil {
			reg := s.ProviderRegistry()
			seen := make(map[string]struct{})
			var activeSources []string
			for _, conn := range conns {
				if !conn.IsActive {
					continue
				}
				src := strings.ToLower(strings.TrimSpace(conn.ServerType))
				if reg != nil {
					if libMod, ok := reg.GetLibrary(src); ok {
						src = libMod.Describe().ID
					} else if src != "plex" && src != "jellyfin" {
						continue
					}
				}
				if _, dup := seen[src]; !dup {
					seen[src] = struct{}{}
					activeSources = append(activeSources, src)
				}
			}
			if len(activeSources) > 1 || (len(activeSources) == 1 && activeSources[0] != "plex" && activeSources[0] != "jellyfin") {
				sources = activeSources
			}
		}
		for _, source := range sources {
			scanCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			request := httptest.NewRequest(http.MethodPost, "http://dango.internal/scheduled-scan", nil)
			request = request.WithContext(WithScanTrigger(withUser(scanCtx, &userCopy), TriggerScheduled))
			query := request.URL.Query()
			if source != "" {
				query.Set("source", source)
			}
			query.Set("scheduled", "true")
			if kind == "poll" {
				query.Set("poll", "true")
			}
			request.URL.RawQuery = query.Encode()
			response := httptest.NewRecorder()
			if kind == "poll" {
				s.handleSyncPollScan(response, request)
			} else {
				s.runSyncFullScan(response, request, true)
			}
			cancel()
			if response.Code >= http.StatusBadRequest {
				if response.Code == http.StatusTooManyRequests && source == "silo" {
					var detail struct {
						Error          string `json:"error"`
						CooldownActive bool   `json:"cooldown_active"`
					}
					if json.Unmarshal(response.Body.Bytes(), &detail) == nil && detail.Error != "" {
						level := "WARN"
						if detail.CooldownActive {
							level = "DEBUG"
						}
						s.Log(level, "SCAN", fmt.Sprintf("scheduled %s scan for %q (%s) deferred: %s", kind, userCopy.Username, source, detail.Error))
						continue
					}
				}
				s.Log("WARN", "SCAN", fmt.Sprintf("scheduled %s scan for %q (%s) returned HTTP %d: %s", kind, userCopy.Username, source, response.Code, strings.TrimSpace(response.Body.String())))
				continue
			}
		}
	}()
}

func (s *Server) runRetentionMaintenance(ctx context.Context, users []model.User, now time.Time) {
	if prunedSessions, err := s.db.PruneExpiredSessions(ctx, now); err != nil {
		s.Log("ERROR", fmt.Sprintf("expired session cleanup: %v", err))
	} else if prunedSessions > 0 {
		s.Log("INFO", fmt.Sprintf("retention pruned %d expired web sessions", prunedSessions))
	}
	for _, user := range users {
		if !user.Enabled {
			continue
		}
		settings := s.loadSyncMaintenanceSettings(ctx, user.ID)
		completedRetention, _ := parseRetentionDuration(settings.CompletedRetention)
		deadRetention, _ := parseRetentionDuration(settings.DeadRetention)
		if completedRetention > 0 {
			deleted, err := s.outboxRepo.PruneByStatus(ctx, user.ID, "completed", now.Add(-completedRetention))
			if err != nil {
				s.Log("ERROR", fmt.Sprintf("completed-event retention for %q: %v", user.Username, err))
			} else if deleted > 0 {
				s.Log("INFO", fmt.Sprintf("retention pruned %d completed events for %q", deleted, user.Username))
			}
		}
		if deadRetention > 0 {
			deleted, err := s.outboxRepo.PruneByStatus(ctx, user.ID, "dead", now.Add(-deadRetention))
			if err != nil {
				s.Log("ERROR", fmt.Sprintf("dead-letter retention for %q: %v", user.Username, err))
			} else if deleted > 0 {
				s.Log("INFO", fmt.Sprintf("retention pruned %d dead-letter events for %q", deleted, user.Username))
			}
		}
		deleted, err := s.pruneLibrarySnapshots(user.ID, settings.BackupRetentionDays, now)
		if err != nil {
			s.Log("ERROR", fmt.Sprintf("list snapshot retention for %q: %v", user.Username, err))
		} else if deleted > 0 {
			s.Log("INFO", fmt.Sprintf("retention pruned %d library snapshots for %q", deleted, user.Username))
		}
	}
}

func (s *Server) runMappingRefreshIfDue(ctx context.Context, users []model.User, now time.Time) {
	var admin *model.User
	for i := range users {
		if users[i].Enabled && users[i].Role == "admin" {
			admin = &users[i]
			break
		}
	}
	if admin == nil || s.mappingsSvc == nil {
		return
	}
	settings := s.loadMappingRefreshSettings(ctx)
	cron, err := parseCronSchedule(settings.Schedule)
	if err != nil {
		s.Log("WARN", fmt.Sprintf("invalid mapping rebuild schedule %q: %v", settings.Schedule, err))
		return
	}
	if !cron.matches(now) {
		return
	}
	if !s.mappingRefreshRunning.CompareAndSwap(false, true) {
		return
	}
	s.backgroundTasksWG.Add(1)
	go func() {
		defer s.backgroundTasksWG.Done()
		defer s.mappingRefreshRunning.Store(false)
		for _, dataset := range []struct{ name, source string }{{"anime", settings.AnimeURL}, {"manga", settings.MangaURL}} {
			if ctx.Err() != nil {
				return
			}
			if err := s.mappingsSvc.Rebuild(ctx, dataset.source, dataset.name); err != nil {
				s.Log("ERROR", fmt.Sprintf("scheduled %s mapping rebuild failed: %v", dataset.name, err))
			} else {
				s.Log("INFO", fmt.Sprintf("scheduled %s mapping rebuild completed (%d indexed entries)", dataset.name, s.mappingsSvc.Count()))
				if dataset.name == "anime" {
					s.recoverCatalogAnimeReviews(ctx)
				}
			}
		}
	}()
}
