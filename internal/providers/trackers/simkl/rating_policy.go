package simkl

import "github.com/dango-service/dango/internal/sync/ratingpolicy"

func (m *Module) NormalizeRating(score float64) float64 { return ratingpolicy.IntegerScore(score) }
