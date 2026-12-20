package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/model"
)

func TestLogsStreamSSEDeliversLiveEntriesAndEnforcesAuth(t *testing.T) {
	buf := NewLogBuffer(50)
	s := &Server{
		logBuf: buf,
		cfg:    &config.Config{DevMode: false},
	}

	admin := &model.User{ID: "u-admin", Username: "admin", Role: "admin", Enabled: true}
	member := &model.User{ID: "u-member", Username: "member", Role: "member", Enabled: true}

	// Member rejected with 403
	mReq := httptest.NewRequest(http.MethodGet, "/api/v1/logs/stream", nil)
	mReq = mReq.WithContext(withAuthKind(withUser(mReq.Context(), member), authKindSession))
	mRec := httptest.NewRecorder()
	s.handleLogsStream(mRec, mReq)
	if mRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member, got %d", mRec.Code)
	}

	// API token rejected with 403 in production mode
	tReq := httptest.NewRequest(http.MethodGet, "/api/v1/logs/stream", nil)
	tReq = tReq.WithContext(withAuthKind(withUser(tReq.Context(), admin), authKindAPIToken))
	tRec := httptest.NewRecorder()
	s.handleLogsStream(tRec, tReq)
	if tRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API token, got %d", tRec.Code)
	}

	// Real streaming via httptest.Server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(withAuthKind(withUser(r.Context(), admin), authKindSession))
		s.handleLogsStream(w, r)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect stream: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, ": connected") {
		t.Fatalf("expected initial connected comment, got %q (err=%v)", line, err)
	}

	buf.Add("INFO", "CORE", "live sse test line")

	var gotData string
	for i := 0; i < 6; i++ {
		l, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read stream line: %v", err)
		}
		if strings.HasPrefix(l, "data: ") {
			gotData = l
			break
		}
	}
	if !strings.Contains(gotData, "live sse test line") {
		t.Fatalf("expected streamed log payload, got %q", gotData)
	}
}
