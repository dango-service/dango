package trakt

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	gotrakt "github.com/dango-service/go-trakt"
)

func generateSeasonCatalog(season, count, startNumber, startID int) []catalogEpisode {
	var eps []catalogEpisode
	for i := 0; i < count; i++ {
		num := startNumber + i
		id := startID + i
		eps = append(eps, catalogEpisode{
			Season: season,
			Number: num,
			Title:  fmt.Sprintf("Episode %d Title", num),
			IDs: map[string]string{
				"tvdb": fmt.Sprintf("%d", id),
			},
		})
	}
	return eps
}

func TestTraktEpisodeSuggestionMergedSeasonsVerified(t *testing.T) {
	// Source has S1 with 12 episodes (1..12) and S2 with 12 episodes (1..12)
	sourceS1 := generateSeasonCatalog(1, 12, 1, 1001)
	sourceS2 := generateSeasonCatalog(2, 12, 1, 2001)
	source := append(sourceS1, sourceS2...)

	// Trakt has S1 with 24 episodes: 1..12 match source S1, 13..24 match source S2
	targetS1A := generateSeasonCatalog(1, 12, 1, 1001)
	targetS1B := generateSeasonCatalog(1, 12, 13, 2001)
	target := append(targetS1A, targetS1B...)

	sug := suggestEpisodeBlock(source, target, 2, 1)
	if sug == nil {
		t.Fatalf("expected non-nil suggestion for S2E1 -> S1E13")
	}

	if sug.MappingKind != "merged_seasons" {
		t.Fatalf("expected MappingKind 'merged_seasons', got %q", sug.MappingKind)
	}
	if sug.Verification != "verified" {
		t.Fatalf("expected Verification 'verified', got %q", sug.Verification)
	}
	if sug.Offset != 12 {
		t.Fatalf("expected Offset 12, got %d", sug.Offset)
	}
	if sug.PreviousBlockCount != 12 {
		t.Fatalf("expected PreviousBlockCount 12, got %d", sug.PreviousBlockCount)
	}
	if sug.SourceStart != 1 || sug.SourceEnd != 12 {
		t.Fatalf("expected source 1-12, got %d-%d", sug.SourceStart, sug.SourceEnd)
	}
	if sug.TargetStart != 13 || sug.TargetEnd != 24 {
		t.Fatalf("expected target 13-24, got %d-%d", sug.TargetStart, sug.TargetEnd)
	}

	// Verify checks
	if len(sug.Checks) == 0 {
		t.Fatalf("expected checks to be populated")
	}
	for _, chk := range sug.Checks {
		if !chk.Passed {
			t.Errorf("check %s failed unexpectedly: %s", chk.Code, chk.Message)
		}
	}
}

func TestTraktEpisodeSuggestionSameNumbering(t *testing.T) {
	// Source has S2 1..12
	source := generateSeasonCatalog(2, 12, 1, 2001)
	// Target also has S2 1..12 with same IDs
	target := generateSeasonCatalog(2, 12, 1, 2001)

	sug := suggestEpisodeBlock(source, target, 2, 1)
	if sug == nil {
		t.Fatalf("expected non-nil suggestion")
	}
	if sug.MappingKind != "same_numbering" {
		t.Fatalf("expected MappingKind 'same_numbering', got %q", sug.MappingKind)
	}
	if sug.Offset != 0 {
		t.Fatalf("expected Offset 0, got %d", sug.Offset)
	}
}

