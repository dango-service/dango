package silo

import (
	"errors"
	"fmt"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	silosdk "github.com/dango-service/go-silo"
)

type sourceHTTPError struct{ cause *silosdk.HTTPError }

func (e *sourceHTTPError) Error() string {
	detail := "request rejected"
	switch e.cause.StatusCode {
	case 401:
		detail = "authentication failed; check the Silo API key"
	case 403:
		detail = "access denied; check the API key scopes and selected profile"
	case 404:
		detail = "requested resource was not found"
	case 400, 422:
		detail = "the source server rejected the request parameters"
	case 405, 501:
		detail = "the requested operation is not supported"
	case 408, 504:
		detail = "the source server timed out; retry later"
	case 429:
		detail = "request limit reached; wait before retrying"
	default:
		if e.cause.StatusCode >= 500 {
			detail = "the source server is temporarily unavailable; retry later"
		}
	}
	return fmt.Sprintf("Silo %s returned HTTP %d: %s", e.cause.Endpoint, e.cause.StatusCode, detail)
}

func (e *sourceHTTPError) Unwrap() error { return e.cause }

// NormalizeReadError translates SDK transport statuses to provider errors. It
// deliberately does not use the SDK's legacy, unconditional permission hint.
// The original HTTPError remains available through errors.As.
func NormalizeReadError(err error) error {
	if err == nil || errors.Is(err, contracts.ErrRateLimited) || errors.Is(err, contracts.ErrPermanentConfig) {
		return err
	}
	var status *silosdk.HTTPError
	if !errors.As(err, &status) {
		return err
	}
	safe := &sourceHTTPError{cause: status}
	switch status.StatusCode {
	case 401, 403:
		return contracts.WrapPermanent(safe)
	case 429:
		delay := status.RetryAfter
		if delay <= 0 {
			delay = time.Minute
		}
		return &contracts.RateLimitError{Delay: delay, Err: fmt.Errorf("%w: %w", contracts.ErrRateLimited, safe)}
	default:
		return safe
	}
}
