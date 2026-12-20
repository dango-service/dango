package api

import (
	"context"
	"net/http"
	"testing"
)

func TestTraktSuggestionRequiresItsOwnDecisionDuringBulkApproval(t *testing.T) {
	t.Run("approve all leaves proposals pending", func(t *testing.T) {
		f := newTraktSuggestionTestFixture(t, true)
		f.block(t)
		response := f.request(http.MethodPost, "/api/v1/review/approve-all", `{}`)
		if response.Code != http.StatusOK {
			t.Fatalf("bulk approval: %d %s", response.Code, response.Body.String())
		}
		f.assertDecision(t, nil, "", "")
		f.assertOverride(t, 0, 0, 0, 0, "")
	})
	t.Run("related approval cannot accept Trakt from another tracker", func(t *testing.T) {
		f := newTraktSuggestionTestFixture(t, true)
		ids := f.block(t)
		mal := f.add(t, "related-mal", 2, func(spec *traktSuggestionTestSpec) { spec.tracker = "mal" })
		response := f.request(http.MethodPost, "/api/v1/review/"+mal+"/approve", `{"source_range":"1-3","target_range":"13-15","approve_siblings":true}`)
		if response.Code != http.StatusOK {
			t.Fatalf("related approval: %d %s", response.Code, response.Body.String())
		}
		for _, id := range ids {
			review, err := f.db.GetReviewByID(context.Background(), id)
			if err != nil || review == nil || review.Status != "pending" {
				t.Fatalf("another tracker's approval accepted Trakt's proposal: %+v (%v)", review, err)
			}
		}
		rules, err := f.db.GetOverrides(context.Background(), f.userID)
		if err != nil || len(rules) != 1 || rules[0].TargetProvider != "mal" {
			t.Fatalf("related approval created a Trakt mapping: %+v (%v)", rules, err)
		}
	})
}
