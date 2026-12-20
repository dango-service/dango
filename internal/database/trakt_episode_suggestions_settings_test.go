package database_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestTraktEpisodeSuggestionsMigrationAndPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "episode-suggestions.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	user := &model.User{ID: "suggestions-user", Username: "suggestions-user", Role: "admin", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	settings, err := db.GetSyncSettings(ctx, user.ID)
	if err != nil || settings == nil || settings.TraktEpisodeSuggestions {
		t.Fatalf("new users must default to opt-out: %+v, %v", settings, err)
	}
	settings.AutoComplete = false
	settings.AutoRewatch = false
	settings.AutoResumeAbandoned = false
	settings.AllowRollback = true
	settings.MirrorSeriesInAnime = true
	settings.BackfillPreviousEpisodes = true
	if err := db.UpsertSyncSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	// Recreate the preceding schema, including a pre-existing settings row.
	if _, err := db.SQLDB().ExecContext(ctx, `ALTER TABLE user_sync_settings DROP COLUMN trakt_episode_suggestions`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, err = db.GetSyncSettings(ctx, user.ID)
	if err != nil || settings == nil || settings.TraktEpisodeSuggestions {
		t.Fatalf("legacy users must remain opted out after migration: %+v, %v", settings, err)
	}
	if settings.AutoComplete || settings.AutoRewatch || settings.AutoResumeAbandoned || !settings.AllowRollback || !settings.MirrorSeriesInAnime || !settings.BackfillPreviousEpisodes {
		t.Fatalf("migration reset existing sync options: %+v", settings)
	}
	for _, enabled := range []bool{true, false} {
		settings.TraktEpisodeSuggestions = enabled
		if err := db.UpsertSyncSettings(ctx, settings); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = database.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		settings, err = db.GetSyncSettings(ctx, user.ID)
		if err != nil || settings == nil || settings.TraktEpisodeSuggestions != enabled {
			t.Fatalf("enabled=%t did not survive restart: %+v, %v", enabled, settings, err)
		}
		if settings.AutoComplete || !settings.BackfillPreviousEpisodes {
			t.Fatalf("suggestion toggle reset other settings: %+v", settings)
		}
	}
}