func TestTraktEpisodeSuggestionIncompletePreviousBlock(t *testing.T) {
	// Source S1 has only 2 episodes with a gap (1 and 5)
	sourceS1 := []catalogEpisode{
		{Season: 1, Number: 1, Title: "Ep 1", IDs: map[string]string{"tvdb": "1001"}},
		{Season: 1, Number: 5, Title: "Ep 5", IDs: map[string]string{"tvdb": "1005"}},
	}
	sourceS2 := generateSeasonCatalog(2, 12, 1, 2001)
	source := append(sourceS1, sourceS2...)

	// Target S1 has 24 episodes
	target := generateSeasonCatalog(1, 24, 1, 1001)
	for i := 0; i < 12; i++ {
		target[12+i].IDs["tvdb"] = fmt.Sprintf("%d", 2001+i)
	}

	sug := suggestEpisodeBlock(source, target, 2, 1)
	if sug == nil {
		t.Fatalf("expected suggestion even if previous block is partial")
	}
	if sug.Verification == "verified" {
		t.Fatalf("incomplete previous block must NOT be 'verified', got %q", sug.Verification)
	}

	foundPreviousBlockCheck := false
	for _, chk := range sug.Checks {
		if chk.Code == "previous_block" {
			foundPreviousBlockCheck = true
			if chk.Passed {
				t.Fatalf("previous_block check must fail when source previous season is incomplete")
			}
		}
	}
	if !foundPreviousBlockCheck {
		t.Fatalf("previous_block check was not found in checks: %+v", sug.Checks)
	}
}

func TestVerifyBatchHistoryStructuredErrors(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 20, 10, 1, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 20, 10, 2, 0, 0, time.UTC)

	wanted := map[database.TrackerEpisode]model.HistoryEpisode{
		{Season: 2, Number: 1}: {Season: 2, Number: 1, WatchedAt: &t0},
		{Season: 2, Number: 2}: {Season: 2, Number: 2, WatchedAt: &t1},
	}

	// 1. Incomplete history read
	before := database.TrackerState{HistoryIDs: []int64{10}}
	afterIncomplete := database.TrackerState{
		HistoryIDs:         []int64{10, 11, 12},
		WatchStateComplete: false,
	}
	err1 := verifyBatchHistory(before, afterIncomplete, nil, wanted)
	if err1 == nil || !strings.Contains(err1.Error(), "[history_read_incomplete]") {
		t.Fatalf("expected [history_read_incomplete], got: %v", err1)
	}

	// 2. Pre-existing history missing (baseline missing)
	afterBaselineMissing := database.TrackerState{
		HistoryIDs:         []int64{11, 12}, // 10 is missing
		WatchStateComplete: true,
	}
	err2 := verifyBatchHistory(before, afterBaselineMissing, nil, wanted)
	if err2 == nil || !strings.Contains(err2.Error(), "[baseline_history_missing]") {
		t.Fatalf("expected [baseline_history_missing], got: %v", err2)
	}

	// 3. Expected episode missing (only 1 new ID created when 2 expected)
	afterMissingNew := database.TrackerState{
		HistoryIDs:         []int64{10, 11},
		WatchStateComplete: true,
	}
	err3 := verifyBatchHistory(before, afterMissingNew, nil, wanted)
	if err3 == nil || !strings.Contains(err3.Error(), "[expected_episodes_missing]") {
		t.Fatalf("expected [expected_episodes_missing], got: %v", err3)
	}

	// 4. Unexpected new history IDs (3 new IDs created when 2 expected)
	afterTooMany := database.TrackerState{
		HistoryIDs:         []int64{10, 11, 12, 13},
		WatchStateComplete: true,
	}
	err4 := verifyBatchHistory(before, afterTooMany, nil, wanted)
	if err4 == nil || !strings.Contains(err4.Error(), "[unexpected_new_history_ids]") {
		t.Fatalf("expected [unexpected_new_history_ids], got: %v", err4)
	}

	// 5. Unexpected episode coordinates
	afterNormal := database.TrackerState{
		HistoryIDs:         []int64{10, 11, 12},
		WatchStateComplete: true,
	}
	playsUnexpected := []*gotrakt.HistoryItem{
		{ID: 11, Episode: &gotrakt.Episode{Season: 2, Number: 1}, WatchedAt: t0.Format(time.RFC3339Nano)},
		{ID: 12, Episode: &gotrakt.Episode{Season: 2, Number: 99}, WatchedAt: t1.Format(time.RFC3339Nano)}, // 99 unexpected
	}
	err5 := verifyBatchHistory(before, afterNormal, playsUnexpected, wanted)
	if err5 == nil || !strings.Contains(err5.Error(), "[unexpected_episode_coordinates]") {
		t.Fatalf("expected [unexpected_episode_coordinates], got: %v", err5)
	}

	// 6. Watched at mismatch
	playsMismatch := []*gotrakt.HistoryItem{
		{ID: 11, Episode: &gotrakt.Episode{Season: 2, Number: 1}, WatchedAt: t0.Format(time.RFC3339Nano)},
		{ID: 12, Episode: &gotrakt.Episode{Season: 2, Number: 2}, WatchedAt: t2.Format(time.RFC3339Nano)}, // t2 != t1
	}
	err6 := verifyBatchHistory(before, afterNormal, playsMismatch, wanted)
	if err6 == nil || !strings.Contains(err6.Error(), "[watched_at_mismatch]") {
		t.Fatalf("expected [watched_at_mismatch], got: %v", err6)
	}

	// 7. Unknown date not preserved
	wantedUnknown := map[database.TrackerEpisode]model.HistoryEpisode{
		{Season: 2, Number: 1}: {Season: 2, Number: 1, WatchedAt: nil}, // unknown
	}
	afterUnknownNormal := database.TrackerState{
		HistoryIDs:         []int64{10, 11},
		WatchStateComplete: true,
	}
	playsUnknownMismatch := []*gotrakt.HistoryItem{
		{ID: 11, Episode: &gotrakt.Episode{Season: 2, Number: 1}, WatchedAt: t0.Format(time.RFC3339Nano)}, // Trakt has concrete date
	}
	err7 := verifyBatchHistory(before, afterUnknownNormal, playsUnknownMismatch, wantedUnknown)
	if err7 == nil || !strings.Contains(err7.Error(), "[unknown_date_not_preserved]") {
		t.Fatalf("expected [unknown_date_not_preserved], got: %v", err7)
	}
}

