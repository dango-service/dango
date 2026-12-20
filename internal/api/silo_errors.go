package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	silomod "github.com/dango-service/dango/internal/providers/libraries/silo"
	silosdk "github.com/dango-service/go-silo"
)

// Only blocked origins are retained; expired entries are removed on each check.
// A server-wide gate covers scans, discovery, metadata and watchlist requests,
// including clients opened separately for different users and profiles.
type siloRequestGate struct {
	mu      sync.Mutex
	blocked map[string]time.Time
	now     func() time.Time
}

type siloCooldownError struct{ delay time.Duration }

func (e *siloCooldownError) Error() string {
	return fmt.Sprintf("Silo requests are paused after a request limit; retry in %d seconds", retrySeconds(e.delay))
}

func (e *siloCooldownError) Unwrap() error             { return contracts.ErrRateLimited }
func (e *siloCooldownError) RetryAfter() time.Duration { return e.delay }

func retrySeconds(delay time.Duration) int64 {
	return max(1, int64(math.Ceil(delay.Seconds())))
}

func (g *siloRequestGate) remaining(origin string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	for key, until := range g.blocked {
		if !until.After(now) {
			delete(g.blocked, key)
		}
	}
	if until := g.blocked[origin]; until.After(now) {
		return until.Sub(now)
	}
	return 0
}

func (g *siloRequestGate) block(origin, retryAfter string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	delay := time.Minute
	if seconds, err := strconv.ParseInt(strings.TrimSpace(retryAfter), 10, 64); err == nil && seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) {
		delay = max(time.Second, time.Duration(seconds)*time.Second)
	} else if until, err := http.ParseTime(retryAfter); err == nil {
		delay = max(time.Second, until.Sub(now))
	}
	until := now.Add(delay)
	if until.After(g.blocked[origin]) {
		g.blocked[origin] = until
	}
}

func (s *Server) siloGate() *siloRequestGate {
	s.siloGateOnce.Do(func() {
		if s.siloRequestGate == nil {
			s.siloRequestGate = &siloRequestGate{blocked: make(map[string]time.Time), now: time.Now}
		}
	})
	return s.siloRequestGate
}

func (s *Server) roundTripSilo(req *http.Request, transport http.RoundTripper) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	origin := strings.ToLower(req.URL.Scheme + "://" + req.URL.Host)
	gate := s.siloGate()
	if delay := gate.remaining(origin); delay > 0 {
		return nil, &siloCooldownError{delay: delay}
	}
	response, err := transport.RoundTrip(req)
	if response != nil && response.StatusCode == http.StatusTooManyRequests {
		gate.block(origin, response.Header.Get("Retry-After"))
		// Give the SDK the effective delay as well, including the fallback when
		// Silo omits its header and a minimum pause for a zero/expired value.
		if response.Header == nil {
			response.Header = make(http.Header)
		}
		response.Header.Set("Retry-After", strconv.FormatInt(retrySeconds(gate.remaining(origin)), 10))
	}
	return response, err
}

func (s *Server) siloPauseForURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	if delay := s.siloGate().remaining(strings.ToLower(parsed.Scheme + "://" + parsed.Host)); delay > 0 {
		return &siloCooldownError{delay: delay}
	}
	return nil
}

// Upstream authentication errors remain 502 responses to avoid logging the user
// out of Dango. Their distinct codes and provider_status identify the source.
func (s *Server) writeSiloError(w http.ResponseWriter, err error) {
	err = silomod.NormalizeReadError(err)
	status, code, message, retryable := http.StatusBadGateway, "source_error", "Silo request failed", true
	providerStatus := 0
	var remote *silosdk.HTTPError
	if errors.As(err, &remote) {
		providerStatus = remote.StatusCode
		message = err.Error()
		switch remote.StatusCode {
		case 401:
			code, retryable = "source_authentication_failed", false
		case 403:
			code, retryable = "source_permission_denied", false
		case 404:
			code, retryable = "source_not_found", false
		case 400, 422:
			code, retryable = "source_request_rejected", false
		case 405, 501:
			code, retryable = "source_operation_unsupported", false
		case 408, 504:
			status, code = http.StatusGatewayTimeout, "source_timeout"
		default:
			if remote.StatusCode >= 500 {
				code = "source_unavailable"
			}
		}
	}
	var pause *siloCooldownError
	var timeout net.Error
	var quota interface{ RetryAfter() time.Duration }
	delay := time.Duration(0)
	if errors.Is(err, contracts.ErrRateLimited) {
		status, code, providerStatus = http.StatusTooManyRequests, "source_rate_limited", http.StatusTooManyRequests
		if errors.As(err, &quota) {
			delay = quota.RetryAfter()
		}
		if delay <= 0 {
			delay = time.Minute
		}
		message = fmt.Sprintf("Silo request limit reached. Synchronization is paused; retry in %d seconds.", retrySeconds(delay))
		w.Header().Set("Retry-After", strconv.FormatInt(retrySeconds(delay), 10))
	} else if errors.Is(err, context.Canceled) {
		status, code, message = http.StatusRequestTimeout, "source_request_cancelled", "Silo request was cancelled"
	} else if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		status, code, message = http.StatusGatewayTimeout, "source_timeout", "Silo did not respond before the timeout; retry later"
	} else if remote == nil {
		var connection *net.OpError
		var malformed *json.SyntaxError
		var wrongType *json.UnmarshalTypeError
		if errors.As(err, &connection) {
			code, message = "source_unreachable", "Could not connect to Silo; check the server address and network"
		} else if errors.As(err, &malformed) || errors.As(err, &wrongType) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			code, message = "source_invalid_response", "Silo returned invalid or incomplete data; retry later"
		}
	}
	response := map[string]any{"error": message, "code": code, "source": "silo", "provider_status": providerStatus, "retryable": retryable, "poll_checkpoint_advanced": false}
	if delay > 0 {
		response["retry_after_seconds"] = retrySeconds(delay)
		response["cooldown_active"] = errors.As(err, &pause)
	}
	writeJSON(w, status, response)
}
