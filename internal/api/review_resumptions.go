package api

import (
	"context"
	"fmt"

	"github.com/dango-service/dango/internal/model"
)

// Serialize API and background resumption attempts. Queue identity remains
// stable so a restart between enqueue and acknowledgement is also idempotent.
func (s *Server) resumeReviewDecision(ctx context.Context, review *model.ReviewItem) error {
	s.reviewResumeMu.Lock()
	defer s.reviewResumeMu.Unlock()
	if err := s.requeueApprovedReview(ctx, review); err != nil {
		return err
	}
	return s.db.CompleteReviewResumption(ctx, review.ID)
}

func (s *Server) resumePendingReviewDecisions(ctx context.Context, userID string, force bool) (int, []string) {
	reviews, err := s.db.PendingReviewResumptions(ctx, userID, force)
	if err != nil {
		return 0, []string{err.Error()}
	}
	var failures []string
	resumed := 0
	for i := range reviews {
		if err := s.resumeReviewDecision(ctx, &reviews[i]); err != nil {
			failures = append(failures, fmt.Sprintf("review %s: %v", reviews[i].ID, err))
			if delayErr := s.db.DelayReviewResumption(ctx, reviews[i].ID, err); delayErr != nil {
				failures = append(failures, fmt.Sprintf("persist review retry delay: %v", delayErr))
			}
			continue
		}
		resumed++
	}
	return resumed, failures
}
