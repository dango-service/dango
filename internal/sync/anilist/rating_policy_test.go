package anilist

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	goanilist "github.com/dango-service/go-anilist"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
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
			item := &model.OutboxItem{ID: "policy-event", UserID: user, Tracker: "anilist", MediaType: "rate_anime", MediaItemID: "anilist:123", TargetMediaID: "anilist:123", IdempotencyKey: "library-rating:policy-event"}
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
				var input struct {
					Query string `json:"query"`
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				data := map[string]any{"Viewer": map[string]any{"id": 42}}
				if strings.Contains(input.Query, "mutation") {
					writes++
				} else if strings.Contains(input.Query, "MediaList(") {
					data = map[string]any{"MediaList": map[string]any{"id": 10, "status": "CURRENT", "progress": 6, "score": 30}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer server.Close()
			client := goanilist.NewClient(server.Client(), goanilist.WithBaseURL(server.URL))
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
