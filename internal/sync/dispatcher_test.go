package sync

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestMultiDispatcher_Routing(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901")
	dbPath := filepath.Join(t.TempDir(), "multi_dispatcher_test.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()

	// Seed user
	user := &model.User{
		ID:           "user-multi-1",
		Username:     "multi_fan",
		PasswordHash: "secret",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	dispatcher := NewMultiDispatcher(db, encKey, http.DefaultClient, nil, nil, nil, nil)

	t.Run("Nil item returns nil", func(t *testing.T) {
		if err := dispatcher.Dispatch(ctx, nil); err != nil {
			t.Errorf("expected nil error for nil item, got %v", err)
		}
	})

	t.Run("Unrecognized tracker returns error", func(t *testing.T) {
		item := &model.OutboxItem{
			ID:      "item-unknown",
			Tracker: "unknown_tracker",
		}
		if err := dispatcher.Dispatch(ctx, item); err == nil {
			t.Error("expected error for unknown tracker, got nil")
		}
	})

	t.Run("Missing credentials returns error", func(t *testing.T) {
		trackers := []string{"kitsu", "anilist", "myanimelist", "trakt", "simkl"}
		for _, trk := range trackers {
			item := &model.OutboxItem{
				ID:      "item-" + trk,
				UserID:  user.ID,
				Tracker: trk,
			}
			if err := dispatcher.Dispatch(ctx, item); err == nil {
				t.Errorf("expected error for missing %s credentials, got nil", trk)
			}
		}
	})
}
