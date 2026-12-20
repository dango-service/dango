package contracts

import (
	"errors"
	"time"
)

// Domain sentinel errors for provider operations and outbox state transitions.
var (
	// ErrPermanentConfig indicates an unrecoverable credential, configuration, or authorization failure.
	// When returned to the outbox, this transitions the task directly to the dead-letter queue (DLQ)
	// without wasting transient retries.
	ErrPermanentConfig = errors.New("permanent provider configuration or credential error")

	// ErrNeedsReview indicates that a media or coordinate mapping could not be unambiguously verified
	// and requires human intervention through the review queue.
	ErrNeedsReview = errors.New("media match requires user review")

	// ErrSuperseded indicates that a newer progress observation has already updated the target record.
	ErrSuperseded = errors.New("not applied")

	// ErrCatalogMissing indicates that the requested media item does not exist in the provider's catalog.
	ErrCatalogMissing = errors.New("reading work is not listed in the selected tracker catalog")

	// ErrProviderSuspended indicates that the account, route, or provider is currently disabled for this user.
	ErrProviderSuspended = errors.New("provider account or route is suspended or disabled")

	// ErrNotSupported indicates that the requested operation or media type is not supported by this provider.
	ErrNotSupported = errors.New("operation not supported by provider")

	// ErrRateLimited indicates a temporary rate-limit / quota threshold has been exceeded.
	ErrRateLimited = errors.New("rate limited by provider")
)

// RateLimitError wraps an underlying error with an explicit backoff duration (Retry-After).
type RateLimitError struct {
	Delay time.Duration
	Err   error
}

func (e *RateLimitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return ErrRateLimited.Error()
}

func (e *RateLimitError) Unwrap() error {
	if e.Err != nil {
		return e.Err
	}
	return ErrRateLimited
}

// PermanentConfigError wraps an underlying error while preserving both ErrPermanentConfig
// and the causal error for errors.Is and errors.As.
type PermanentConfigError struct {
	Cause   error
	Message string
}

func (e *PermanentConfigError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return ErrPermanentConfig.Error() + ": " + e.Cause.Error()
	}
	return ErrPermanentConfig.Error()
}

func (e *PermanentConfigError) Unwrap() error {
	return e.Cause
}

func (e *PermanentConfigError) Is(target error) bool {
	return target == ErrPermanentConfig
}

// WrapPermanent wraps a causal error into a PermanentConfigError preserving the cause.
func WrapPermanent(cause error, msg ...string) error {
	m := ""
	if len(msg) > 0 {
		m = msg[0]
	}
	return &PermanentConfigError{Cause: cause, Message: m}
}

func (e *RateLimitError) RetryAfter() time.Duration {
	return e.Delay
}

// AuthError associates an authentication or authorization failure with a hint HTTP status code.
type AuthError struct {
	StatusCode int
	Message    string
	Err        error
}

func (e *AuthError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "authentication error"
}

func (e *AuthError) Unwrap() error {
	return e.Err
}

// NewAuthError wraps an authentication failure with the intended HTTP status code.
func NewAuthError(statusCode int, message string, err error) error {
	return &AuthError{
		StatusCode: statusCode,
		Message:    message,
		Err:        err,
	}
}
