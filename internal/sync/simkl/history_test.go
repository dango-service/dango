package simkl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestSimklHistoryBackfillCapturesExactDeltaAndPreservesRetryState(t *testing.T) {
	for _, outcome := range []string{"accepted", "ignored", "incomplete", "rejected"} {
		t.Run(outcome, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "hash"}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: "user", BackfillPreviousEpisodes: true}); err != nil {
				t.Fatal(err)
			}
			episodes := map[int]bool{2: true}
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					regular := []any{}
					for ep := range episodes {
						regular = append(regular, map[string]int{"number": ep})
					}
					count := len(regular)
					if outcome == "incomplete" {
						count = 8
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{"status": "watching", "watched_episodes_count": count, "show": map[string]any{"ids": map[string]int{"simkl": 900}}, "seasons": []any{map[string]any{"number": 0, "episodes": []any{map[string]int{"number": 7}}}, map[string]any{"number": 1, "episodes": regular}}}}})
					return
				}
				writes++
				if r.URL.Path != "/sync/history" {
					t.Errorf("unexpected mutation: %s", r.URL.Path)
				}
				var input gosimkl.HistoryInput
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				if len(input.Anime) != 1 || len(input.Anime[0].Episodes) != 2 {
					t.Errorf("backfill must add only missing E1/E3: %+v", input)
				}
				for _, ep := range input.Anime[0].Episodes {
					if ep.Number == 2 || ep.Season != 0 {
						t.Errorf("backfill touched prior/special history: %+v", ep)
					}
					if outcome == "accepted" {
						episodes[ep.Number] = true
					}
				}
				if outcome == "rejected" {
					_, _ = w.Write([]byte(`{"not_found":{"anime":[900]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"added":{"episodes":2}}`))
			}))
			defer server.Close()
			client := gosimkl.NewClient("client", gosimkl.WithToken("token"), gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL))
			d := NewDispatcher(db, nil, server.Client())
			item := &model.OutboxItem{ID: "event", UserID: "user", MediaType: "anime", TargetMediaID: "simkl:900", SeasonNumber: 1, EpisodeNumber: 3}
			err = d.dispatchHistory(ctx, client, item, gosimkl.IDs{Simkl: 900})
			if outcome != "accepted" {
				if err == nil {
					t.Fatal("nonconfirmed history accepted")
				}
				if outcome == "incomplete" && writes != 0 {
					t.Fatal("incomplete original history mutated")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
			if err != nil || snapshot == nil || !snapshot.Before.WatchStateComplete || !snapshot.After.WatchStateComplete || len(snapshot.Before.Episodes) != 2 || len(snapshot.After.Episodes) != 4 {
				t.Fatalf("exact undo history missing: %+v, %v", snapshot, err)
			}
			if err := d.dispatchHistory(ctx, client, item, gosimkl.IDs{Simkl: 900}); err != nil || writes != 1 {
				t.Fatalf("retry mutated confirmed state: writes=%d err=%v", writes, err)
			}
			original, _ := db.GetUndoSnapshot(ctx, item.ID)
			if len(original.Before.Episodes) != 2 {
				t.Fatal("retry replaced original episodes")
			}
		})
	}
}

func TestSimklHistoryCanRecoverNativeIdentityFromExistingList(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/sync/all-items/anime/all" {
					t.Fatalf("unexpected identity request %s %s", r.Method, r.URL)
				}
				entries := []any{map[string]any{"show": map[string]any{"ids": map[string]any{"simkl": 900, "mal": "123"}}}}
				if ambiguous {
					entries = append(entries, map[string]any{"show": map[string]any{"ids": map[string]any{"simkl": 901, "mal": "123"}}})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"anime": entries})
			}))
			defer server.Close()
			client := gosimkl.NewClient("client", gosimkl.WithHTTPClient(server.Client()), gosimkl.WithBaseURL(server.URL))
			ids, err := existingHistoryIDs(context.Background(), client, "anime", gosimkl.IDs{MAL: "123"})
			if ambiguous {
				if err == nil {
					t.Fatal("ambiguous native identity accepted")
				}
			} else if err != nil || ids.PrimaryID() != 900 {
				t.Fatalf("exact list identity not recovered: %+v %v", ids, err)
			}
		})
	}
}

func TestSimklRetryCannotConfirmDifferentTargetUnderOldUndo(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	watched := map[int]bool{}
	writes := map[int]int{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			shows := []any{}
			for id, seen := range watched {
				if seen {
					shows = append(shows, map[string]any{"status": "watching", "watched_episodes_count": 1, "show": map[string]any{"ids": map[string]int{"simkl": id}}, "seasons": []any{map[string]any{"number": 2, "episodes": []any{map[string]int{"number": 1}}}}})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"shows": shows})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/sync/history" {
			t.Errorf("unexpected mutation %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", 400)
			return
		}
		var input gosimkl.HistoryInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Shows) != 1 {
			t.Errorf("invalid request %+v %v", input, err)
			http.Error(w, "invalid", 400)
			return
		}
		id := input.Shows[0].IDs.PrimaryID()
		writes[id]++
		if id == 901 {
			watched[id] = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": 1}})
	}))
	defer remote.Close()
	client := gosimkl.NewClient("client", gosimkl.WithToken("token"), gosimkl.WithHTTPClient(remote.Client()), gosimkl.WithBaseURL(remote.URL))
	d := NewDispatcher(db, nil, remote.Client())
	item := model.OutboxItem{ID: "event", UserID: "user", Tracker: "simkl", MediaType: "show", MediaItemID: "tvdb:100", TargetMediaID: "simkl:900", SeasonNumber: 2, EpisodeNumber: 1}
	episodes := []model.HistoryEpisode{{Season: 2, Number: 1}}
	if err := d.dispatchHistoryWithEpisodes(ctx, client, &item, gosimkl.IDs{Simkl: 900}, episodes); err == nil {
		t.Fatal("fixture ignored write unexpectedly confirmed")
	}
	item.TargetMediaID = "simkl:901"
	retryErr := d.dispatchHistoryWithEpisodes(ctx, client, &item, gosimkl.IDs{Simkl: 901}, episodes)
	if retryErr == nil {
		t.Fatal("retry with changed destination must fail")
	}
	snapshot, err := db.GetUndoSnapshot(ctx, item.ID)
	if err != nil || snapshot == nil {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
	if snapshot.TargetMediaID != "simkl:900" || writes[901] != 0 {
		t.Fatalf("retry wrote to different target: writes901=%d target=%s", writes[901], snapshot.TargetMediaID)
	}
}
