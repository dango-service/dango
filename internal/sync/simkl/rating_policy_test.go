package simkl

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
	"github.com/dango-service/dango/internal/providers/contracts"
	gosimkl "github.com/dango-service/go-simkl"
)

// Exercise the real provider pipeline with persisted ownership and rating
// sidecars, so policy checks cannot accidentally bypass the first remote write.
func TestNativeRatingPolicyBlocksMutationBeforeSnapshot(t *testing.T) {
	for _, mode := range []string{"preserve", "ask"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "policy.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			user := "policy-owner"
			if err := db.CreateUser(ctx, &model.User{ID: user, Username: user, Enabled: true, Role: "admin"}); err != nil {
				t.Fatal(err)
			}
			score := 7.0
			malID := 123
			entry := &model.LibraryEntry{UserID: user, MediaType: "anime", Title: "Local part", MALID: &malID, Score: &score}
			if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			item := &model.OutboxItem{ID: "policy-event", UserID: user, Tracker: "simkl", MediaType: "rate_anime", MediaItemID: "simkl:123", TargetMediaID: "simkl:123", IdempotencyKey: "library-rating:policy-event"}
			if err := db.SaveRatingPolicySetting(ctx, user, model.RatingPolicySetting{Scope: "global", Policy: model.RatingPolicy{Overwrite: mode}}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.RecordExplicitRatingEdit(ctx, user, entry.ID, "manual", score); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveRatingChange(ctx, item.ID, score, false); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveLibraryRatingEdit(ctx, item.ID, "manual", entry.ID, &score); err != nil {
				t.Fatal(err)
			}
			if err := outbox.NewRepository(db.SQLDB()).Enqueue(ctx, item); err != nil {
				t.Fatal(err)
			}
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes++
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{"status": "watching", "user_rating": 3, "watched_episodes_count": 6, "show": map[string]any{"ids": map[string]int{"simkl": 123}}}}})
			}))
			defer server.Close()
			client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(server.URL), gosimkl.WithHTTPClient(server.Client()))
			err = (&Dispatcher{db: db}).dispatchRating(ctx, client, item)
			expected := outbox.ErrSuperseded
			if mode == "ask" {
				expected = contracts.ErrNeedsReview
			}
			if !errors.Is(err, expected) {
				t.Fatalf("expected %v, got %v", expected, err)
			}
			if writes != 0 {
				t.Fatalf("policy allowed %d remote mutations", writes)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot != nil {
				t.Fatalf("policy froze unexecuted mutation: %+v %v", snapshot, err)
			}
		})
	}
}
