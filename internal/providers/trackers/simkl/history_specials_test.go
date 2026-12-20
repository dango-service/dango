package simkl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestUndoAnimeSpecialsRemovesOnlySpecialDelta(t *testing.T) {
	score := 10.0
	before := database.TrackerState{Exists: true, Status: "completed", Progress: 13, Score: &score, WatchStateComplete: true, Episodes: []database.TrackerEpisode{{Season: 1, Number: 1}, {Season: 0, Number: 1}}}
	for i := 2; i <= 13; i++ {
		before.Episodes = append(before.Episodes, database.TrackerEpisode{Season: 1, Number: i})
	}
	after := before
	after.Episodes = append(append([]database.TrackerEpisode{}, before.Episodes...), database.TrackerEpisode{Season: 0, Number: 18}, database.TrackerEpisode{Season: 0, Number: 19}, database.TrackerEpisode{Season: 0, Number: 20})
	current := after
	removes := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sync/all-items/anime/all":
			regular := []any{}
			special := []any{}
			for _, ep := range current.Episodes {
				row := map[string]int{"number": ep.Number}
				if ep.Season == 0 {
					special = append(special, row)
				} else {
					regular = append(regular, row)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"anime": []any{map[string]any{"status": current.Status, "user_rating": 10, "watched_episodes_count": 13, "show": map[string]any{"ids": map[string]int{"simkl": 2823778}}, "seasons": []any{map[string]any{"number": 0, "episodes": special}, map[string]any{"number": 1, "episodes": regular}}}}})
		case "/sync/history/remove":
			var input gosimkl.HistoryInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			if len(input.Anime) != 1 || len(input.Anime[0].Episodes) != 0 || len(input.Anime[0].Seasons) != 1 || input.Anime[0].Seasons[0].Number != 0 || len(input.Anime[0].Seasons[0].Episodes) != 3 {
				t.Fatalf("undo did not select only specials: %+v", input)
			}
			for _, ep := range input.Anime[0].Seasons[0].Episodes {
				if ep.Number < 18 || ep.Number > 20 {
					t.Fatalf("undo removed older special %d", ep.Number)
				}
			}
			current = before
			removes++
			_, _ = w.Write([]byte(`{"deleted":{"episodes":3}}`))
		case "/sync/add-to-list":
			_, _ = w.Write([]byte(`{"added":{"shows":0}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", 400)
		}
	}))
	defer remote.Close()
	client := gosimkl.NewClient("fixture", gosimkl.WithBaseURL(remote.URL), gosimkl.WithHTTPClient(remote.Client()))
	a := &Account{client: client}
	if err := a.restoreWatchState(context.Background(), &model.OutboxItem{MediaType: "anime", SeasonNumber: 0, EpisodeNumber: 20}, 2823778, contracts.RestoreRequest{}, &database.UndoSnapshot{Before: before, After: after}, current); err != nil {
		t.Fatal(err)
	}
	if removes != 1 {
		t.Fatalf("removals=%d", removes)
	}
}
