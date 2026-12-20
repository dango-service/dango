package silo

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTPError reports transport status without retaining credentials or bodies.
type HTTPError struct {
	RetryAfter time.Duration
	StatusCode int
	Endpoint   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("Silo %s returned HTTP %d (check API key permissions and selected profile)", e.Endpoint, e.StatusCode)
}

// parseRetryAfter reports the provider's delay without performing a retry.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds > 0 && seconds <= int64((1<<63-1)/int64(time.Second)) {
			return time.Duration(seconds) * time.Second
		}
		return 0
	}
	if instant, err := http.ParseTime(value); err == nil && instant.After(now) {
		return instant.Sub(now)
	}
	return 0
}
