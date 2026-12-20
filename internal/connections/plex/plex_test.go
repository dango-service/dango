package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dango-service/go-plex"
)

func TestNormalizeWebhook_AnimeEpisode(t *testing.T) {
	payload := &plex.WebhookPayload{
		Event: plex.EventMediaScrobble,
		Account: plex.WebhookAccount{
			Title: "Test User",
		},
		Server: plex.WebhookServer{
			Title: "Home-NAS",
		},
		Metadata: plex.MetadataItem{
			Type:                "episode",
			Title:               "The Dango Family",
			ParentTitle:         "Season 1",
			ParentIndex:         1,
			Index:               12,
			GrandparentTitle:    "Clannad",
			LibrarySectionID:    plex.FlexibleID("1"),
			LibrarySectionTitle: "Anime TV",
			Guids: []plex.Guid{
				{ID: "anidb://5804"},
				{ID: "tvdb://80240"},
			},
		},
	}

	ev, err := NormalizeWebhook(payload, []string{"1", "4"}, "Test User")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ev.MediaType != "anime" {
		t.Errorf("expected mediaType anime, got %s", ev.MediaType)
	}
	if ev.SeriesTitle != "Clannad" {
		t.Errorf("expected seriesTitle Clannad, got %s", ev.SeriesTitle)
	}
	if ev.SeasonNumber != 1 {
		t.Errorf("expected season 1, got %d", ev.SeasonNumber)
	}
	if ev.EpisodeNumber != 12 {
		t.Errorf("expected episode 12, got %d", ev.EpisodeNumber)
	}
	if ev.AniDB != "5804" {
		t.Errorf("expected anidb 5804, got %s", ev.AniDB)
	}
	if ev.TVDB != "80240" {
		t.Errorf("expected tvdb 80240, got %s", ev.TVDB)
	}
}

func TestNormalizeWebhook_Filtering(t *testing.T) {
	payload := &plex.WebhookPayload{
		Event: plex.EventMediaScrobble,
		Account: plex.WebhookAccount{
			Title: "OtherUser",
		},
		Metadata: plex.MetadataItem{
			LibrarySectionID: plex.FlexibleID("99"),
		},
	}

	// 1. User mismatch
	_, err := NormalizeWebhook(payload, []string{"1"}, "Test User")
	if !errors.Is(err, ErrUserMismatch) {
		t.Errorf("expected ErrUserMismatch, got %v", err)
	}

	// 2. Library filtered out
	_, err = NormalizeWebhook(payload, []string{"1", "2"}, "OtherUser")
	if !errors.Is(err, ErrLibraryIgnored) {
		t.Errorf("expected ErrLibraryIgnored, got %v", err)
	}
}

func TestService_PlexPIN(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{
				"id": 12345,
				"code": "abcd",
				"clientIdentifier": "dango-test",
				"expiresIn": 900
			}`))
			return
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"id": 12345,
				"code": "abcd",
				"clientIdentifier": "dango-test",
				"authToken": "test-user-auth-token-xyz"
			}`))
			return
		}
	}))
	defer ts.Close()

	svc := NewService("dango-test",
		plex.WithPinsURL(ts.URL),
		plex.WithHTTPClient(ts.Client()),
	)

	pin, err := svc.CreatePIN(context.Background())
	if err != nil {
		t.Fatalf("failed to create pin: %v", err)
	}
	if pin.ID != 12345 {
		t.Errorf("expected pin ID 12345, got %d", pin.ID)
	}

	checked, err := svc.CheckPIN(context.Background(), pin.ID)
	if err != nil {
		t.Fatalf("failed to check pin: %v", err)
	}
	if !checked.IsClaimed() {
		t.Errorf("expected claimed pin")
	}
	if checked.AuthToken != "test-user-auth-token-xyz" {
		t.Errorf("expected token test-user-auth-token-xyz, got %s", checked.AuthToken)
	}
}

func TestSeriesAnimeIDsUseOnlySeriesGUIDs(t *testing.T) {
	episode := &plex.MetadataItem{Type: "episode", Guids: []plex.Guid{{ID: "mal://123"}}}
	if a, m := SeriesAnimeIDs(episode); a != "" || m != "" {
		t.Fatal("episode GUID treated as a series ID")
	}
	episode.GrandparentGuid = "com.plexapp.agents.myanimelist://55?lang=en"
	if a, m := SeriesAnimeIDs(episode); a != "" || m != "55" {
		t.Fatalf("parent GUID: %q, %q", a, m)
	}
	show := &plex.MetadataItem{Type: "show", Guid: "anilist://89", Guids: []plex.Guid{{ID: "mal://34"}}}
	if a, m := SeriesAnimeIDs(show); a != "89" || m != "34" {
		t.Fatalf("series GUIDs: %q, %q", a, m)
	}
}
