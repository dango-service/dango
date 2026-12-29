package historyutil

import (
	"errors"
	"reflect"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/outbox"
)

func TestAllCoveredAndSupersedeHelpers(t *testing.T) {
	ep1 := database.TrackerEpisode{Season: 1, Number: 1}
	ep2 := database.TrackerEpisode{Season: 1, Number: 2}
	ep3 := database.TrackerEpisode{Season: 1, Number: 3}

	watched := database.TrackerState{
		EpisodeWatched: true,
		Episodes:       []database.TrackerEpisode{ep1, ep2},
		HistoryIDs:     []int64{10, 20},
	}
	if !AllCovered(watched, []database.TrackerEpisode{ep1, ep2}, false) {
		t.Fatal("expected ep1, ep2 covered")
	}
	if AllCovered(watched, []database.TrackerEpisode{ep1, ep3}, false) {
		t.Fatal("expected missing ep3 not covered")
	}
	if AllCovered(watched, nil, false) {
		t.Fatal("empty requested episode list must not be covered")
	}
	if !AllCovered(watched, nil, true) {
		t.Fatal("watched movie should be covered")
	}

	if err := SupersedeConflict(true, watched, []database.TrackerEpisode{ep2}, false, "Trakt"); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected ErrSuperseded on conflict for watched ep, got %v", err)
	}
	if err := SupersedeConflict(true, watched, []database.TrackerEpisode{ep3}, false, "Simkl"); err != nil {
		t.Fatalf("must not supersede conflict when ep3 missing, got %v", err)
	}
	if err := SupersedeDeduplicated(0, watched, watched, []database.TrackerEpisode{ep2}, false, "Trakt"); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected ErrSuperseded on deduplicated watched ep, got %v", err)
	}
	if err := SupersedeDeduplicated(0, watched, watched, []database.TrackerEpisode{ep3}, false, "Trakt"); err != nil {
		t.Fatalf("must not supersede when ep3 missing, got %v", err)
	}
	if err := SupersedeDeduplicated(1, watched, watched, []database.TrackerEpisode{ep2}, false, "Trakt"); err != nil {
		t.Fatalf("must not supersede when a play was added, got %v", err)
	}

	if got := Difference([]int64{10, 20, 30}, []int64{10, 20}); !reflect.DeepEqual(got, []int64{30}) {
		t.Fatalf("Difference=%v, want [30]", got)
	}
	if !SameIDs([]int64{20, 10}, []int64{10, 20}) {
		t.Fatal("SameIDs should ignore order")
	}
}
