package api

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAuditTemporalEnrichmentMustPropagateScopePersistenceFailure(t *testing.T) {
	s, db, _, session, review, source := fifthMissingCoordinates(t, false)
	if _, err := db.SQLDB().Exec(`CREATE TRIGGER deny_temporal_scope BEFORE UPDATE OF source_scope ON user_reviews BEGIN SELECT RAISE(ABORT, 'audit temporal scope update denied'); END`); err != nil {
		t.Fatal(err)
	}
	incoming := *source
	at := time.Date(2020, 1, 3, 3, 4, 5, 0, time.UTC)
	incoming.WatchedAt = &at
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &incoming})
	rec := secondRoundScan(s, session)
	var scope string
	if err := db.SQLDB().QueryRow("SELECT source_scope FROM user_reviews WHERE id = ?", review.ID).Scan(&scope); err != nil {
		t.Fatal(err)
	}
	t.Logf("HTTP=%d scope_has_new_date=%t body=%s", rec.Code, strings.Contains(scope, at.Format(time.RFC3339Nano)), rec.Body.String())
	if rec.Code == http.StatusOK {
		t.Error("a rejected scope/idempotency-key update was silently presented as completed enrichment")
	}
}
