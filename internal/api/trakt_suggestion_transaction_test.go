package api

import (
	"net/http"
	"testing"
)

func TestTraktSuggestionDecisionRollsBackTheWholeBlock(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			f := newTraktSuggestionTestFixture(t, true)
			ids := f.block(t)
			trigger := `CREATE TRIGGER fail_suggestion_decision BEFORE INSERT ON user_overrides
				BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`
			if decision == "reject" {
				trigger = `CREATE TRIGGER fail_suggestion_decision BEFORE UPDATE OF status ON sync_outbox
					WHEN NEW.id = 'event-block-2' AND NEW.status = 'review_rejected'
					BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`
			}
			if _, err := f.db.SQLDB().Exec(trigger); err != nil {
				t.Fatal(err)
			}
			response := f.request(http.MethodPost, "/api/v1/review/"+ids[0]+"/"+decision, `{"accept_suggestion":true}`)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("injected failure: %d %s", response.Code, response.Body.String())
			}
			f.assertDecision(t, nil, "", "")
			f.assertOverride(t, 0, 0, 0, 0, "")
		})
	}
}
