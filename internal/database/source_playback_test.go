package database_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
)

func TestSourcePlaybackPollWebhookHistoryShareOneDurableOccurrence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source-playback.db")
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 19, 22, 0, 0, 0, time.UTC)
	ctx := context.Background()
	first, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "session-a", at, 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	poll, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "session-a", at.Add(5*time.Minute), 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	finish := at.Add(6 * time.Minute)
	webhook, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "", finish, finish.Unix(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	history, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "", finish, finish.Unix(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, observation := range []struct {
		key string
		at  *time.Time
	}{
		{poll.SourceKey, poll.WatchedAt}, {webhook.SourceKey, webhook.WatchedAt}, {history.SourceKey, history.WatchedAt},
	} {
		if observation.key != first.SourceKey || observation.at == nil || !observation.at.Equal(at) {
			t.Fatalf("same playback changed identity or date after restart: %+v", observation)
		}
	}
	// A genuinely later playback of the same episode is a separate occurrence.
	rewatch, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "session-b", at.Add(2*time.Hour), 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rewatch.SourceKey == first.SourceKey {
		t.Fatal("a later session was collapsed into the prior viewing")
	}
}

func TestSourcePlaybackCompletionBeforeFirstPollDoesNotDuplicate(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "completion-first.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 19, 20, 0, 0, 0, time.UTC)
	completed, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "", at, at.Unix(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	poll, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "connection", "episode", "session", at.Add(time.Minute), at.Unix(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if poll.SourceKey != completed.SourceKey || !poll.WatchedAt.Equal(*completed.WatchedAt) {
		t.Fatal("a still-active completed session became another playback")
	}
	other, err := db.ObserveSourcePlayback(ctx, "plex", "viewer", "another-connection", "episode", "session", at, at.Unix(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if other.SourceKey == completed.SourceKey {
		t.Fatal("different server connections shared an occurrence")
	}
}

func TestJellyfinPlayCountIdentitySurvivesDelayedNotifications(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "jellyfin-delayed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 19, 20, 0, 0, 0, time.UTC)
	first, err := db.ObserveSourcePlayback(ctx, "jellyfin", "viewer", "connection", "episode", "play-count:3", at, 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	later, err := db.ObserveSourcePlayback(ctx, "jellyfin", "viewer", "connection", "episode", "play-count:3", at.Add(48*time.Hour), 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if later.SourceKey != first.SourceKey || !later.WatchedAt.Equal(*first.WatchedAt) {
		t.Fatal("a delayed watch-state notification became another viewing")
	}
}
