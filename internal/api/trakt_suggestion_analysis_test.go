package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestTraktSuggestionAnalyzesExistingReviewWithoutSyncing(t *testing.T) {
	for _, source := range []string{"plex", "jellyfin"} {
		t.Run(source, func(t *testing.T) {
			f := newTraktSuggestionTestFixture(t, true)
			id := f.add(t, "analyze", 3, nil)
			ctx := context.Background()
			review, err := f.db.GetReviewByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var scope map[string]any
			if err := json.Unmarshal([]byte(review.SourceScope), &scope); err != nil {
				t.Fatal(err)
			}
			delete(scope, "episode_suggestion")
			delete(scope, "source_season")
			delete(scope, "manual_episode_mapping")
			encoded, _ := json.Marshal(scope)
			if _, err := f.db.SQLDB().ExecContext(ctx, `UPDATE user_reviews SET source_scope = ?, candidate_target_id = '', proposed_src_range = '3', proposed_target_range = '', target_range = '' WHERE id = ?`, string(encoded), id); err != nil {
				t.Fatal(err)
			}
			token, err := crypto.Encrypt("fixture-token", f.server.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "auth", UserID: f.userID, Tracker: "trakt", ClientID: "fixture-client", AccessToken: token, IsEnabled: true}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.UpsertConnection(ctx, &model.MediaConnection{ID: "source", UserID: f.userID, ServerType: source,
				ServerURL: "https://source.example", ServerToken: token, RemoteUserID: "profile", IsActive: true}); err != nil {
				t.Fatal(err)
			}
			observation, err := f.db.ObserveSourcePlayback(ctx, source, f.userID, "source", "episode", "session", time.Now().UTC(), 0, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.SavePlaybackObservation(ctx, "event-analyze", observation); err != nil {
				t.Fatal(err)
			}
			reads := 0
			f.server.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet {
					t.Errorf("analyzing a review attempted a tracker mutation: %s %s", request.Method, request.URL)
					return nil, fmt.Errorf("unexpected mutation")
				}
				reads++
				var data any
				switch request.URL.Path {
				case "/library/metadata/episode":
					data = map[string]any{"MediaContainer": map[string]any{"Metadata": []any{map[string]any{"type": "episode", "parentIndex": 2, "index": 3, "grandparentRatingKey": "series"}}}}
				case "/library/metadata/series/allLeaves":
					var episodes []any
					for number := 1; number <= 3; number++ {
						episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": 2, "index": number, "title": fmt.Sprintf("Chapter %d", number), "Guid": []any{map[string]string{"id": fmt.Sprintf("tvdb://%d", 1000+number)}}})
					}
					data = map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}}
				case "/Users/profile/Items/episode":
					data = map[string]any{"Id": "episode", "Type": "Episode", "ParentIndexNumber": 2, "IndexNumber": 3, "SeriesId": "series"}
				case "/Shows/series/Episodes":
					var episodes []any
					for number := 1; number <= 3; number++ {
						episodes = append(episodes, map[string]any{"Id": fmt.Sprint(number), "Type": "Episode", "ParentIndexNumber": 2, "IndexNumber": number, "Name": fmt.Sprintf("Chapter %d", number), "ProviderIds": map[string]string{"Tvdb": fmt.Sprint(1000 + number)}})
					}
					data = map[string]any{"Items": episodes, "TotalRecordCount": 3}
				case "/shows/40/seasons":
					var episodes []any
					for number := 1; number <= 3; number++ {
						episodes = append(episodes, map[string]any{"season": 1, "number": 12 + number, "title": fmt.Sprintf("Chapter %d", number), "ids": map[string]int{"tvdb": 1000 + number}})
					}
					data = []any{map[string]any{"number": 1, "episodes": episodes}}
				default:
					t.Errorf("unexpected catalog lookup %s", request.URL)
					return nil, fmt.Errorf("unexpected catalog lookup")
				}
				body, _ := json.Marshal(data)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: request}, nil
			})})
			response := f.request(http.MethodPost, "/api/v1/review/"+id+"/suggest-episodes", `{}`)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"suggested":true`) || reads != 3 {
				t.Fatalf("analysis failed: %d %s reads=%d", response.Code, response.Body.String(), reads)
			}
			review, err = f.db.GetReviewByID(ctx, id)
			if err != nil || review == nil || review.Status != "pending" {
				t.Fatalf("analysis must leave the review pending: %+v (%v)", review, err)
			}
			proposal := database.ReviewEpisodeSuggestion(review)
			if proposal == nil || proposal.SourceSeason != 2 || proposal.SourceStart != 1 || proposal.SourceEnd != 3 || proposal.TargetSeason != 1 || proposal.TargetStart != 13 || proposal.TargetEnd != 15 {
				t.Fatalf("analysis did not produce the catalog-backed block: %+v", proposal)
			}
			event, err := f.db.GetOutboxItemByID(ctx, "event-analyze")
			if err != nil || event.Status != "review" || event.SeasonNumber != 2 || event.EpisodeNumber != 3 {
				t.Fatalf("analysis must not requeue or remap playback: %+v (%v)", event, err)
			}
			f.assertOverride(t, 0, 0, 0, 0, "")
		})
	}
}

func TestTraktSuggestionAnalysisRequiresOptInAndOwnership(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, false)
	id := f.add(t, "disabled-analysis", 3, nil)
	f.server.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		t.Errorf("analysis preconditions must be checked before any network call: %s", request.URL)
		return nil, fmt.Errorf("network forbidden")
	})})
	if response := f.request(http.MethodPost, "/api/v1/review/"+id+"/suggest-episodes", `{}`); response.Code != http.StatusConflict {
		t.Fatalf("disabled analysis: %d %s", response.Code, response.Body.String())
	}
	other := &model.User{ID: "other-owner", Username: "other-owner", Role: "member", Enabled: true}
	if err := f.db.CreateUser(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	otherID := f.add(t, "other-owner", 3, func(spec *traktSuggestionTestSpec) { spec.userID = other.ID })
	if _, err := f.db.SQLDB().Exec(`UPDATE users SET role = 'member' WHERE id = ?`, f.userID); err != nil {
		t.Fatal(err)
	}
	if response := f.request(http.MethodPost, "/api/v1/review/"+otherID+"/suggest-episodes", `{}`); response.Code != http.StatusForbidden {
		t.Fatalf("another profile's review: %d %s", response.Code, response.Body.String())
	}
	for _, row := range f.rows {
		event, err := f.db.GetOutboxItemByID(context.Background(), row.event.ID)
		if err != nil || event.Status != "review" {
			t.Fatalf("failed analysis changed playback: %+v (%v)", event, err)
		}
	}
	f.assertOverride(t, 0, 0, 0, 0, "")
}

func TestTraktBatchMemberReviewAnalysis(t *testing.T) {
	for _, source := range []string{"plex", "jellyfin"} {
		t.Run(source, func(t *testing.T) {
			f := newTraktSuggestionTestFixture(t, true)
			id := f.add(t, "analyze-batch", 1, nil)
			ctx := context.Background()
			if _, err := f.db.SQLDB().ExecContext(ctx, `UPDATE sync_outbox SET episode_number=3 WHERE id='event-analyze-batch'`); err != nil {
				t.Fatal(err)
			}
			if err := f.db.SaveHistoryBatch(ctx, "event-analyze-batch", []model.HistoryEpisode{{Season: 2, Number: 1}, {Season: 2, Number: 2}, {Season: 2, Number: 3}}); err != nil {
				t.Fatal(err)
			}
			review, err := f.db.GetReviewByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var scope map[string]any
			if err := json.Unmarshal([]byte(review.SourceScope), &scope); err != nil {
				t.Fatal(err)
			}
			delete(scope, "episode_suggestion")
			delete(scope, "source_season")
			delete(scope, "manual_episode_mapping")
			encoded, _ := json.Marshal(scope)
			if _, err := f.db.SQLDB().ExecContext(ctx, `UPDATE user_reviews SET source_scope = ?, candidate_target_id = '', proposed_src_range = '3', proposed_target_range = '', target_range = '' WHERE id = ?`, string(encoded), id); err != nil {
				t.Fatal(err)
			}
			token, err := crypto.Encrypt("fixture-token", f.server.encKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "auth", UserID: f.userID, Tracker: "trakt", ClientID: "fixture-client", AccessToken: token, IsEnabled: true}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.UpsertConnection(ctx, &model.MediaConnection{ID: "source", UserID: f.userID, ServerType: source,
				ServerURL: "https://source.example", ServerToken: token, RemoteUserID: "profile", IsActive: true}); err != nil {
				t.Fatal(err)
			}
			observation, err := f.db.ObserveSourcePlayback(ctx, source, f.userID, "source", "episode", "session", time.Now().UTC(), 0, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.SavePlaybackObservation(ctx, "event-analyze-batch", observation); err != nil {
				t.Fatal(err)
			}
			reads := 0
			f.server.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet {
					t.Errorf("analyzing a review attempted a tracker mutation: %s %s", request.Method, request.URL)
					return nil, fmt.Errorf("unexpected mutation")
				}
				reads++
				var data any
				switch request.URL.Path {
				case "/library/metadata/episode":
					data = map[string]any{"MediaContainer": map[string]any{"Metadata": []any{map[string]any{"type": "episode", "parentIndex": 2, "index": 3, "grandparentRatingKey": "series"}}}}
				case "/library/metadata/series/allLeaves":
					var episodes []any
					for number := 1; number <= 3; number++ {
						episodes = append(episodes, map[string]any{"type": "episode", "parentIndex": 2, "index": number, "title": fmt.Sprintf("Chapter %d", number), "Guid": []any{map[string]string{"id": fmt.Sprintf("tvdb://%d", 1000+number)}}})
					}
					data = map[string]any{"MediaContainer": map[string]any{"Metadata": episodes}}
				case "/Users/profile/Items/episode":
					data = map[string]any{"Id": "episode", "Type": "Episode", "ParentIndexNumber": 2, "IndexNumber": 3, "SeriesId": "series"}
				case "/Shows/series/Episodes":
					var episodes []any
					for number := 1; number <= 3; number++ {
						episodes = append(episodes, map[string]any{"Id": fmt.Sprint(number), "Type": "Episode", "ParentIndexNumber": 2, "IndexNumber": number, "Name": fmt.Sprintf("Chapter %d", number), "ProviderIds": map[string]string{"Tvdb": fmt.Sprint(1000 + number)}})
					}
					data = map[string]any{"Items": episodes, "TotalRecordCount": 3}
				case "/shows/40/seasons":
					var episodes []any
					for number := 1; number <= 3; number++ {
						episodes = append(episodes, map[string]any{"season": 1, "number": 12 + number, "title": fmt.Sprintf("Chapter %d", number), "ids": map[string]int{"tvdb": 1000 + number}})
					}
					data = []any{map[string]any{"number": 1, "episodes": episodes}}
				default:
					t.Errorf("unexpected catalog lookup %s", request.URL)
					return nil, fmt.Errorf("unexpected catalog lookup")
				}
				body, _ := json.Marshal(data)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: request}, nil
			})})
			response := f.request(http.MethodPost, "/api/v1/review/"+id+"/suggest-episodes", `{}`)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"suggested":true`) || reads != 3 {
				t.Fatalf("analysis failed: %d %s reads=%d", response.Code, response.Body.String(), reads)
			}
			review, err = f.db.GetReviewByID(ctx, id)
			if err != nil || review == nil || review.Status != "pending" {
				t.Fatalf("analysis must leave the review pending: %+v (%v)", review, err)
			}
			proposal := database.ReviewEpisodeSuggestion(review)
			if proposal == nil || proposal.SourceSeason != 2 || proposal.SourceStart != 1 || proposal.SourceEnd != 3 || proposal.TargetSeason != 1 || proposal.TargetStart != 13 || proposal.TargetEnd != 15 {
				t.Fatalf("analysis did not produce the catalog-backed block: %+v", proposal)
			}
			event, err := f.db.GetOutboxItemByID(ctx, "event-analyze-batch")
			if err != nil || event.Status != "review" || event.SeasonNumber != 2 || event.EpisodeNumber != 3 {
				t.Fatalf("analysis must not requeue or remap playback: %+v (%v)", event, err)
			}
			f.assertOverride(t, 0, 0, 0, 0, "")

			// Alien member not in batch must be rejected with 409
			var alienScope map[string]any
			_ = json.Unmarshal([]byte(review.SourceScope), &alienScope)
			alienScope["idempotency_key"] = "plex:suggestion:analyze-batch"
			alienEncoded, _ := json.Marshal(alienScope)
			alienReview := &model.ReviewItem{
				ID: "review-alien-batch-member-" + source, UserID: f.userID, SeriesTitle: "Example split season",
				SourceProvider: "tvdb", SourceID: "100", SourceScope: string(alienEncoded),
				Season: 2, Episode: 99, TargetProvider: "trakt", TargetID: "40", CandidateTargetID: "40",
				Status: "pending",
			}
			if _, err := f.db.SQLDB().ExecContext(ctx, `INSERT INTO user_reviews
				(id,user_id,series_title,source_provider,source_id,source_scope,season,episode,target_provider,target_id,candidate_target_id,
				proposed_src_range,proposed_target_range,target_range,status,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				alienReview.ID, alienReview.UserID, alienReview.SeriesTitle, alienReview.SourceProvider, alienReview.SourceID, alienReview.SourceScope,
				alienReview.Season, alienReview.Episode, alienReview.TargetProvider, alienReview.TargetID, alienReview.CandidateTargetID,
				"", "", "", alienReview.Status, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			alienResp := f.request(http.MethodPost, "/api/v1/review/"+alienReview.ID+"/suggest-episodes", `{}`)
			if alienResp.Code != http.StatusConflict {
				t.Fatalf("alien member must return 409: %d %s", alienResp.Code, alienResp.Body.String())
			}
		})
	}
}
