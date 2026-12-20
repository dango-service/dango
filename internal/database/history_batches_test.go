package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func TestHistoryBatchPreservesExactSourceEvidenceAcrossRetries(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	at := time.Date(2025, 1, 2, 20, 0, 0, 123000000, time.FixedZone("source", 3600))
	input := []model.HistoryEpisode{{Season: 2, Number: 3, WatchedAt: &at}, {Season: 2, Number: 1}}
	if err := db.SaveHistoryBatch(ctx, "batch", input); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetHistoryBatch(ctx, "batch")
	if err != nil || len(got) != 2 || got[0].Number != 1 || got[0].WatchedAt != nil || got[1].Number != 3 || !got[1].WatchedAt.Equal(at) || got[1].WatchedAt.Location() != time.UTC {
		t.Fatalf("exact source coordinates or per-episode date changed: %+v, %v", got, err)
	}
	if err := db.SaveHistoryBatch(ctx, "batch", got); err != nil {
		t.Fatalf("an equivalent retry must retain the original evidence: %v", err)
	}
	changed := []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3, WatchedAt: &at}}
	if err := db.SaveHistoryBatch(ctx, "batch", changed); err == nil {
		t.Fatal("a retry replaced its original snapshot episode set")
	}
	if err := db.SaveHistoryBatch(ctx, "duplicate", []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 1, WatchedAt: &at}}); err == nil {
		t.Fatal("distinct viewing cycles of one episode must not collapse into a snapshot batch")
	}
	missing, err := db.GetHistoryBatch(ctx, "unknown")
	if err != nil || missing != nil {
		t.Fatalf("an ordinary individual event acquired a batch: %+v %v", missing, err)
	}
}

func TestHistoryBatchLegacyEnrichmentWithSourceKey(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	at := time.Date(2025, 1, 2, 20, 0, 0, 0, time.UTC)
	// 1. Save legacy batch without SourceKey
	legacy := []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &at},
		{Season: 2, Number: 2, WatchedAt: &at},
	}
	if err := db.SaveHistoryBatch(ctx, "legacy-batch", legacy); err != nil {
		t.Fatal(err)
	}

	// 2. Rescan supplies SourceKeys for the same episodes
	enriched := []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &at, SourceKey: "plex:conn:ep1:occurrence"},
		{Season: 2, Number: 2, WatchedAt: &at, SourceKey: "plex:conn:ep2:occurrence"},
	}
	if err := db.SaveHistoryBatch(ctx, "legacy-batch", enriched); err != nil {
		t.Fatalf("rescan of legacy batch with new SourceKeys failed: %v", err)
	}

	// 3. Verify batch was enriched in-place
	got, err := db.GetHistoryBatch(ctx, "legacy-batch")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].SourceKey != "plex:conn:ep1:occurrence" || got[1].SourceKey != "plex:conn:ep2:occurrence" {
		t.Fatalf("expected in-place enrichment with source keys, got %+v", got)
	}

	// 4. Incompatible change (e.g. changing an existing SourceKey) must still be rejected
	divergent := []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &at, SourceKey: "plex:conn:ep1:DIFFERENT"},
		{Season: 2, Number: 2, WatchedAt: &at, SourceKey: "plex:conn:ep2:occurrence"},
	}
	if err := db.SaveHistoryBatch(ctx, "legacy-batch", divergent); err == nil {
		t.Fatal("expected error on divergent source keys, got nil")
	}

	// 5. Real date change must still be rejected
	differentDate := time.Date(2025, 1, 3, 20, 0, 0, 0, time.UTC)
	divergentDate := []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &differentDate, SourceKey: "plex:conn:ep1:occurrence"},
		{Season: 2, Number: 2, WatchedAt: &at, SourceKey: "plex:conn:ep2:occurrence"},
	}
	if err := db.SaveHistoryBatch(ctx, "legacy-batch", divergentDate); err == nil {
		t.Fatal("expected error on changed episode date, got nil")
	}

	// 6. Real coordinate change (different episode number) must still be rejected
	divergentCoord := []model.HistoryEpisode{
		{Season: 2, Number: 99, WatchedAt: &at, SourceKey: "plex:conn:ep1:occurrence"},
		{Season: 2, Number: 2, WatchedAt: &at, SourceKey: "plex:conn:ep2:occurrence"},
	}
	if err := db.SaveHistoryBatch(ctx, "legacy-batch", divergentCoord); err == nil {
		t.Fatal("expected error on changed episode coordinates, got nil")
	}

	// 7. Retrying without SourceKey does not erase existing SourceKeys
	retryWithoutKeys := []model.HistoryEpisode{
		{Season: 2, Number: 1, WatchedAt: &at},
		{Season: 2, Number: 2, WatchedAt: &at},
	}
	if err := db.SaveHistoryBatch(ctx, "legacy-batch", retryWithoutKeys); err != nil {
		t.Fatalf("retry with omitted keys should not fail: %v", err)
	}
	gotAfterRetry, err := db.GetHistoryBatch(ctx, "legacy-batch")
	if err != nil {
		t.Fatal(err)
	}
	if gotAfterRetry[0].SourceKey != "plex:conn:ep1:occurrence" || gotAfterRetry[1].SourceKey != "plex:conn:ep2:occurrence" {
		t.Fatalf("existing SourceKeys were unexpectedly overwritten on retry: %+v", gotAfterRetry)
	}
}
