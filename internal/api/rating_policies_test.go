package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestOnlyExplicitSourceRatingAdvancesManualIntent(t *testing.T) {
	s, db, user, _ := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	plexWatchlistFixture(t, s, user)
	entry := serverRatedAnime(t, s, user.ID, "COMPLETED")
	conn := &model.MediaConnection{ID: "source-rating", UserID: user.ID, ServerType: "plex"}
	for _, explicit := range []bool{false, true, false, true} {
		current, err := db.GetLibraryEntryByID(ctx, user.ID, entry.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.syncServerRating(ctx, conn, "native-item", current, 7, explicit, &model.SyncRules{UserRating: true}, []string{"anilist", "myanimelist", "simkl"}); err != nil {
			t.Fatal(err)
		}
	}
	var edits int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM rating_explicit_edits WHERE user_id=? AND library_id=?`, user.ID, entry.ID).Scan(&edits); err != nil {
		t.Fatal(err)
	}
	if edits != 2 {
		t.Fatalf("polls and explicit same-value ratings were confused: edits=%d want 2", edits)
	}
}

func TestRatingPoliciesOwnerScopedAndConditionalChoices(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	request := func(method, path string, value any) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(value)
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, authenticatedRequest(method, path, session, strings.NewReader(string(body))))
		return rr
	}
	parent := "100"
	parts := []*model.LibraryEntry{}
	for i := 0; i < 2; i++ {
		mal := 101 + i
		score := float64(9 - i)
		entry := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: fmt.Sprintf("Season %d", i+1), TVDBID: &parent, MALID: &mal, Score: &score}
		if err := db.UpsertLibraryEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, entry)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "simkl-policies", UserID: user.ID, Tracker: "simkl", AccessToken: "token", ClientID: "client", IsEnabled: true, SyncAnime: true}); err != nil {
		t.Fatal(err)
	}
	group := model.RatingGroup{Tracker: "simkl", MediaType: "anime", TargetID: "simkl:40", Title: "Whole anime", Members: []model.RatingGroupMember{{LibraryID: parts[0].ID, Weight: 1}, {LibraryID: parts[1].ID, Weight: 1}}}
	rr := request(http.MethodPost, "/api/v1/rating-groups", group)
	if rr.Code != 200 {
		t.Fatalf("group HTTP=%d %s", rr.Code, rr.Body.String())
	}
	var saved struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	rr = request(http.MethodPut, "/api/v1/library/"+parts[0].ID, map[string]any{"score": 7.5})
	if rr.Code != 200 {
		t.Fatalf("rating HTTP=%d %s", rr.Code, rr.Body.String())
	}
	var result struct {
		Conflicts []model.RatingConflict `json:"rating_conflicts"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Conflicts) != 1 || result.Conflicts[0].GroupID != saved.ID {
		t.Fatalf("shared-entry dialog missing: %s", rr.Body.String())
	}
	var pending, review int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE status='pending'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE status='review'`).Scan(&review); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || review != 1 {
		t.Fatalf("unconfirmed shared rating could dispatch: pending=%d review=%d", pending, review)
	}
	rr = request(http.MethodPost, "/api/v1/rating-conflicts/"+result.Conflicts[0].EventID, map[string]any{"score": 6, "accept": true, "remember": true})
	if rr.Code != 200 {
		t.Fatalf("choice HTTP=%d %s", rr.Code, rr.Body.String())
	}
	g, err := db.RatingGroup(ctx, user.ID, saved.ID)
	if err != nil || g.Policy.ValueSource != "joint" || g.ManualScore == nil || *g.ManualScore != 6 {
		t.Fatalf("remembered choice=%+v %v", g, err)
	}
	first, err := db.GetLibraryEntryByID(ctx, user.ID, parts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.GetLibraryEntryByID(ctx, user.ID, parts[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Score == nil || *first.Score != 7.5 || second.Score == nil || *second.Score != 8 {
		t.Fatalf("per-tracker choice replaced independent notes: %+v %+v", first, second)
	}
	other := &model.User{ID: "other-policy-owner", Username: "other_policy_owner", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	foreign := &model.LibraryEntry{UserID: other.ID, MediaType: "anime", Title: "Private library entry"}
	if err := db.UpsertLibraryEntry(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	group.Members = []model.RatingGroupMember{{LibraryID: foreign.ID, Weight: 1}}
	rr = request(http.MethodPost, "/api/v1/rating-groups", group)
	if rr.Code < 400 {
		t.Fatalf("foreign library accepted: %d %s", rr.Code, rr.Body.String())
	}
	rr = request(http.MethodGet, "/api/v1/rating-policies?user="+other.ID, nil)
	if rr.Code != 200 || strings.Contains(rr.Body.String(), foreign.ID) {
		t.Fatalf("settings escaped owner: %d %s", rr.Code, rr.Body.String())
	}
}

func TestLocalUncataloguedPartCanRateOnlyExplicitNativeDestinations(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/rating-parts", session, strings.NewReader(`{"title":"Nine unlisted specials","media_type":"anime","score":8}`)))
	if rr.Code != 201 {
		t.Fatalf("local part HTTP=%d %s", rr.Code, rr.Body.String())
	}
	var response struct {
		Item model.LibraryEntry `json:"item"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	part := response.Item
	if part.MALID != nil || part.AniListID != nil {
		t.Fatalf("invented identity: %+v", part)
	}
	for _, tracker := range []string{"simkl", "myanimelist"} {
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: tracker + "-local-part", UserID: user.ID, Tracker: tracker, AccessToken: "token", ClientID: "client", IsEnabled: true, SyncAnime: true}); err != nil {
			t.Fatal(err)
		}
	}
	group := model.RatingGroup{Tracker: "simkl", MediaType: "anime", TargetID: "simkl:40", Title: "Whole anime", Members: []model.RatingGroupMember{{LibraryID: part.ID, Weight: 9}}, Override: model.RatingPolicy{ValueSource: "joint"}, ManualScore: part.Score}
	body, _ := json.Marshal(group)
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/rating-groups", session, strings.NewReader(string(body))))
	if rr.Code != 200 {
		t.Fatalf("group HTTP=%d %s", rr.Code, rr.Body.String())
	}
	var groupResponse struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &groupResponse); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodPost, "/api/v1/rating-groups/"+groupResponse.ID+"/sync", session, nil))
	if rr.Code != 200 {
		t.Fatalf("sync HTTP=%d %s", rr.Code, rr.Body.String())
	}
	var tracker, target string
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT tracker,target_media_id FROM sync_outbox WHERE status='pending'`).Scan(&tracker, &target); err != nil {
		t.Fatal(err)
	}
	if tracker != "simkl" || target != "simkl:40" {
		t.Fatalf("wrong destination %s %s", tracker, target)
	}
	var mal int
	if err := db.SQLDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_outbox WHERE tracker IN ('mal','myanimelist')`).Scan(&mal); err != nil || mal != 0 {
		t.Fatalf("unmapped MAL received a task: %d %v", mal, err)
	}
	malID := 77
	catalogued := &model.LibraryEntry{UserID: user.ID, MediaType: "anime", Title: part.Title, MALID: &malID}
	if err := db.UpsertLibraryEntry(ctx, catalogued); err != nil {
		t.Fatal(err)
	}
	if catalogued.ID == part.ID {
		t.Fatal("catalog refresh consumed the independent local part")
	}
}

func TestRatingPolicyLibraryDiscoveryPaginatesBeyondOneHundred(t *testing.T) {
	s, db, user, session := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	for i := 0; i < 105; i++ {
		if _, err := db.SQLDB().ExecContext(ctx, `INSERT INTO library_entries(id,user_id,media_type,title) VALUES(?,?,'anime',?)`, fmt.Sprintf("entry-%03d", i), user.ID, fmt.Sprintf("Part %03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, authenticatedRequest(http.MethodGet, "/api/v1/rating-policies", session, nil))
	var response struct {
		Entries []model.LibraryEntry `json:"entries"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if rr.Code != 200 || len(response.Entries) != 105 {
		t.Fatalf("discovery skipped entries: HTTP=%d count=%d %s", rr.Code, len(response.Entries), rr.Body.String())
	}
}
