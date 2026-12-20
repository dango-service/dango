package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
)

func TestSavedLibraryConnectionTestingNeverSavesDrafts(t *testing.T) {
	for _, provider := range []string{"silo", "jellyfin"} {
		t.Run(provider, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			ctx := context.Background()
			reads := 0
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if r.Method != "GET" {
					t.Error("connection test mutated the source")
					return
				}
				if provider == "silo" {
					if r.Header.Get("X-Profile-Id") != "saved-profile" {
						t.Error("saved profile was not used")
					}
					fmt.Fprint(w, `{"items":[{"id":"video","name":"Series","type":"series"},{"id":"books","name":"Books","type":"ebooks"}]}`)
				} else {
					fmt.Fprint(w, `[{"Id":"saved-profile","Name":"Saved"}]`)
				}
			}))
			defer source.Close()
			cipher, err := crypto.Encrypt("sa_fixture", s.encKey)
			if err != nil {
				t.Fatal(err)
			}
			conn := &model.MediaConnection{ID: "saved-connection", UserID: user.ID, ServerType: provider, ServerURL: source.URL, ServerToken: cipher, RemoteUserID: "saved-profile", RemoteUsername: "Saved", AllowedLibs: "[]", IsActive: true}
			if err := db.UpsertConnection(ctx, conn); err != nil {
				t.Fatal(err)
			}
			if provider == "silo" {
				rr := siloCall(s, session, "GET", "/api/v1/integrations/silo/status", nil)
				if rr.Code != 200 || reads != 0 || !strings.Contains(rr.Body.String(), "saved-profile") || strings.Contains(rr.Body.String(), "sa_fixture") {
					t.Fatal(rr.Code, rr.Body.String(), reads)
				}
				rr = siloCall(s, session, "GET", "/api/v1/sync/routing", nil)
				var routes SyncRoutingResponse
				if err := json.Unmarshal(rr.Body.Bytes(), &routes); err != nil || rr.Code != 200 || len(routes.Libraries) != 1 || routes.Libraries[0].ID != "video" || len(routes.Libraries[0].Trackers) != 0 {
					t.Fatalf("routing must discover unselected video libraries, initially disabled: %s", rr.Body.String())
				}
			}
			rr := siloCall(s, session, "GET", "/api/v1/integrations/"+provider+"/test?server_url=http://draft.invalid&profile_id=draft", nil)
			if rr.Code != 200 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			stored, err := db.GetConnectionByID(ctx, conn.ID, user.ID)
			if err != nil || stored.ServerURL != source.URL || stored.RemoteUserID != "saved-profile" || stored.ServerToken != cipher {
				t.Fatal("connection test modified the saved binding", err)
			}
		})
	}
}
