package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	ani "github.com/dango-service/go-anilist"
	mal "github.com/dango-service/go-myanimelist"
)

func TestAdultPolicyRoutesByProfileAndCatalog(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u", Username: "policy", PasswordHash: "fixture", Role: "member", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "mal", UserID: "u", Tracker: "myanimelist", ClientID: "fixture", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	var response string
	var status int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
		}
		if r.URL.Path == "/manga/152415" {
			fmt.Fprint(w, `{"id":152415,"nsfw":"black","genres":[{"id":49,"name":"Erotica"}]}`)
			return
		}
		if r.URL.Path == "/anime/42" {
			fmt.Fprint(w, `{"id":42,"nsfw":"white","rating":"r+","genres":[]}`)
			return
		}
		fmt.Fprint(w, response)
	}))
	defer server.Close()
	dispatcher := NewMultiDispatcher(db, nil, server.Client(), []ani.ClientOption{ani.WithBaseURL(server.URL)}, []mal.ClientOption{mal.WithBaseURL(server.URL)}, nil, nil)
	if err := db.SaveSyncRules(ctx, "u", &model.SyncRules{PrivateAdultAnime: true, PrivateAdultReading: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateUser(ctx, &model.User{ID: "other", Username: "other", PasswordHash: "fixture", Role: "member", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	private, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "other", MediaType: "manga", MediaItemID: "anilist:101517"}, "myanimelist")
	if err != nil || private {
		t.Fatalf("disabled rule on another profile: private=%v err=%v", private, err)
	}
	for _, tc := range []struct {
		name, mediaType, tracker, result string
		wantPrivate, wantSkipped         bool
	}{
		{"adult reading to AniList", "manga", "anilist", `{"data":{"Media":{"id":101517,"type":"MANGA","isAdult":true}}}`, true, false},
		{"adult reading to MAL", "manga", "myanimelist", `{"data":{"Media":{"id":101517,"type":"MANGA","isAdult":true}}}`, false, true},
		{"ordinary reading to MAL", "manga", "myanimelist", `{"data":{"Media":{"id":101517,"type":"MANGA","isAdult":false}}}`, false, false},
		{"series unaffected", "show", "myanimelist", `{}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response = tc.result
			private, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: tc.mediaType, MediaItemID: "anilist:101517"}, tc.tracker)
			if private != tc.wantPrivate || errors.Is(err, outbox.ErrSuperseded) != tc.wantSkipped || (err != nil && !tc.wantSkipped) {
				t.Fatalf("private=%v err=%v", private, err)
			}
		})
	}
	response = `{"data":{"Media":null}}`
	response = `{"data":{"Media":{"id":218581,"idMal":197298,"type":"MANGA","isAdult":false}}}`
	for _, tracker := range []string{"anilist", "myanimelist"} {
		private, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "manga", MediaItemID: "reading-pair:218581:197298", TargetMediaID: "unmapped"}, tracker)
		if err != nil || private {
			t.Fatalf("paired IDs for %s: private=%v err=%v", tracker, private, err)
		}
	}
	response = `{"data":{"Media":{"id":218581,"idMal":197298,"type":"MANGA","isAdult":true}}}`
	if private, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "manga", MediaItemID: "reading-pair:218581:197298"}, "anilist"); err != nil || !private {
		t.Fatalf("paired adult entry must be private on AniList: private=%v err=%v", private, err)
	}
	if _, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "manga", MediaItemID: "reading-pair:218581:197298"}, "myanimelist"); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("paired adult entry must be excluded from MAL: %v", err)
	}
	response = `{"data":{"Media":null}}`
	for _, tracker := range []string{"anilist", "myanimelist"} {
		private, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "manga", MediaItemID: "mal:152415"}, tracker)
		if private || !errors.Is(err, outbox.ErrSuperseded) {
			t.Fatalf("MAL-only adult entry for %s: private=%v err=%v", tracker, private, err)
		}
	}
	if _, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "anime", MediaItemID: "mal:42"}, "myanimelist"); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("MAL-only R+ anime should be skipped: %v", err)
	}
	response = `{"data":{"Media":{"id":101517,"type":"MANGA"}}}`
	if _, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "manga", MediaItemID: "anilist:101517"}, "myanimelist"); err == nil {
		t.Fatal("an unknown AniList classification must not allow synchronization")
	}
	status = http.StatusTooManyRequests
	response = `{"errors":[{"message":"rate limited"}]}`
	if _, err := dispatcher.adultContentPolicy(ctx, &model.OutboxItem{UserID: "u", MediaType: "manga", MediaItemID: "mal:152415"}, "myanimelist"); err == nil || errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("AniList rate limit must not be interpreted as a missing entry: %v", err)
	}
}
