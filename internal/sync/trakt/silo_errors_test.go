package trakt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	silosdk "github.com/dango-service/go-silo"
)

func TestSiloEpisodeCatalogDoesNotReportQuotaOrServerErrorsAsPermissions(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "silo-errors.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "user", Username: "user"}); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("silo-errors-fixture")
	token, err := crypto.Encrypt("sa_fixture", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{429, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("source was mutated")
				}
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(status)
			}))
			defer server.Close()
			conn := &model.MediaConnection{ID: "conn", UserID: "user", ServerType: "silo", ServerURL: server.URL, ServerToken: token, RemoteUserID: "profile", IsActive: true}
			if err := db.UpsertConnection(ctx, conn); err != nil {
				t.Fatal(err)
			}
			d := &Dispatcher{db: db, encKey: key, httpClient: server.Client()}
			_, _, err := d.siloEpisodeCatalog(ctx, &model.OutboxItem{UserID: "user"}, &model.PlaybackObservation{SourceKey: "silo:conn:profile:lib:ep"})
			if err == nil || strings.Contains(err.Error(), "permissions") {
				t.Fatalf("wrong source diagnosis: %v", err)
			}
			var original *silosdk.HTTPError
			if !errors.As(err, &original) || original.StatusCode != status {
				t.Fatalf("lost source status: %v", err)
			}
			if status == 429 {
				var quota *contracts.RateLimitError
				if !errors.Is(err, contracts.ErrRateLimited) || !errors.As(err, &quota) || quota.Delay != 7*time.Second {
					t.Fatalf("lost source backoff: %v", err)
				}
			}
		})
	}
}
