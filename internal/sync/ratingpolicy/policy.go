// Package ratingpolicy applies the same native-entry rating rules to tracker
// implementations after resolution/read and before their first mutation.
package ratingpolicy

import (
	"context"
	"fmt"
	"math"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
)

func Prepare(ctx context.Context, db *database.DB, item *model.OutboxItem, score float64, remote *float64, normalizers ...func(float64) float64) (float64, error) {
	if db == nil {
		return score, nil
	}
	decision, err := db.PlanRating(ctx, item, score, remote, normalizers...)
	if err != nil {
		return 0, err
	}
	if decision.Skip {
		return 0, outbox.ErrSuperseded
	}
	if decision.Review {
		return 0, fmt.Errorf("%w: rating policy requires confirmation (%s)", contracts.ErrNeedsReview, decision.Reason)
	}
	return decision.Score, nil
}

func IntegerScore(value float64) float64 {
	n := math.Round(value)
	if value > 0 && n == 0 {
		return 1
	}
	return n
}
func DecimalScore(value float64) float64 { return math.Round(value*10) / 10 }