func TestBatchHasDemonstratedIDIdentity(t *testing.T) {
	batch := []model.HistoryEpisode{
		{Season: 1, Number: 1},
		{Season: 1, Number: 2},
	}

	// 1. Same numbering with ID matches
	sugValid := &model.EpisodeSuggestion{
		SourceSeason: 1,
		TargetSeason: 1,
		MappingKind:  "same_numbering",
		Evidence: []model.EpisodeSuggestionEvidence{
			{SourceEpisode: 1, TargetEpisode: 1, MatchedBy: "id"},
			{SourceEpisode: 2, TargetEpisode: 2, MatchedBy: "id"},
		},
	}
	if !batchHasDemonstratedIDIdentity(batch, sugValid) {
		t.Fatalf("expected batchHasDemonstratedIDIdentity to return true for matching IDs")
	}

	// 2. Title only match -> false
	sugTitle := &model.EpisodeSuggestion{
		SourceSeason: 1,
		TargetSeason: 1,
		MappingKind:  "same_numbering",
		Evidence: []model.EpisodeSuggestionEvidence{
			{SourceEpisode: 1, TargetEpisode: 1, MatchedBy: "id"},
			{SourceEpisode: 2, TargetEpisode: 2, MatchedBy: "title"}, // not ID
		},
	}
	if batchHasDemonstratedIDIdentity(batch, sugTitle) {
		t.Fatalf("expected batchHasDemonstratedIDIdentity to return false when some episodes are title-only")
	}

	// 3. Different numbering (merged_seasons) -> false
	sugMerged := &model.EpisodeSuggestion{
		SourceSeason: 1,
		TargetSeason: 1,
		MappingKind:  "merged_seasons",
		Evidence: []model.EpisodeSuggestionEvidence{
			{SourceEpisode: 1, TargetEpisode: 13, MatchedBy: "id"},
			{SourceEpisode: 2, TargetEpisode: 14, MatchedBy: "id"},
		},
	}
	if batchHasDemonstratedIDIdentity(batch, sugMerged) {
		t.Fatalf("expected batchHasDemonstratedIDIdentity to return false for merged_seasons")
	}
}
