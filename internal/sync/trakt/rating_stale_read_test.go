package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gotrakt "github.com/dango-service/go-trakt"
)

// Trakt's ratings list can lag behind an accepted write. A retry of the same
// event must not mistake its own earlier write for a no-op, which would mark
// the event superseded and make its Undo unavailable.
func TestTraktRatingRetryAfterStaleVerificationKeepsEventUndoable(t *testing.T) {
	previousDelay := ratingVerifyDelay
	ratingVerifyDelay = 0
	defer func() { ratingVerifyDelay = previousDelay }()

	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	userID := "trakt-retry-user"
	if err := db.CreateUser(ctx, &model.User{ID: userID, Username: userID, Enabled: true, Role: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingPolicySetting(ctx, userID, model.RatingPolicySetting{Scope: "global", Policy: model.RatingPolicy{Overwrite: "unrated"}}); err != nil {
		t.Fatal(err)
	}
	entry := &model.LibraryEntry{UserID: userID, MediaType: "anime", Title: "Audit Stale Read"}
	if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	item := &model.OutboxItem{ID: "rating", UserID: userID, Tracker: "trakt", MediaType: "rate_anime", MediaItemID: "trakt:123", TargetMediaID: "trakt:123", IdempotencyKey: "library-rating:retry"}
	if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingChange(ctx, item.ID, 8, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryRatingEdit(ctx, item.ID, "group", entry.ID, nil); err != nil {
		t.Fatal(err)
	}
	score, staleReads, writes := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			entries := []any{}
			if score > 0 && staleReads == 0 {
				entries = append(entries, map[string]any{"rating": score, "show": map[string]any{"ids": map[string]int{"trakt": 123}}})
			}
			if staleReads > 0 {
				staleReads--
			}
			_ = json.NewEncoder(w).Encode(entries)
			return
		}
		writes++
		score, staleReads = 8, 3
		_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"shows": 1}})
	}))
	defer server.Close()
	client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(server.URL), gotrakt.WithHTTPClient(server.Client()))
	dispatcher := &Dispatcher{db: db}

	if err := dispatcher.dispatchRating(ctx, client, item); err == nil {
		t.Fatal("persistently stale verification must fail the attempt")
	}
	if err := dispatcher.dispatchRating(ctx, client, item); err != nil {
		if errors.Is(err, outbox.ErrSuperseded) {
			t.Fatal("retry treated this event's own write as a no-op")
		}
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("retry must not write again: writes=%d", writes)
	}
	snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
	if err != nil || snapshot == nil || snapshot.Before.Score == nil || *snapshot.Before.Score != 0 || snapshot.After.Score == nil || *snapshot.After.Score != 8 {
		t.Fatalf("original undo snapshot was not preserved: %+v %v", snapshot, err)
	}
}

// A brief lag is absorbed by re-reading before the attempt fails.
func TestTraktRatingVerificationToleratesBriefLag(t *testing.T) {
	previousDelay := ratingVerifyDelay
	ratingVerifyDelay = 0
	defer func() { ratingVerifyDelay = previousDelay }()

	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	item := &model.OutboxItem{ID: "rating", MediaType: "rate_show", TargetMediaID: "trakt:123"}
	if err := db.SaveRatingChange(ctx, item.ID, 6, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryRatingEdit(ctx, item.ID, "group", "library", nil); err != nil {
		t.Fatal(err)
	}
	score, staleReads := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			entries := []any{}
			if score > 0 && staleReads == 0 {
				entries = append(entries, map[string]any{"rating": score, "show": map[string]any{"ids": map[string]int{"trakt": 123}}})
			}
			if staleReads > 0 {
				staleReads--
			}
			_ = json.NewEncoder(w).Encode(entries)
			return
		}
		score, staleReads = 6, 1
		_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"shows": 1}})
	}))
	defer server.Close()
	client := gotrakt.NewClient("fixture", gotrakt.WithBaseURL(server.URL), gotrakt.WithHTTPClient(server.Client()))
	if err := (&Dispatcher{db: db}).dispatchRating(ctx, client, item); err != nil {
		t.Fatalf("brief lag must not fail the write: %v", err)
	}
}
