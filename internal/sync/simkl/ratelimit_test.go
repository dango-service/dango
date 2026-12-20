package simkl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type simklRoundTripFunc func(*http.Request) (*http.Response, error)

func (f simklRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func simklTestResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}
}

func TestPostRateLimitTransportSerializesRequests(t *testing.T) {
	const interval = 20 * time.Millisecond
	var mu sync.Mutex
	var starts, finishes []time.Time
	active := 0
	base := simklRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		active++
		if active != 1 {
			t.Error("POST requests overlapped")
		}
		starts = append(starts, time.Now())
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		active--
		finishes = append(finishes, time.Now())
		mu.Unlock()
		return simklTestResponse(), nil
	})
	transport := newPostRateLimitTransport(base)
	transport.interval = interval
	var workers sync.WaitGroup
	for range 3 {
		workers.Go(func() {
			req, err := http.NewRequest(http.MethodPost, "http://simkl.test/sync/history", nil)
			if err != nil {
				t.Error(err)
				return
			}
			response, err := transport.RoundTrip(req)
			if err != nil {
				t.Error(err)
				return
			}
			response.Body.Close()
		})
	}
	workers.Wait()
	if len(starts) != 3 || len(finishes) != 3 {
		t.Fatalf("started %d, finished %d requests", len(starts), len(finishes))
	}
	for index := 1; index < len(starts); index++ {
		if gap := starts[index].Sub(finishes[index-1]); gap < interval {
			t.Fatalf("POST gap = %v, want at least %v", gap, interval)
		}
	}
}

func TestPostRateLimitTransportQueuedCancellationAndGET(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	base := simklRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			close(started)
			<-release
		}
		return simklTestResponse(), nil
	})
	transport := newPostRateLimitTransport(base)
	transport.interval = time.Hour
	firstDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://simkl.test/sync/watched", nil)
		response, err := transport.RoundTrip(req)
		if response != nil {
			response.Body.Close()
		}
		firstDone <- err
	}()
	defer func() {
		close(release)
		<-firstDone
	}()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://simkl.test/sync/history/remove", nil)
	if _, err := transport.RoundTrip(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued error = %v, want context.Canceled", err)
	}
	getCtx, cancelGET := context.WithTimeout(context.Background(), time.Second)
	defer cancelGET()
	get, _ := http.NewRequestWithContext(getCtx, http.MethodGet, "http://simkl.test/anime/1", nil)
	response, err := transport.RoundTrip(get)
	if err != nil {
		t.Fatalf("GET was blocked by the POST: %v", err)
	}
	response.Body.Close()
}

func TestPostRateLimitTransportCooldownCancellation(t *testing.T) {
	requests := 0
	base := simklRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return simklTestResponse(), nil
	})
	transport := newPostRateLimitTransport(base)
	transport.interval = time.Hour
	first, _ := http.NewRequest(http.MethodPost, "http://simkl.test/sync/watched", nil)
	response, err := transport.RoundTrip(first)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	second, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://simkl.test/sync/history", nil)
	if _, err := transport.RoundTrip(second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cooldown error = %v, want context.DeadlineExceeded", err)
	}
	if requests != 1 {
		t.Fatalf("base received %d POST requests, want 1", requests)
	}
}

func TestSimklDispatcherClonesClientForPOSTRateLimit(t *testing.T) {
	base := simklRoundTripFunc(func(req *http.Request) (*http.Response, error) { return simklTestResponse(), nil })
	original := &http.Client{Transport: base, Timeout: 5 * time.Second}
	dispatcher := NewDispatcher(nil, nil, original)
	if dispatcher.httpClient == original || dispatcher.httpClient.Transport != dispatcher.rateLimiter {
		t.Fatal("dispatcher did not install a private rate-limited client")
	}
	if dispatcher.httpClient.Timeout != original.Timeout || dispatcher.rateLimiter.interval != minimumPostInterval {
		t.Fatal("dispatcher changed the timeout or omitted the default interval")
	}
	if _, ok := original.Transport.(simklRoundTripFunc); !ok {
		t.Fatal("dispatcher changed the shared client's transport")
	}
	if dispatcher.rateLimiter.base == nil {
		t.Fatal("dispatcher lost the underlying transport")
	}
}
