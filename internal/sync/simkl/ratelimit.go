package simkl

import (
	"net/http"
	"time"
)

// Simkl allows one POST per second. Leave a small margin between this
// dispatcher's requests, including history lookups and scrobble fallbacks.
const minimumPostInterval = 1100 * time.Millisecond

type postRateLimitTransport struct {
	base     http.RoundTripper
	interval time.Duration
	gate     chan struct{}
	next     time.Time // Protected by gate; concurrent GETs never access it.
}

func newPostRateLimitTransport(base http.RoundTripper) *postRateLimitTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &postRateLimitTransport{
		base:     base,
		interval: minimumPostInterval,
		gate:     make(chan struct{}, 1),
	}
}

func (t *postRateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost {
		return t.base.RoundTrip(req)
	}
	ctx := req.Context()
	select {
	case t.gate <- struct{}{}:
		defer func() { <-t.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if delay := time.Until(t.next); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	response, err := t.base.RoundTrip(req)
	// Starting the interval after completion also keeps slow writes from
	// overlapping. A canceled waiter never reserves an additional interval.
	t.next = time.Now().Add(t.interval)
	return response, err
}
