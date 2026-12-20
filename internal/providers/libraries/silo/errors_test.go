package silo

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	silosdk "github.com/dango-service/go-silo"
)

func TestSiloReadErrorsDescribeStatusWithoutFalsePermissionAdvice(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{401, "authentication failed"}, {403, "access denied"}, {404, "not found"},
		{429, "request limit reached"}, {500, "temporarily unavailable"}, {503, "temporarily unavailable"}, {504, "timed out"},
		{400, "rejected the request parameters"}, {501, "not supported"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			cause := &silosdk.HTTPError{StatusCode: tc.status, Endpoint: "progress", RetryAfter: 7 * time.Second}
			for _, normalized := range []error{NormalizeReadError(cause), watchlistReadError(cause)} {
				if !strings.Contains(normalized.Error(), tc.want) {
					t.Fatalf("wrong diagnosis: %v", normalized)
				}
				if tc.status != 401 && tc.status != 403 && strings.Contains(normalized.Error(), "permissions") {
					t.Fatalf("false permission hint: %v", normalized)
				}
				var original *silosdk.HTTPError
				if !errors.As(normalized, &original) || original != cause {
					t.Fatal("lost causal HTTP status")
				}
				if errors.Is(normalized, contracts.ErrPermanentConfig) != (tc.status == 401 || tc.status == 403) {
					t.Fatal("transient failure misclassified as bad configuration")
				}
				if tc.status == 429 {
					var quota *contracts.RateLimitError
					if !errors.Is(normalized, contracts.ErrRateLimited) || !errors.As(normalized, &quota) || quota.Delay != 7*time.Second {
						t.Fatalf("lost retry delay: %v", normalized)
					}
				}
			}
		})
	}
}
