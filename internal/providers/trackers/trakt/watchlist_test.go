package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestWatchlistPlansUseNativeMembershipWithoutWritingHistory(t *testing.T) {
	for _, media := range []string{"anime", "show", "movie"} {
		t.Run(media, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(filepath.Join(t.TempDir(), "trakt.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.CreateUser(ctx, &model.User{ID: "viewer", Username: "viewer", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			present, watched, writes := false, false, 0
			kind, singular := "shows", "show"
			if media == "movie" {
				kind, singular = "movies", "movie"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == "GET" && r.URL.Path == "/sync/history/"+kind+"/40":
					if watched {
						fmt.Fprint(w, `[{"id":123}]`)
					} else {
						fmt.Fprint(w, `[]`)
					}
				case r.Method == "GET" && r.URL.Path == "/sync/watchlist/"+kind:
					if present {
						fmt.Fprintf(w, `[{"rank":1,"type":%q,%q:{"ids":{"trakt":40}}}]`, singular, singular)
					} else {
						fmt.Fprint(w, `[]`)
					}
				case r.Method == "POST" && r.URL.Path == "/sync/watchlist":
					var body map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if len(body) != 1 || body[kind] == nil {
						t.Error("wrong native kind", string(body[kind]))
					}
					writes++
					present = true
					fmt.Fprintf(w, `{"added":{%q:1},"not_found":{"shows":[],"movies":[]}}`, kind)
				default:
					t.Errorf("unexpected remote operation %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected", 500)
				}
			}))
			defer server.Close()
			module := NewModule(db, nil, server.Client(), gotrakt.WithBaseURL(server.URL))
			opened, err := module.OpenAccount(ctx, contracts.AccountBinding{UserID: "viewer", Enabled: true, ClientID: "fixture-client", AccessToken: "fixture-token"})
			if err != nil {
				t.Fatal(err)
			}
			req := contracts.SyncRequest{EventID: "plan", UserID: "viewer", MediaType: "plan_" + media, TargetMediaID: "trakt:40"}
			if _, err := opened.Execute(ctx, req); err != nil {
				t.Fatal(err)
			}
			if _, err := opened.Execute(ctx, req); err != nil {
				t.Fatal("uncertain retry did not recognize its own membership", err)
			}
			if writes != 1 {
				t.Fatal("planning duplicated membership", writes)
			}
			req.EventID = "external-member"
			if _, err := opened.Execute(ctx, req); !errors.Is(err, outbox.ErrSuperseded) {
				t.Fatal("external membership was overwritten", err)
			}
			watched = true
			present = false
			req.EventID = "already-watched"
			if _, err := opened.Execute(ctx, req); !errors.Is(err, outbox.ErrSuperseded) {
				t.Fatal("watched title replanned", err)
			}
			if writes != 1 {
				t.Fatal("existing state caused another write", writes)
			}
		})
	}
}
