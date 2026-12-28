package database

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
)

func TestGetEventMetadataBatchMatchesIndividualGetters(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	watchedAt := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	const evFull = "ev-full"
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_video_formats(event_id, video_format) VALUES (?, 'series')`, evFull); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_event_requests(event_id, request_id) VALUES (?, 'req-123')`, evFull); err != nil {
		t.Fatal(err)
	}
	if err := db.SavePlaybackObservation(ctx, evFull, &model.PlaybackObservation{
		SourceKey:  "api-video-v1:occ:abc",
		WatchedAt:  &watchedAt,
		Historical: false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveScrobbleTokenEvent(ctx, evFull, "tok-hash-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO reading_snapshot_inputs(event_id, input_json) VALUES (?, '{"chapter":42}')`, evFull); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveProgressChange(ctx, evFull, 7); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRatingChange(ctx, evFull, 8.5, true); err != nil {
		t.Fatal(err)
	}
	before := TrackerState{Exists: true, Progress: 7, Status: "CURRENT"}
	after := TrackerState{Exists: true, Progress: 8, Status: "CURRENT"}
	if err := db.SaveUndoSnapshot(ctx, UndoSnapshot{
		EventID:       evFull,
		TargetMediaID: "trakt:188929",
		Before:        before,
		After:         after,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveEventStates(ctx, evFull, before, after); err != nil {
		t.Fatal(err)
	}

	// Event with corrupt JSON in optional fields must not abort the whole batch.
	const evCorrupt = "ev-corrupt"
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_event_requests(event_id, request_id) VALUES (?, 'req-corrupt')`, evCorrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_undo_snapshots(event_id, target_media_id, before_state, after_state) VALUES (?, 'trakt:1', '{bad', '{}')`, evCorrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_event_states(event_id, before_state, after_state) VALUES (?, '{bad', '{}')`, evCorrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_playback_observations(event_id, source_key, watched_at, historical) VALUES (?, 'plex:1', 'not-a-timestamp', 0)`, evCorrupt); err != nil {
		t.Fatal(err)
	}

	// Exercise chunking beyond 500 unique IDs plus duplicates and empty IDs.
	ids := []string{"", evFull, evFull, evCorrupt, "ev-missing"}
	for i := 0; i < 520; i++ {
		id := fmt.Sprintf("ev-pad-%d", i)
		ids = append(ids, id)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO sync_event_requests(event_id, request_id) VALUES ('ev-pad-515', 'req-chunk-2')`); err != nil {
		t.Fatal(err)
	}

	batch, err := db.GetEventMetadataBatch(ctx, ids)
	if err != nil {
		t.Fatalf("GetEventMetadataBatch: %v", err)
	}

	got := batch[evFull]
	if got == nil {
		t.Fatal("missing metadata for ev-full")
	}

	wantFormat, _ := db.GetVideoFormat(ctx, evFull)
	wantReq, _ := db.GetEventRequestID(ctx, evFull)
	wantObs, _ := db.GetPlaybackObservation(ctx, evFull)
	wantHash, _ := db.ScrobbleEventTokenHash(ctx, evFull)
	wantPrev, _ := db.GetPreviousProgress(ctx, evFull)
	wantRating, _ := db.GetRatingChange(ctx, evFull)
	wantUndo, _ := db.GetUndoSnapshot(ctx, evFull)
	wantStates, _ := db.GetEventStates(ctx, evFull)

	if got.VideoFormat != wantFormat ||
		got.RequestID != wantReq ||
		!reflect.DeepEqual(got.Observation, wantObs) ||
		got.TokenHash != wantHash ||
		got.ReadingInputJSON != `{"chapter":42}` ||
		!reflect.DeepEqual(got.PreviousProgress, wantPrev) ||
		!reflect.DeepEqual(got.RatingChange, wantRating) ||
		!reflect.DeepEqual(got.UndoSnapshot, wantUndo) ||
		!reflect.DeepEqual(got.EventStates, wantStates) {
		t.Fatalf("batch metadata mismatch:\ngot:  %+v\nwant: format=%q req=%q obs=%+v hash=%q prev=%v rating=%+v undo=%+v states=%+v",
			got, wantFormat, wantReq, wantObs, wantHash, wantPrev, wantRating, wantUndo, wantStates)
	}

	if corrupt := batch[evCorrupt]; corrupt == nil || corrupt.RequestID != "req-corrupt" || corrupt.UndoSnapshot != nil || corrupt.EventStates != nil || corrupt.Observation != nil {
		t.Fatalf("corrupt optional fields should be skipped cleanly without dropping valid fields: %+v", corrupt)
	}
	if chunk2 := batch["ev-pad-515"]; chunk2 == nil || chunk2.RequestID != "req-chunk-2" {
		t.Fatalf("second chunk event missing request_id: %+v", chunk2)
	}
	if empty, err := db.GetEventMetadataBatch(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty batch failed: %v %+v", err, empty)
	}
}
