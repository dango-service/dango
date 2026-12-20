package api

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ipBucket struct {
	tokens    int
	lastCheck time.Time
}

// IPRateLimiter provides sliding-window request throttling per IP address.
type IPRateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*ipBucket
	limit     int
	window    time.Duration
	stopCh    chan struct{}
	closeOnce sync.Once
}

// NewIPRateLimiter creates a new rate limiter with background eviction.
func NewIPRateLimiter(limit int, window time.Duration) *IPRateLimiter {
	limiter := &IPRateLimiter{
		buckets: make(map[string]*ipBucket),
		limit:   limit,
		window:  window,
		stopCh:  make(chan struct{}),
	}

	// Periodic cleanup of stale entries every 5 minutes
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-limiter.stopCh:
				return
			case <-ticker.C:
				limiter.mu.Lock()
				now := time.Now()
				for ip, b := range limiter.buckets {
					if now.Sub(b.lastCheck) > limiter.window*2 {
						delete(limiter.buckets, ip)
					}
				}
				limiter.mu.Unlock()
			}
		}
	}()

	return limiter
}

// Close stops the rate limiter's background eviction goroutine.
func (l *IPRateLimiter) Close() {
	if l == nil {
		return
	}
	l.closeOnce.Do(func() {
		if l.stopCh != nil {
			close(l.stopCh)
		}
	})
}

// Allow checks whether an IP has remaining tokens in the current window.
func (l *IPRateLimiter) Allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	b, exists := l.buckets[ip]
	if !exists || now.Sub(b.lastCheck) > l.window {
		l.buckets[ip] = &ipBucket{
			tokens:    1,
			lastCheck: now,
		}
		return true
	}

	if b.tokens < l.limit {
		b.tokens++
		b.lastCheck = now
		return true
	}

	return false
}

// extractClientIP extracts the remote client IP, trusting proxy headers only from loopback peers.
func extractClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	remoteIP := net.ParseIP(host)
	if remoteIP != nil && remoteIP.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if len(parts) > 0 {
				ip := strings.TrimSpace(parts[0])
				if net.ParseIP(ip) != nil {
					return ip
				}
			}
		}
		if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
			if net.ParseIP(xrip) != nil {
				return xrip
			}
		}
	}
	if remoteIP != nil {
		return remoteIP.String()
	}
	return r.RemoteAddr
}
