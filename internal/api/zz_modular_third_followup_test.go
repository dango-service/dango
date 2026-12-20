package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
)

type thirdRoundLibrary struct {
	observation *model.PlaybackObservation
	stalled     bool
}

func (m *thirdRoundLibrary) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{ID: "second-source", Role: contracts.RoleLibrary, Available: true, Capabilities: contracts.Capabilities{MediaTypes: []contracts.MediaType{contracts.MediaTypeAnime, contracts.MediaTypeMovie}}}
}
func (m *thirdRoundLibrary) OpenConnection(context.Context, contracts.ConnectionBinding) (contracts.LibraryConnection, error) {
	return m, nil
}
func (m *thirdRoundLibrary) Descriptor() contracts.ProviderDescriptor { return m.Describe() }
func (m *thirdRoundLibrary) ReadObservations(context.Context, contracts.ScanRequest) (contracts.ObservationPage, error) {
	if m.stalled {
		return contracts.ObservationPage{HasMore: true}, nil
	}
	return contracts.ObservationPage{Observations: []model.PlaybackObservation{*m.observation}}, nil
}
func thirdRoundRegister(t *testing.T, s *Server, mod *thirdRoundLibrary) {
	t.Helper()
	reg := registry.New()
	if err := reg.RegisterLibrary(mod); err != nil {
		t.Fatal(err)
	}
	s.SetProviderRegistry(reg)
}

func TestAuditModularThirdOpaqueIDMustNotBecomeEpisodeCoordinates(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	secondRoundConnection(t, s, db, user, "opaque-conn")
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &model.PlaybackObservation{SourceKey: "native-episode-42", MediaType: "anime", MediaItemID: "tvdb:100", SeriesTitle: "Fixture", WatchedAt: &at, Historical: true}})
	rec := secondRoundScan(s, session)
	var count int
	if err := db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count > 0 {
		var season, episode int
		if err := db.SQLDB().QueryRow("SELECT season_number,episode_number FROM sync_outbox LIMIT 1").Scan(&season, &episode); err != nil {
			t.Fatal(err)
		}
		t.Logf("HTTP=%d inferred=S%dE%d metadata_has_no_coordinates body=%s", rec.Code, season, episode, rec.Body.String())
	}
	if count > 0 {
		t.Error("opaque native identifier must not prove season 1 episode 42; reject/review incomplete observation")
	}
}

func TestAuditModularThirdMovieRoutingMustRespectSyncShows(t *testing.T) {
	for _, fixture := range []struct {
		name         string
		anime, shows bool
		want         int
	}{{"shows_only", false, true, 1}, {"anime_only", true, false, 0}} {
		t.Run(fixture.name, func(t *testing.T) {
			s, db, user, session := setupTestServer(t)
			defer db.Close()
			secondRoundConnection(t, s, db, user, "movie-conn")
			if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "movie-conn-trakt", UserID: user.ID, Tracker: "trakt", ClientID: "fixture", IsEnabled: true, SyncAnime: fixture.anime, SyncShows: fixture.shows}); err != nil {
				t.Fatal(err)
			}
			at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
			thirdRoundRegister(t, s, &thirdRoundLibrary{observation: &model.PlaybackObservation{SourceKey: "movie-viewing-1", MediaType: "movie", MediaItemID: "tmdb:100", SeriesTitle: "Fixture movie", WatchedAt: &at, Historical: true}})
			rec := secondRoundScan(s, session)
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
			}
			var count int
			if err := db.SQLDB().QueryRow("SELECT count(*) FROM sync_outbox WHERE media_type='movie'").Scan(&count); err != nil {
				t.Fatal(err)
			}
			t.Logf("SyncAnime=%t SyncShows=%t movie_tasks=%d expected=%d", fixture.anime, fixture.shows, count, fixture.want)
			if count != fixture.want {
				t.Error("movie routing ignores operation-specific eligibility and uses SyncAnime")
			}
		})
	}
}

func TestAuditModularThirdStalledCursorCannotMeanCompleted(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	secondRoundConnection(t, s, db, user, "cursor-conn")
	thirdRoundRegister(t, s, &thirdRoundLibrary{stalled: true})
	rec := secondRoundScan(s, session)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	t.Logf("provider_HasMore=true provider_NextCursor=empty HTTP=%d body=%s", rec.Code, rec.Body.String())
	if rec.Code == http.StatusOK && body["status"] == "completed" {
		t.Error("invalid or stalled cursor is an incomplete/error condition, not proof of catalog exhaustion")
	}
}
