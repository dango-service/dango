package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAuditModularSeventhSameNativeKeyMustNotDiscardNewDateEvidence(t *testing.T) {
	for _, initiallyDated := range []bool{false, true} {
		t.Run(map[bool]string{false: "unknown_to_known", true: "known_to_later_date"}[initiallyDated], func(t *testing.T) {
			s, db, user, session, firstReview, source := fifthMissingCoordinates(t, initiallyDated)
			next := *source
			nextDate := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
			next.WatchedAt = &nextDate
			firstKey := canonicalScanIdempotencyKey(user.ID, "fifth-conn", "second-source", source.SourceKey, "trakt", source.WatchedAt)
			secondKey := canonicalScanIdempotencyKey(user.ID, "fifth-conn", "second-source", next.SourceKey, "trakt", next.WatchedAt)
			if firstKey == secondKey {
				t.Fatal("fixture must represent different canonical dated evidence")
			}
			thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &next})
			rec := secondRoundScan(s, session)
			if rec.Code != http.StatusOK {
				t.Fatalf("scan HTTP=%d body=%s", rec.Code, rec.Body.String())
			}
			var persisted int
			if err := db.SQLDB().QueryRow("SELECT count(*) FROM sync_playback_observations WHERE source_key = ? AND watched_at = ?", next.SourceKey, nextDate.Format(time.RFC3339Nano)).Scan(&persisted); err != nil {
				t.Fatal(err)
			}
			reviews, err := db.GetReviews(context.Background(), user.ID)
			if err != nil {
				t.Fatal(err)
			}
			inScope := false
			for _, review := range reviews {
				if strings.Contains(review.SourceScope, nextDate.Format(time.RFC3339Nano)) {
					inScope = true
				}
			}
			retained, err := db.GetPlaybackObservation(context.Background(), firstReview.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("initially_dated=%t canonical_keys_differ=%t same_source_key=%s new_date=%s new_date_rows=%d new_date_in_scope=%t retained=%+v response=%s", initiallyDated, firstKey != secondKey, next.SourceKey, nextDate.Format(time.RFC3339Nano), persisted, inScope, retained, rec.Body.String())
			if persisted == 0 && !inScope {
				t.Error("completed rescan silently dropped the newly provided watched-date evidence")
			}
		})
	}
}
