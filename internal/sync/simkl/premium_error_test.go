package simkl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gosimkl "github.com/dango-service/go-simkl"
)

func TestPremiumGuardRequiresAnExplicitSimklPermissionResponse(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"HTTP2 protocol failure", errors.New("stream error: PROTOCOL_ERROR"), false},
		{"proxy failure", errors.New("proxyconnect tcp: connection refused"), false},
		{"server processing error", &gosimkl.ErrorResponse{Code: 500, Message: "problem processing request"}, false},
		{"unrelated forbidden", &gosimkl.ErrorResponse{Code: 403, Message: "improper scope"}, false},
		{"VIP response", &gosimkl.ErrorResponse{Code: 403, ErrorType: "Rewatch is a VIP feature"}, true},
		{"Pro response", &gosimkl.ErrorResponse{Code: 402, Message: "Requires Simkl Pro"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := isSimklPremiumError(test.err); got != test.want {
				t.Fatalf("premium=%t, want %t for %v", got, test.want, test.err)
			}
		})
	}
}

func TestHistoryTransportFailureRemainsRetryable(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "transport.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user", PasswordHash: "hash"}); err != nil {
		t.Fatal(err)
	}
	transportErr := errors.New("stream error: PROTOCOL_ERROR")
	writes := 0
	httpClient := &http.Client{Transport: simklRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			writes++
			return nil, transportErr
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"anime":[]}`)), Request: r}, nil
	})}
	client := gosimkl.NewClient("client", gosimkl.WithToken("token"), gosimkl.WithHTTPClient(httpClient))
	item := &model.OutboxItem{ID: "event", UserID: "user", MediaType: "anime", TargetMediaID: "simkl:900", SeasonNumber: 1, EpisodeNumber: 1}
	err = NewDispatcher(db, nil, httpClient).dispatchHistory(ctx, client, item, gosimkl.IDs{Simkl: 900})
	if err == nil || errors.Is(err, outbox.ErrSuperseded) || !errors.Is(err, transportErr) || writes != 2 {
		t.Fatalf("transport failure must be returned for retry: err=%v writes=%d", err, writes)
	}
}
