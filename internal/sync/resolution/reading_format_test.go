package resolution

import (
	"context"
	"errors"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestReadingCandidateFormatAndKnownYearMustAgree(t *testing.T) {
	for _, tc := range []struct {
		source, candidate string
		sourceYear, year  int
		reject            bool
	}{
		{"novel", "NOVEL", 2018, 2018, false}, {"novel", "light_novel", 0, 2018, false},
		{"novel", "MANGA", 2018, 2025, true}, {"novel", "", 0, 0, true},
		{"manga", "NOVEL", 0, 0, true}, {"novel", "NOVEL", 2018, 2025, true},
		{"manhwa", "MANGA", 0, 0, false},
	} {
		item := &model.OutboxItem{MediaType: tc.source, Year: tc.sourceYear}
		err := ValidateReadingCandidate(context.Background(), nil, item, "anilist", "188249", "Lord of Mysteries", tc.candidate, tc.year)
		if errors.Is(err, ErrNeedsReview) != tc.reject {
			t.Errorf("source=%s candidate=%s years=%d/%d: %v", tc.source, tc.candidate, tc.sourceYear, tc.year, err)
		}
	}
}
