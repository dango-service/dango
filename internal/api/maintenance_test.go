package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

func TestParseCronSchedule(t *testing.T) {
	tests := []struct {
		name string
		cron string
		at   time.Time
		want bool
	}{
		{"weekly schedule matches Sunday", "0 4 * * 0", time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC), true},
		{"weekday does not match Sunday", "0 4 * * 1-5", time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC), false},
		{"step schedule matches", "*/15 * * * *", time.Date(2026, 11, 14, 12, 30, 0, 0, time.UTC), true},
		{"day and weekday use cron OR", "0 0 13 * 1", time.Date(2026, 4, 13, 0, 0, 0, 0, time.UTC), true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cron, err := parseCronSchedule(test.cron)
			if err != nil {
				t.Fatal(err)
			}
			if got := cron.matches(test.at); got != test.want {
				t.Fatalf("matches(%s) = %t; want %t", test.at, got, test.want)
			}
		})
	}
	if _, err := parseCronSchedule("0 4 * *"); err == nil {
		t.Fatal("expected invalid cron schedule to be rejected")
	}
}

func TestPruneLibrarySnapshots(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	dir := filepath.Join(server.cfg.DataDir, "backups", "lists", user.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "old.json")
	newer := filepath.Join(dir, "new.json")
	for _, path := range []string{old, newer} {
		if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	if err := os.Chtimes(old, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	removed, err := server.pruneLibrarySnapshots(user.ID, 1, now)
	if err != nil || removed != 1 {
		t.Fatalf("prune removed %d snapshots, err=%v; want 1", removed, err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("new snapshot should remain: %v", err)
	}
	removed, err = server.pruneLibrarySnapshots(user.ID, 0, now)
	if err != nil || removed != 0 {
		t.Fatalf("zero retention removed %d snapshots, err=%v; want keep all", removed, err)
	}
}

func TestSyncOptionsPersistMaintenanceAndMappingSchedule(t *testing.T) {
	server, db, _, sessionToken := setupTestServer(t)
	defer db.Close()
	payload := `{"scan_modes":["webhook","poll","periodic"],"poll_interval":45,"scan_interval":3600,"completed_retention":"0","dead_retention":"72h","backup_retention_days":0,"rebuild_schedule":"*/30 * * * *","anime_mappings_url":"https://example.test/anime.json","manga_mappings_url":"https://example.test/manga.json"}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/sync-options", strings.NewReader(payload))
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("save sync settings: status=%d body=%s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/api/v1/integrations/sync-options", nil)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	response = httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("load sync settings: status=%d body=%s", response.Code, response.Body.String())
	}
	var saved map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"completed_retention":   "0",
		"dead_retention":        "72h",
		"backup_retention_days": float64(0),
		"rebuild_schedule":      "*/30 * * * *",
		"anime_mappings_url":    "https://example.test/anime.json",
		"manga_mappings_url":    "https://example.test/manga.json",
	} {
		if saved[key] != want {
			t.Errorf("saved[%q] = %v; want %v", key, saved[key], want)
		}
	}
}

func TestSavedLegacyMangaURLUsesCurrentRelease(t *testing.T) {
	server, db, _, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	const saved = `{"manga_mappings_url":"https://github.com/dango-service/community-mapping/releases/download/v1.0.0/mapping.lean.json"}`
	if err := db.SetSetting(ctx, mappingRefreshSettingsKey, saved); err != nil {
		t.Fatal(err)
	}
	if got := server.loadMappingRefreshSettings(ctx).MangaURL; got != mappings.DefaultMangaMappingURL {
		t.Fatalf("effective manga mapping URL = %q, want %q", got, mappings.DefaultMangaMappingURL)
	}
}

func TestScheduledMappingRefreshRebuildsAnimeAndManga(t *testing.T) {
	requested := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer upstream.Close()

	server, db, admin, _ := setupTestServer(t)
	defer db.Close()
	server.mappingsSvc = mappings.NewService(server.cfg.DataDir, nil)
	settings, _ := json.Marshal(mappingRefreshSettings{
		Schedule: "* * * * *",
		AnimeURL: upstream.URL + "/anime",
		MangaURL: upstream.URL + "/manga",
	})
	if err := db.SetSetting(context.Background(), mappingRefreshSettingsKey, string(settings)); err != nil {
		t.Fatal(err)
	}
	server.runMappingRefreshIfDue(context.Background(), []model.User{*admin}, time.Now().UTC().Truncate(time.Minute))
	for _, want := range []string{"/anime", "/manga"} {
		select {
		case got := <-requested:
			if got != want {
				t.Fatalf("mapping source requested at %q; want %q", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s mapping rebuild", want)
		}
	}
}
