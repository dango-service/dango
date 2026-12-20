package jellyfin

import (
	"errors"
	"fmt"
)

var (
	// ErrUnauthorized is returned when authentication is missing or invalid (HTTP 401).
	ErrUnauthorized = errors.New("jellyfin: unauthorized (401)")

	// ErrForbidden is returned when access to the resource is forbidden (HTTP 403).
	ErrForbidden = errors.New("jellyfin: forbidden (403)")

	// ErrNotFound is returned when the requested resource does not exist (HTTP 404).
	ErrNotFound = errors.New("jellyfin: resource not found (404)")

	// ErrBadRequest is returned when request parameters are invalid (HTTP 400).
	ErrBadRequest = errors.New("jellyfin: bad request (400)")
)

// ErrorResponse represents an HTTP error returned by Jellyfin.
type ErrorResponse struct {
	StatusCode int    `json:"-"`
	Message    string `json:"message,omitempty"`
	Err        error  `json:"-"`
}

func (e *ErrorResponse) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("jellyfin: HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("jellyfin: HTTP %d", e.StatusCode)
}

// Unwrap supports errors.Is and errors.As against the sentinel error.
func (e *ErrorResponse) Unwrap() error {
	return e.Err
}

// IsUnauthorized checks if an error corresponds to HTTP 401.
func IsUnauthorized(err error) bool {
	return errors.Is(err, ErrUnauthorized)
}

// IsNotFound checks if an error corresponds to HTTP 404.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}
