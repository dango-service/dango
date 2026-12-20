package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

type traktSuggestionTestSpec struct {
	userID, tracker, sourceProvider, sourceID, targetID, mediaType string
	season, episode                                                int
	proposal                                                       model.EpisodeSuggestion
}

type traktSuggestionTestRow struct {
	review *model.ReviewItem
	event  *model.OutboxItem
}

type traktSuggestionTestFixture struct {
	server          *Server
	db              *database.DB
	userID, session string
	rows            []traktSuggestionTestRow
}

func newTraktSuggestionTestFixture(t *testing.T, enabled bool) *traktSuggestionTestFixture {
	t.Helper()
	srv, db, user, session := setupTestServer(t)
	t.Cleanup(func() { _ = db.Close() })
	settings, err := db.GetSyncSettings(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings.TraktEpisodeSuggestions = enabled
	if err := db.UpsertSyncSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	return &traktSuggestionTestFixture{server: srv, db: db, userID: user.ID, session: session}
}

func (f *traktSuggestionTestFixture) add(t *testing.T, name string, episode int, change func(*traktSuggestionTestSpec)) string {
	t.Helper()
	ctx := context.Background()
	spec := traktSuggestionTestSpec{
		userID: f.userID, tracker: "trakt", sourceProvider: "tvdb", sourceID: "100", targetID: "40", mediaType: "anime", season: 2, episode: episode,
		proposal: model.EpisodeSuggestion{SourceSeason: 2, SourceStart: 1, SourceEnd: 3, TargetSeason: 1, TargetStart: 13, TargetEnd: 15, MatchedEpisodes: 3,
			Evidence: []model.EpisodeSuggestionEvidence{{SourceEpisode: 1, TargetEpisode: 13, SourceTitle: "The Beginning", TargetTitle: "The Beginning", MatchedBy: "id"}}},
	}
	if change != nil {
		change(&spec)
	}
	spec.proposal.SourceSeason = spec.season
	key := "plex:suggestion:" + name
	sourceID := spec.sourceProvider + ":" + spec.sourceID
	scope, err := json.Marshal(map[string]any{"media_type": spec.mediaType, "source_media_item_id": sourceID,
		"source_season": spec.season, "idempotency_key": key, "episode_suggestion": spec.proposal})
	if err != nil {
		t.Fatal(err)
	}
	review := &model.ReviewItem{ID: "review-" + name, UserID: spec.userID, SeriesTitle: "Example split season", SourceProvider: spec.sourceProvider,
		SourceID: spec.sourceID, SourceScope: string(scope), Season: spec.season, Episode: spec.episode, TargetProvider: spec.tracker,
		TargetID: spec.targetID, CandidateTargetID: spec.targetID, Status: "pending", ProposedSrcRange: "1-3", ProposedTargetRange: "13-15", TargetRange: "13-15"}
	// Insert the fixture directly so different candidate IDs for the same
	// source episode coexist and can exercise the approval boundary.
	_, err = f.db.SQLDB().ExecContext(ctx, `INSERT INTO user_reviews
		(id,user_id,series_title,source_provider,source_id,source_scope,season,episode,target_provider,target_id,candidate_target_id,
		proposed_src_range,proposed_target_range,target_range,status,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		review.ID, review.UserID, review.SeriesTitle, review.SourceProvider, review.SourceID, review.SourceScope, review.Season, review.Episode,
		review.TargetProvider, review.TargetID, review.CandidateTargetID, review.ProposedSrcRange, review.ProposedTargetRange, review.TargetRange, review.Status, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	event := &model.OutboxItem{ID: "event-" + name, IdempotencyKey: key, UserID: spec.userID, Tracker: spec.tracker, MediaType: spec.mediaType,
		MediaItemID: sourceID, TargetMediaID: spec.tracker + ":" + spec.targetID, SeriesTitle: review.SeriesTitle,
		SeasonNumber: spec.season, EpisodeNumber: spec.episode, Status: "review", MaxRetries: 5}
	if err := f.server.outboxRepo.Enqueue(ctx, event); err != nil {
		t.Fatal(err)
	}
	storedReview, err := f.db.GetReviewByID(ctx, review.ID)
	if err != nil || storedReview == nil {
		t.Fatalf("load fixture review: %+v (%v)", storedReview, err)
	}
	storedEvent, err := f.db.GetOutboxItemByID(ctx, event.ID)
	if err != nil || storedEvent == nil {
		t.Fatalf("load fixture event: %+v (%v)", storedEvent, err)
	}
	f.rows = append(f.rows, traktSuggestionTestRow{review: storedReview, event: storedEvent})
	return review.ID
}

func (f *traktSuggestionTestFixture) block(t *testing.T) []string {
	t.Helper()
	var ids []string
	for episode := 1; episode <= 3; episode++ {
		ids = append(ids, f.add(t, fmt.Sprintf("block-%d", episode), episode, nil))
	}
	return ids
}

func (f *traktSuggestionTestFixture) distractors(t *testing.T) {
	t.Helper()
	f.add(t, "simkl", 2, func(s *traktSuggestionTestSpec) { s.tracker = "simkl" })
	f.add(t, "mal", 2, func(s *traktSuggestionTestSpec) { s.tracker = "mal" })
	f.add(t, "other-season", 2, func(s *traktSuggestionTestSpec) { s.season = 3 })
	f.add(t, "other-target", 2, func(s *traktSuggestionTestSpec) { s.targetID = "41" })
	f.add(t, "outside-range", 4, nil)
	f.add(t, "other-source", 2, func(s *traktSuggestionTestSpec) { s.sourceID = "200" })
	f.add(t, "other-provider", 2, func(s *traktSuggestionTestSpec) { s.sourceProvider = "tmdb" })
	f.add(t, "other-media-type", 2, func(s *traktSuggestionTestSpec) { s.mediaType = "show" })
	f.add(t, "other-range", 2, func(s *traktSuggestionTestSpec) {
		s.proposal.SourceEnd, s.proposal.TargetEnd, s.proposal.MatchedEpisodes = 4, 16, 4
	})
	other := &model.User{ID: "other-suggestion-user", Username: "other-suggestion-user", Role: "user", Enabled: true}
	if err := f.db.CreateUser(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	f.add(t, "other-user", 2, func(s *traktSuggestionTestSpec) { s.userID = other.ID })
}

func (f *traktSuggestionTestFixture) request(method, path, body string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	f.server.ServeHTTP(response, authenticatedRequest(method, path, f.session, strings.NewReader(body)))
	return response
}

func (f *traktSuggestionTestFixture) assertDecision(t *testing.T, ids []string, reviewStatus, eventStatus string) {
	t.Helper()
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	ctx := context.Background()
	for _, original := range f.rows {
		review, err := f.db.GetReviewByID(ctx, original.review.ID)
		if err != nil || review == nil {
			t.Fatalf("review disappeared: %+v (%v)", original.review, err)
		}
		event, err := f.db.GetOutboxItemByID(ctx, original.event.ID)
		if err != nil || event == nil {
			t.Fatalf("original event disappeared: %+v (%v)", original.event, err)
		}
		if !selected[original.review.ID] {
			if !reflect.DeepEqual(review, original.review) || !reflect.DeepEqual(event, original.event) {
				t.Fatalf("decision changed unrelated row %s: review=%+v event=%+v", original.review.ID, review, event)
			}
			continue
		}
		if review.Status != reviewStatus || event.Status != eventStatus {
			t.Fatalf("block row %s: review=%s event=%s, want %s/%s", review.ID, review.Status, event.Status, reviewStatus, eventStatus)
		}
		if event.SeasonNumber != original.event.SeasonNumber || event.EpisodeNumber != original.event.EpisodeNumber || event.MediaItemID != original.event.MediaItemID ||
			event.Tracker != original.event.Tracker || event.UserID != original.event.UserID || event.IdempotencyKey != original.event.IdempotencyKey || event.TargetMediaID != "trakt:40" {
			t.Fatalf("decision rewrote original source identity or coordinates: %+v", event)
		}
	}
	for _, table := range []string{"sync_outbox", "user_reviews"} {
		var count int
		if err := f.db.SQLDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != len(f.rows) {
			t.Fatalf("decision created or removed %s rows: count=%d want=%d (%v)", table, count, len(f.rows), err)
		}
	}
}

func (f *traktSuggestionTestFixture) assertOverride(t *testing.T, wantCount, sourceFirst, sourceLast, targetSeason int, targetRange string) {
	t.Helper()
	rules, err := f.db.GetOverrides(context.Background(), "")
	if err != nil || len(rules) != wantCount {
		t.Fatalf("override count=%d, want %d: %+v (%v)", len(rules), wantCount, rules, err)
	}
	if wantCount == 0 {
		return
	}
	rule := rules[0]
	var scope map[string]any
	if err := json.Unmarshal([]byte(rule.SourceScope), &scope); err != nil {
		t.Fatal(err)
	}
	if rule.UserID != f.userID || rule.SourceProvider != "tvdb" || rule.SourceID != "100" || rule.TargetProvider != "trakt" || rule.TargetID != "40" ||
		rule.SrcStart != sourceFirst || rule.SrcEnd != sourceLast || rule.TargetRange != targetRange || scope["source_season"] != float64(2) || scope["target_season"] != float64(targetSeason) {
		t.Fatalf("override escaped the accepted source/target scope: %+v scope=%+v", rule, scope)
	}
}

func TestTraktSuggestionReviewGroupingRespectsOptIn(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, true)
	ids := f.block(t)
	f.distractors(t)
	ownRows := 0
	for _, row := range f.rows {
		if row.review.UserID == f.userID {
			ownRows++
		}
	}
	for _, enabled := range []bool{true, false} {
		settings, err := f.db.GetSyncSettings(context.Background(), f.userID)
		if err != nil {
			t.Fatal(err)
		}
		settings.TraktEpisodeSuggestions = enabled
		if err := f.db.UpsertSyncSettings(context.Background(), settings); err != nil {
			t.Fatal(err)
		}
		response := f.request(http.MethodGet, "/api/v1/review", "")
		var reviews []model.ReviewItem
		if err := json.Unmarshal(response.Body.Bytes(), &reviews); err != nil || response.Code != http.StatusOK {
			t.Fatalf("review response: %d %s (%v)", response.Code, response.Body.String(), err)
		}
		for _, review := range reviews {
			if review.UserID != f.userID {
				t.Fatalf("review queue exposed another user's proposal: %+v", review)
			}
		}
		if enabled {
			if len(reviews) != ownRows-2 {
				t.Fatalf("grouping merged unrelated proposals: count=%d want=%d", len(reviews), ownRows-2)
			}
			found := 0
			for _, review := range reviews {
				if review.ID == ids[0] || review.ID == ids[1] || review.ID == ids[2] {
					found++
					if !review.EpisodeSuggestionsEnabled || review.SuggestionReviewCount != 3 {
						t.Fatalf("matching proposals were not grouped into one decision: %+v", review)
					}
				}
			}
			if found != 1 {
				t.Fatalf("matching block occurs %d times, want one", found)
			}
		} else {
			if len(reviews) != ownRows {
				t.Fatalf("disabled proposals should remain individual reviews: %+v", reviews)
			}
			for _, review := range reviews {
				if review.EpisodeSuggestionsEnabled || review.SuggestionReviewCount != 0 {
					t.Fatalf("disabled preference still exposes grouped suggestion: %+v", review)
				}
			}
		}
	}
	f.assertDecision(t, nil, "", "")
	f.assertOverride(t, 0, 0, 0, 0, "")
}

func TestTraktSuggestionApprovalResumesOnlyMatchingBlock(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, true)
	ids := f.block(t)
	f.distractors(t)
	response := f.request(http.MethodPost, "/api/v1/review/"+ids[1]+"/approve", `{"accept_suggestion":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("approval failed: %d %s", response.Code, response.Body.String())
	}
	f.assertDecision(t, ids, "approved", "pending")
	f.assertOverride(t, 1, 1, 3, 1, "13-15")
}

func TestTraktSuggestionApprovalDisabledDoesNotMutate(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, false)
	ids := f.block(t)
	response := f.request(http.MethodPost, "/api/v1/review/"+ids[0]+"/approve", `{"accept_suggestion":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("disabled preference must block acceptance: %d %s", response.Code, response.Body.String())
	}
	f.assertDecision(t, nil, "", "")
	f.assertOverride(t, 0, 0, 0, 0, "")
}

func TestTraktSuggestionApprovalUsesStoredProposal(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, true)
	ids := f.block(t)
	f.distractors(t)
	response := f.request(http.MethodPost, "/api/v1/review/"+ids[0]+"/approve",
		`{"accept_suggestion":true,"target_id":"999","source_range":"1-999","target_range":"1-999","target_season":9,"approve_siblings":true}`)
	switch response.Code {
	case http.StatusOK:
		f.assertDecision(t, ids, "approved", "pending")
		f.assertOverride(t, 1, 1, 3, 1, "13-15")
	case http.StatusBadRequest, http.StatusConflict:
		f.assertDecision(t, nil, "", "")
		f.assertOverride(t, 0, 0, 0, 0, "")
	default:
		t.Fatalf("invalid acceptance parameters returned %d %s", response.Code, response.Body.String())
	}
}

func TestTraktSuggestionApprovalDuplicateConflicts(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, true)
	ids := f.block(t)
	first := f.request(http.MethodPost, "/api/v1/review/"+ids[0]+"/approve", `{"accept_suggestion":true}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first approval: %d %s", first.Code, first.Body.String())
	}
	second := f.request(http.MethodPost, "/api/v1/review/"+ids[2]+"/approve", `{"accept_suggestion":true}`)
	if second.Code != http.StatusConflict {
		t.Fatalf("accepting an already approved block: %d %s", second.Code, second.Body.String())
	}
	f.assertDecision(t, ids, "approved", "pending")
	f.assertOverride(t, 1, 1, 3, 1, "13-15")
}

func TestTraktSuggestionRejectionRejectsMatchingBlock(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, true)
	ids := f.block(t)
	f.distractors(t)
	response := f.request(http.MethodPost, "/api/v1/review/"+ids[1]+"/reject", `{}`)
	if response.Code != http.StatusOK {
		t.Fatalf("rejection: %d %s", response.Code, response.Body.String())
	}
	f.assertDecision(t, ids, "rejected", "review_rejected")
	f.assertOverride(t, 0, 0, 0, 0, "")
}

func TestTraktSuggestionEditedApprovalUsesOneOverride(t *testing.T) {
	f := newTraktSuggestionTestFixture(t, true)
	ids := f.block(t)
	f.distractors(t)
	invalid := f.request(http.MethodPost, "/api/v1/review/"+ids[0]+"/approve",
		`{"accept_suggestion":false,"target_id":"40","source_range":"1-3","target_range":"21-24","target_season":3}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("unequal edited ranges accepted: %d %s", invalid.Code, invalid.Body.String())
	}
	f.assertDecision(t, nil, "", "")
	f.assertOverride(t, 0, 0, 0, 0, "")
	response := f.request(http.MethodPost, "/api/v1/review/"+ids[0]+"/approve",
		`{"accept_suggestion":false,"target_id":"40","source_range":"1-3","target_range":"21-23","target_season":3}`)
	if response.Code != http.StatusOK {
		t.Fatalf("edited approval: %d %s", response.Code, response.Body.String())
	}
	f.assertDecision(t, ids, "approved", "pending")
	f.assertOverride(t, 1, 1, 3, 3, "21-23")
}
