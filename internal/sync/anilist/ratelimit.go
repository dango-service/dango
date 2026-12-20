package anilist

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	goanilist "github.com/dango-service/go-anilist"
)

// AniList's public limit is 90 requests per minute. Leave headroom for other
// clients by spacing this Dango worker's requests slightly farther apart.
const minimumRequestInterval = 750 * time.Millisecond

type rateLimitTransport struct {
	base     http.RoundTripper
	interval time.Duration
	mu       sync.Mutex
	nextBy   map[string]time.Time
}

func newRateLimitTransport(base http.RoundTripper) *rateLimitTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &rateLimitTransport{
		base:     base,
		interval: minimumRequestInterval,
		nextBy:   make(map[string]time.Time),
	}
}

func rateLimitBucketKey(req *http.Request) string {
	if req == nil {
		return ""
	}
	auth := strings.TrimSpace(req.Header.Get("Authorization"))
	if auth == "" {
		return "_public"
	}
	return auth
}

func (t *rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	bucket := rateLimitBucketKey(req)
	if err := t.wait(req.Context(), bucket); err != nil {
		return nil, err
	}
	response, err := t.base.RoundTrip(req)
	if response != nil && response.StatusCode == http.StatusTooManyRequests {
		if delay := parseRetryAfter(response.Header, time.Now()); delay > 0 {
			t.blockFor(bucket, delay)
		}
	}
	return response, err
}

func (t *rateLimitTransport) wait(ctx context.Context, bucket string) error {
	t.mu.Lock()
	now := time.Now()
	next := t.nextBy[bucket]
	wait := time.Duration(0)
	if next.After(now) {
		wait = next.Sub(now)
		t.nextBy[bucket] = next.Add(t.interval)
	} else {
		t.nextBy[bucket] = now.Add(t.interval)
	}
	t.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (t *rateLimitTransport) blockFor(bucket string, delay time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if retryAt := time.Now().Add(delay); retryAt.After(t.nextBy[bucket]) {
		t.nextBy[bucket] = retryAt
	}
}

type retryAfterError struct {
	err   error
	delay time.Duration
}

func (e *retryAfterError) Error() string             { return e.err.Error() }
func (e *retryAfterError) Unwrap() error             { return e.err }
func (e *retryAfterError) RetryAfter() time.Duration { return e.delay }

func withRetryAfter(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *goanilist.ErrorResponse
	if !errors.As(err, &apiErr) || apiErr.Response == nil || apiErr.Response.StatusCode != http.StatusTooManyRequests {
		return err
	}
	if delay := parseRetryAfter(apiErr.Response.Header, time.Now()); delay > 0 {
		return &retryAfterError{err: err, delay: delay}
	}
	return err
}

func parseRetryAfter(header http.Header, now time.Time) time.Duration {
	if value := header.Get("Retry-After"); value != "" {
		if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		if date, err := http.ParseTime(value); err == nil && date.After(now) {
			return date.Sub(now)
		}
	}
	if value := header.Get("X-RateLimit-Reset"); value != "" {
		if unixSeconds, err := strconv.ParseInt(value, 10, 64); err == nil {
			if resetAt := time.Unix(unixSeconds, 0); resetAt.After(now) {
				return resetAt.Sub(now)
			}
		}
	}
	return 0
}
