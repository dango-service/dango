package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/playback"
)

func TestJellyfinScanPreservesHistoricalEvidence(t *testing.T) {
	s, db, user, token := setupTestServer(t)
	defer db.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/profile/Items":
			fmt.Fprint(w, `{"Items":[{"Id":"e1","Type":"Episode","Name":"One","SeriesId":"series","SeriesName":"Example","IndexNumber":1,"ParentIndexNumber":1,"UserData":{"Played":true,"LastPlayedDate":"2025-01-01T20:00:00Z"}}],"TotalRecordCount":1}`)
		case "/Users/profile/Items/e1":
			fmt.Fprint(w, `{"Id":"e1","Type":"Episode","Name":"Episode","SeriesId":"series","ParentId":"series","UserData":{"Played":true}}`)
		case "/Users/profile/Items/series":
			fmt.Fprint(w, `{"Id":"series","Type":"Series","Name":"Example","ParentId":"library","ProviderIds":{"Tvdb":"12345"},"Genres":["Anime"]}`)
		case "/Users/profile/Items/library":
			fmt.Fprint(w, `{"Id":"library","Type":"CollectionFolder","Name":"Anime"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	encrypted, err := crypto.Encrypt("test", s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertConnection(context.Background(), &model.MediaConnection{ID: "review-jf", UserID: user.ID, ServerType: "jellyfin", ServerName: "Jellyfin", ServerURL: remote.URL, ServerToken: encrypted, RemoteUserID: "profile", RemoteUsername: "Alice", WebhookSecret: "review-secret", AllowedLibs: `["library"]`, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "review-mal", UserID: user.ID, Tracker: "myanimelist", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/sync/full-scan?source=jellyfin"
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("scan %d: %s", rec.Code, rec.Body.String())
	}
	pending, err := outbox.NewRepository(db.SQLDB()).FetchPending(context.Background(), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending=%v err=%v response=%s", pending, err, rec.Body.String())
	}
	obs, err := db.GetPlaybackObservation(context.Background(), pending[0].ID)
	if err != nil || obs == nil {
		t.Fatalf("observation=%v err=%v", obs, err)
	}
	if !obs.Historical {
		t.Error("full scan was labeled live rather than historical")
	}
	finish := "2025-06-01"
	plan, err := playback.BuildPlan(playback.Input{Before: database.TrackerState{Exists: true, Status: "COMPLETED", Progress: 12, FinishedAt: &finish}, Progress: 1, Total: 12, TargetFinished: true, Settings: model.SyncSettings{AutoRewatch: true, AutoComplete: true}, Rules: model.SyncRules{StartedAt: true, FinishedAt: true, Repeats: true}, Observation: obs})
	if err != nil {
		t.Fatal(err)
	}
	if plan.NewCycle {
		t.Errorf("old 2025-01 playback before known finish %s incorrectly starts rewatch: %+v", finish, plan)
	}
}
