package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestMemberFullScanUsesOnlyOwnSiloConnection(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	if _, err := db.SQLDB().ExecContext(ctx, "UPDATE users SET role='member' WHERE id=?", user.ID); err != nil {
		t.Fatal(err)
	}
	calls := 0
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/v2/user/libraries" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer source.Close()
	token, err := crypto.Encrypt("sa_fixture", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	other := &model.User{ID: "other-scan-user", Username: "other_scan", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	conn := &model.MediaConnection{ID: "other-silo", UserID: other.ID, ServerType: "silo", ServerURL: source.URL, ServerToken: token, RemoteUserID: "other-profile", IsActive: true}
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	response := siloCall(s, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if response.Code != http.StatusConflict || calls != 0 {
		t.Fatalf("accessed another user's connection: %d calls=%d", response.Code, calls)
	}
	conn.ID, conn.UserID, conn.RemoteUserID = "own-silo", user.ID, "own-profile"
	conn.WebhookSecret = "own-secret"
	if err := db.UpsertConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	response = siloCall(s, session, "POST", "/api/v1/sync/full-scan?source=silo", nil)
	if response.Code != http.StatusOK || calls != 1 {
		t.Fatalf("member scan failed: %d calls=%d %s", response.Code, calls, response.Body.String())
	}
}
