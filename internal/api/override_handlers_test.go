package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func overrideTestRequest(t *testing.T, server *Server, method, token string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api/v1/overrides", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	}
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	return res
}

func findStoredOverride(t *testing.T, db *database.DB, id string) *model.OverrideRule {
	t.Helper()
	rules, err := db.GetOverrides(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		if rule.ID == id {
			return &rule
		}
	}
	return nil
}

func overrideEditPayload(id string) map[string]any {
	return map[string]any{
		"id": id, "source_provider": "title", "source_id": "Example: Part Two",
		"source_scope":    `{"source_season":2,"target_season":1,"media_type":"anime","identity_only":false,"custom":"retained"}`,
		"target_provider": "anilist", "target_id": "131681",
		"src_range": "13-24", "target_range": "1-12",
	}
}

func TestOverrideUpdatePreservesRuleIdentityAndAppliesEditedMapping(t *testing.T) {
	server, db, user, token := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	createdAt := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	rule := &model.OverrideRule{
		ID: "edit-rule", UserID: user.ID, SourceProvider: "title", SourceID: "Example: Part Two",
		SourceScope: `{"source_season":2}`, TargetProvider: "mal", TargetID: "100",
		SrcStart: 1, SrcEnd: 12, TargetRange: "13-24", CreatedAt: createdAt,
	}
	if err := db.CreateOverride(ctx, rule); err != nil {
		t.Fatal(err)
	}
	sibling := *rule
	sibling.ID, sibling.SrcStart, sibling.SrcEnd = "other-range", 25, 36
	if err := db.CreateOverride(ctx, &sibling); err != nil {
		t.Fatal(err)
	}
	beforeSibling := findStoredOverride(t, db, sibling.ID)
	res := overrideTestRequest(t, server, http.MethodPut, token, overrideEditPayload(rule.ID))
	if res.Code != http.StatusOK {
		t.Fatalf("update returned %d: %s", res.Code, res.Body.String())
	}
	var response struct {
		Override model.OverrideRule `json:"override"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	saved := findStoredOverride(t, db, rule.ID)
	if saved == nil || saved.ID != rule.ID || saved.UserID != user.ID || !saved.CreatedAt.Equal(createdAt) {
		t.Fatalf("update replaced the rule identity, owner or creation time: %+v", saved)
	}
	if response.Override.ID != saved.ID || response.Override.UserID != saved.UserID || !response.Override.CreatedAt.Equal(createdAt) {
		t.Fatalf("response lost preserved fields: %+v", response.Override)
	}
	if saved.SourceID != "Example: Part Two" || saved.SourceScope != overrideEditPayload(rule.ID)["source_scope"] || saved.TargetProvider != "anilist" || saved.TargetID != "131681" {
		t.Fatalf("edited reference or complete scope was not saved: %+v", saved)
	}
	if !reflect.DeepEqual(beforeSibling, findStoredOverride(t, db, sibling.ID)) {
		t.Fatal("editing one rule changed its adjacent range")
	}
	rules, err := db.GetOverrides(ctx, user.ID)
	if err != nil || len(rules) != 2 {
		t.Fatalf("update created or deleted rules: %+v (%v)", rules, err)
	}
	resolved, err := db.FindOverrideForItem(ctx, user.ID, "unmatched:source", "Example: Part Two", "anilist", "anime", 2, 14)
	if err != nil || resolved == nil || resolved.ID != rule.ID {
		t.Fatalf("edited source no longer resolves: %+v (%v)", resolved, err)
	}
	item := &model.OutboxItem{SeasonNumber: 2, EpisodeNumber: 14}
	database.ApplyOverride(item, resolved)
	if item.SeasonNumber != 1 || item.EpisodeNumber != 2 {
		t.Fatalf("edited rule should map S02E14 to S01E02, got S%02dE%02d", item.SeasonNumber, item.EpisodeNumber)
	}
	wrongSeason, err := db.FindOverrideForItem(ctx, user.ID, "unmatched:source", "Example: Part Two", "anilist", "anime", 3, 14)
	if err != nil || wrongSeason != nil {
		t.Fatalf("edited rule escaped its source-season scope: %+v (%v)", wrongSeason, err)
	}
}

func TestOverrideWritesRejectInvalidInputWithoutChangingSavedRule(t *testing.T) {
	server, db, user, token := setupTestServer(t)
	defer db.Close()
	rule := &model.OverrideRule{ID: "unchanged-rule", UserID: user.ID, SourceProvider: "title", SourceID: "Original", TargetProvider: "anilist", TargetID: "1", SrcStart: 1, SrcEnd: 12, TargetRange: "1-12"}
	if err := db.CreateOverride(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	before := findStoredOverride(t, db, rule.ID)
	cases := []struct {
		name, field string
		value       any
	}{
		{"descending source", "src_range", "24-13"},
		{"zero source", "src_range", "0-12"},
		{"junk source", "src_range", "13oops-24"},
		{"signed source", "src_range", "+13-24"},
		{"overflow source", "src_range", "1-2147483648"},
		{"invalid target", "target_range", "nope"},
		{"descending target", "target_range", "12-1"},
		{"mapped overflow", "target_range", "2147483647-"},
		{"unequal intervals", "target_range", "1-11"},
		{"unsupported target", "target_provider", "unknown"},
		{"unsupported source", "source_provider", "unknown"},
		{"missing source", "source_id", "  "},
		{"invalid scope", "source_scope", "not-json"},
		{"array scope", "source_scope", "[]"},
		{"invalid season", "source_scope", `{"source_season":"2"}`},
		{"negative season", "source_scope", `{"target_season":-1}`},
		{"invalid media type", "source_scope", `{"media_type":2}`},
		{"invalid mode", "source_scope", `{"identity_only":"false"}`},
		{"wrong number type", "src_start", "13"},
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, tc := range cases {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				payload := overrideEditPayload(rule.ID)
				payload[tc.field] = tc.value
				res := overrideTestRequest(t, server, method, token, payload)
				if res.Code != http.StatusBadRequest {
					t.Fatalf("expected 400, got %d: %s", res.Code, res.Body.String())
				}
				if !reflect.DeepEqual(before, findStoredOverride(t, db, rule.ID)) {
					t.Fatal("invalid request changed the saved rule")
				}
			})
		}
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		payload := overrideEditPayload("")
		if res := overrideTestRequest(t, server, method, token, payload); res.Code != http.StatusBadRequest {
			t.Fatalf("%s without ID returned %d", method, res.Code)
		}
		payload["id"] = "missing-rule"
		if res := overrideTestRequest(t, server, method, token, payload); res.Code != http.StatusNotFound {
			t.Fatalf("%s missing ID returned %d", method, res.Code)
		}
	}
	rules, err := db.GetOverrides(context.Background(), user.ID)
	if err != nil || len(rules) != 1 {
		t.Fatalf("invalid writes created or removed rules: %+v (%v)", rules, err)
	}
}

func TestOverrideUpdateAndDeleteRespectOwnersIncludingAdmin(t *testing.T) {
	server, db, admin, adminToken := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()
	member := &model.User{ID: "override-member", Username: "override_member", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, member); err != nil {
		t.Fatal(err)
	}
	memberToken := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{TokenHash: auth.HashToken(memberToken), UserID: member.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct{ id, owner string }{{"admin-rule", admin.ID}, {"member-rule", member.ID}, {"member-sibling", member.ID}} {
		rule := &model.OverrideRule{ID: fixture.id, UserID: fixture.owner, SourceProvider: "title", SourceID: "Shared title", TargetProvider: "anilist", TargetID: "1", SrcStart: 1, SrcEnd: 12, TargetRange: "1-12"}
		if err := db.CreateOverride(ctx, rule); err != nil {
			t.Fatal(err)
		}
	}
	adminBefore := findStoredOverride(t, db, "admin-rule")
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		res := overrideTestRequest(t, server, method, memberToken, overrideEditPayload("admin-rule"))
		if res.Code != http.StatusNotFound {
			t.Fatalf("member %s on someone else's rule returned %d: %s", method, res.Code, res.Body.String())
		}
		if !reflect.DeepEqual(adminBefore, findStoredOverride(t, db, "admin-rule")) {
			t.Fatal("another user's rule changed")
		}
	}
	memberBefore := findStoredOverride(t, db, "member-rule")
	payload := overrideEditPayload("member-rule")
	payload["user_id"] = admin.ID
	res := overrideTestRequest(t, server, http.MethodPut, adminToken, payload)
	if res.Code != http.StatusNotFound {
		t.Fatalf("admin edited another profile's rule: %d %s", res.Code, res.Body.String())
	}
	memberAfter := findStoredOverride(t, db, "member-rule")
	if memberAfter == nil || memberAfter.UserID != member.ID || !memberAfter.CreatedAt.Equal(memberBefore.CreatedAt) {
		t.Fatalf("admin editing reassigned owner or replaced rule: %+v", memberAfter)
	}
	// An owner can edit their rule as well; a forged owner field never moves it.
	res = overrideTestRequest(t, server, http.MethodPut, memberToken, payload)
	if res.Code != http.StatusOK || findStoredOverride(t, db, "member-rule").UserID != member.ID {
		t.Fatalf("owner could not edit their rule safely: %d %s", res.Code, res.Body.String())
	}
	res = overrideTestRequest(t, server, http.MethodDelete, memberToken, map[string]any{"id": "member-rule"})
	if res.Code != http.StatusOK || findStoredOverride(t, db, "member-rule") != nil {
		t.Fatalf("owner deletion failed: %d %s", res.Code, res.Body.String())
	}
	if findStoredOverride(t, db, "member-sibling") == nil {
		t.Fatal("deleting a rule also deleted a matching sibling")
	}
	res = overrideTestRequest(t, server, http.MethodDelete, adminToken, map[string]any{"id": "member-sibling"})
	if res.Code != http.StatusNotFound || findStoredOverride(t, db, "member-sibling") == nil {
		t.Fatalf("admin deleted another profile's rule: %d %s", res.Code, res.Body.String())
	}
}

func TestOverrideUpdatePreservesCatalogMatchAndLegacyScope(t *testing.T) {
	server, db, user, token := setupTestServer(t)
	defer db.Close()
	for _, scope := range []string{`{"source_season":2,"identity_only":true,"opaque":{"preserve":true}}`, "s4"} {
		rule := &model.OverrideRule{UserID: user.ID, SourceProvider: "tvdb_show", SourceID: "267440", SourceScope: scope, TargetProvider: "anilist", TargetID: "1", SrcStart: 1, SrcEnd: 12, TargetRange: "1-12"}
		if err := db.CreateOverride(context.Background(), rule); err != nil {
			t.Fatal(err)
		}
		payload := overrideEditPayload(rule.ID)
		payload["source_scope"] = scope
		res := overrideTestRequest(t, server, http.MethodPut, token, payload)
		if res.Code != http.StatusOK {
			t.Fatalf("cannot edit existing scope %q: %d %s", scope, res.Code, res.Body.String())
		}
		saved := findStoredOverride(t, db, rule.ID)
		if saved == nil || saved.SourceScope != scope {
			t.Fatalf("existing scope was lost: %+v", saved)
		}
		if database.IsIdentityOnlyOverride(saved) {
			item := &model.OutboxItem{SeasonNumber: 2, EpisodeNumber: 14}
			database.ApplyOverride(item, saved)
			if item.SeasonNumber != 2 || item.EpisodeNumber != 14 {
				t.Fatalf("catalog-only edit unexpectedly remapped episodes: %+v", item)
			}
		}
	}
}
