package jellyfin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/go-jellyfin"
)

func TestNormalizeWebhook_EpisodeSuccess(t *testing.T) {
	payload := &jellyfin.WebhookPayload{
		NotificationType:   jellyfin.NotificationPlaybackStop,
		Username:           "Test User",
		ServerName:         "Home-Jellyfin",
		ItemType:           "Episode",
		SeriesName:         "Clannad After Story (Anime)",
		Name:               "The Palm of a Tiny Hand",
		SeasonNumber:       2,
		EpisodeNumber:      22,
		PlayedToCompletion: true,
		ItemID:             "jf-item-999",
		ProviderIds: jellyfin.ProviderIds{
			"AniDB": "5804",
			"Tvdb":  "80240",
		},
	}

	ev, err := NormalizeWebhook(payload, "Test User")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ev.MediaType != "anime" {
		t.Errorf("expected mediaType anime, got %s", ev.MediaType)
	}
	if ev.SeriesTitle != "Clannad After Story (Anime)" {
		t.Errorf("expected Clannad After Story, got %s", ev.SeriesTitle)
	}
	if ev.SeasonNumber != 2 {
		t.Errorf("expected season 2, got %d", ev.SeasonNumber)
	}
	if ev.EpisodeNumber != 22 {
		t.Errorf("expected episode 22, got %d", ev.EpisodeNumber)
	}
	if ev.AniDB != "5804" {
		t.Errorf("expected anidb 5804, got %s", ev.AniDB)
	}
}

func TestNormalizeWebhook_UserMismatch(t *testing.T) {
	payload := &jellyfin.WebhookPayload{
		NotificationType:   jellyfin.NotificationPlaybackStop,
		Username:           "Stranger",
		PlayedToCompletion: true,
	}

	_, err := NormalizeWebhook(payload, "Test User")
	if !errors.Is(err, ErrUserMismatch) {
		t.Errorf("expected ErrUserMismatch, got %v", err)
	}
}

func TestNormalizeWebhook_UserDataSavedRequiresWatchedStateCheck(t *testing.T) {
	payload := &jellyfin.WebhookPayload{NotificationType: jellyfin.NotificationUserDataSaved, Username: "Test User", ItemType: "Episode", ItemID: "episode-1", SeriesName: "Example", EpisodeNumber: 2}
	ev, err := NormalizeWebhook(payload, "Test User")
	if err != nil || ev.RatingKey != "episode-1" {
		t.Fatalf("UserDataSaved was rejected before server watch-state validation: event=%+v error=%v", ev, err)
	}
	payload.ItemType = "Series"
	if _, err := NormalizeWebhook(payload, "Test User"); !errors.Is(err, ErrNotScrobbable) {
		t.Fatalf("non-video item was accepted: %v", err)
	}
}

func TestService_VerifyConnectionAndLibraries(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/Users" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[
				{"Id": "jf-usr-1", "Name": "Test User"}
			]`))
			return
		}
		if r.URL.Path == "/Users/jf-usr-1/Views" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"Items": [
					{"Id": "folder-1", "Name": "Anime", "CollectionType": "tvshows"}
				]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	svc := NewService("dango-test", jellyfin.WithHTTPClient(ts.Client()))
	users, err := svc.VerifyConnection(context.Background(), ts.URL, "valid-jf-token-123")
	if err != nil {
		t.Fatalf("unexpected verify error: %v", err)
	}
	if len(users) != 1 || users[0].Name != "Test User" {
		t.Errorf("expected user Test User, got %v", users)
	}

	views, err := svc.GetLibraries(context.Background(), ts.URL, "valid-jf-token-123", "jf-usr-1")
	if err != nil {
		t.Fatalf("unexpected get libraries error: %v", err)
	}
	if len(views) != 1 || views[0].Name != "Anime" {
		t.Errorf("expected 1 view named Anime, got %v", views)
	}
}
