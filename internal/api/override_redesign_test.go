package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	syncanilist "github.com/dango-service/dango/internal/sync/anilist"
	"github.com/dango-service/dango/internal/sync/resolution"
)

func TestMultiBlockMultiTrackerSkipAndAniBridgeImportExport(t *testing.T) {
	server, db, user, token := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	// 1. Multi-tracker creation via API (AniList + MAL with multiple blocks + skip)
	createPayload := map[string]any{
		"source_provider": "tvdb",
		"source_id":       "464419",
		"source_scope":    `{"source_season":0,"media_type":"anime"}`,
		"targets": []map[string]any{
			{
				"target_provider": "anilist",
				"target_id":       "199448",
				"blocks": []map[string]any{
					{"src_expr": "1-17", "action": "skip"},
					{"src_expr": "18-20", "action": "map", "target_expr": "1-3"},
					{"src_expr": "21", "action": "map", "target_id": "206875", "target_expr": "1"},
				},
			},
			{
				"target_provider": "mal",
				"target_id":       "62276",
				"blocks": []map[string]any{
					{"src_expr": "1-17", "action": "skip"},
					{"src_expr": "18-20", "action": "map", "target_expr": "1-3"},
					{"src_expr": "21", "action": "map", "target_id": "62286", "target_expr": "1"},
				},
			},
		},
	}
	res := overrideTestRequest(t, server, http.MethodPost, token, createPayload)
	if res.Code != http.StatusOK {
		t.Fatalf("multi-tracker create returned %d: %s", res.Code, res.Body.String())
	}

	// Verify S00E05 skips, S00E19 -> 2 on 199448, S00E21 -> 1 on 206875
	rSkip, err := db.ResolveOverrideForItem(ctx, user.ID, "tvdb:464419", "Lord of Mysteries", "anilist", "anime", 0, 5)
	if err != nil || !rSkip.Matched || rSkip.Action != "skip" {
		t.Fatalf("S00E05 skip failed: %+v (%v)", rSkip, err)
	}
	rSpec, err := db.ResolveOverrideForItem(ctx, user.ID, "tvdb:464419", "Lord of Mysteries", "anilist", "anime", 0, 19)
	if err != nil || !rSpec.Matched || rSpec.TargetID != "199448" || rSpec.MappedEpisode != 2 {
		t.Fatalf("S00E19 resolution failed: %+v (%v)", rSpec, err)
	}
	rChibi, err := db.ResolveOverrideForItem(ctx, user.ID, "tvdb:464419", "Lord of Mysteries", "mal", "anime", 0, 21)
	if err != nil || !rChibi.Matched || rChibi.TargetID != "62286" || rChibi.MappedEpisode != 1 {
		t.Fatalf("S00E21 chibi resolution failed: %+v (%v)", rChibi, err)
	}

	// 2. AniBridge v3 JSON import preview & commit (with replace)
	anibridgeDoc := map[string]any{
		"tvdb_show:79525:s0": map[string]any{
			"anilist:17277": map[string]any{
				"25-28": "1-4",
				"29":    "10",
			},
			"anilist:99999": map[string]any{
				"36": "1",
			},
			"mal:17277": map[string]any{
				"22-26": "1|5",
			},
			"skip": "1-4",
		},
	}
	importPreviewReq := httptest.NewRequest(http.MethodPost, "/api/v1/overrides/import", bytes.NewReader(mustJSON(t, map[string]any{
		"data": anibridgeDoc, "preview": true, "replace": true,
	})))
	importPreviewReq.Header.Set("Content-Type", "application/json")
	importPreviewReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	previewRec := httptest.NewRecorder()
	server.ServeHTTP(previewRec, importPreviewReq)
	if previewRec.Code != http.StatusOK {
		t.Fatalf("preview returned %d: %s", previewRec.Code, previewRec.Body.String())
	}
	// Rules in DB should still be untouched after preview.
	beforeCommit, _ := db.GetOverrides(ctx, user.ID)
	if len(beforeCommit) != 2 {
		t.Fatalf("preview modified DB, got %d rules", len(beforeCommit))
	}

	importReq := httptest.NewRequest(http.MethodPost, "/api/v1/overrides/import", bytes.NewReader(mustJSON(t, map[string]any{
		"data": anibridgeDoc, "preview": false, "replace": true,
	})))
	importReq.Header.Set("Content-Type", "application/json")
	importReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	importRec := httptest.NewRecorder()
	server.ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusOK {
		t.Fatalf("import returned %d: %s", importRec.Code, importRec.Body.String())
	}

	// Skip rule matches wildcard "*" for any tracker!
	rWildcard, err := db.ResolveOverrideForItem(ctx, user.ID, "tvdb:79525", "", "simkl", "anime", 0, 3)
	if err != nil || !rWildcard.Matched || rWildcard.Action != "skip" {
		t.Fatalf("wildcard skip from AniBridge import failed: %+v (%v)", rWildcard, err)
	}
	// Merged multi-target AniList blocks (17277 & 99999)
	rOVA, err := db.ResolveOverrideForItem(ctx, user.ID, "tvdb:79525", "", "anilist", "anime", 0, 36)
	if err != nil || !rOVA.Matched || rOVA.TargetID != "99999" || rOVA.MappedEpisode != 1 {
		t.Fatalf("multi-target AniList block 36 failed: %+v (%v)", rOVA, err)
	}
	// Ratio 1|5 on MAL
	rRatio, err := db.ResolveOverrideForItem(ctx, user.ID, "tvdb:79525", "", "mal", "anime", 0, 26)
	if err != nil || !rRatio.Matched || rRatio.MappedEpisode != 1 {
		t.Fatalf("MAL ratio 22-26 -> 1|5 failed on ep 26: %+v (%v)", rRatio, err)
	}

	// Export returns AniBridge v3 structure
	exportReq := httptest.NewRequest(http.MethodGet, "/api/v1/overrides/export", nil)
	exportReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	exportRec := httptest.NewRecorder()
	server.ServeHTTP(exportRec, exportReq)
	if exportRec.Code != http.StatusOK {
		t.Fatalf("export returned %d: %s", exportRec.Code, exportRec.Body.String())
	}
	var exported struct {
		AniBridge map[string]map[string]any `json:"anibridge"`
	}
	if err := json.Unmarshal(exportRec.Body.Bytes(), &exported); err != nil || exported.AniBridge["tvdb_show:79525:s0"] == nil {
		t.Fatalf("unexpected export body: %s (%v)", exportRec.Body.String(), err)
	}

	// 3. API tokens MUST be rejected with 403 Forbidden on override mutations & cache endpoints when devMode=false
	_, rawAPITok, err := createTestToken(db, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/v1/overrides/import", `{"data":{"tvdb:1":{"anilist:2":{"1":"1"}}}}`},
		{http.MethodGet, "/api/v1/overrides/cache", ""},
		{http.MethodDelete, "/api/v1/overrides/cache", `{"all":true}`},
	} {
		req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(ep.body))
		req.Header.Set("Authorization", "Bearer "+rawAPITok)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with API token returned %d (expected 403): %s", ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}
}

func TestOverridePriorityAndAutomaticCacheSeparation(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateUser(ctx, &model.User{ID: "u1", Username: "u1", PasswordHash: "x", Role: "member", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	encKey := []byte("01234567890123456789012345678901")
	tok, _ := crypto.Encrypt("tok", encKey)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "a1", UserID: "u1", Tracker: "anilist", AccessToken: tok, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}

	// Prepare Community Mapping: tvdb:500 s1 1-12 -> anilist:2000 (1-12)
	dir := t.TempDir()
	mappingsDir := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappingsDir, "anime_mapping.json"), []byte(`{
		"tvdb_show:500:s1": {"anilist:2000": {"1-12": "1-12"}}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := mappings.NewService(dir, nil)
	if err := svc.LoadFromDisk(); err != nil {
		t.Fatal(err)
	}

	// Poison Automatic Cache with anilist:1000 for tvdb:500 s1 ep 2 (Priority 3).
	if err := resolution.SaveIdentityOverride(ctx, db, &model.OutboxItem{
		UserID: "u1", MediaItemID: "tvdb:500", MediaType: "anime", SeasonNumber: 1, EpisodeNumber: 2,
	}, "anilist", "1000"); err != nil {
		t.Fatal(err)
	}
	// Automatic cache must NOT appear in personal overrides.
	if personal, _ := db.GetOverrides(ctx, "u1"); len(personal) != 0 {
		t.Fatalf("automatic cache leaked into GetOverrides: %+v", personal)
	}

	var calls []int
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id, ok := body.Variables["id"].(float64); ok {
			calls = append(calls, int(id))
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{
				"id": int(id), "episodes": 12, "status": "FINISHED", "type": "ANIME", "format": "TV",
				"title": map[string]any{"romaji": "Test"},
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"Viewer":    map[string]any{"id": 1},
			"MediaList": nil,
		}})
	}))
	defer remote.Close()

	d := syncanilist.NewDispatcher(db, encKey, nil)
	d.SetMappingsService(svc)
	_ = remote

	// Verify Community Mapping resolves 2000 over Automatic Cache (1000):
	if targetID, applied, err := resolution.TryApplyAnimeEpisodeMapping(svc, &model.OutboxItem{
		UserID: "u1", MediaItemID: "tvdb:500", MediaType: "anime", SeasonNumber: 1, EpisodeNumber: 2,
	}, "anilist"); err != nil || !applied || targetID != "2000" {
		t.Fatalf("expected community mapping 2000, got (%q, %v, %v)", targetID, applied, err)
	}

	// Priority 1: Personal Skip Override beats BOTH Community Mapping (2000) and Automatic Cache (1000)!
	if err := db.CreateOverride(ctx, &model.OverrideRule{
		UserID: "u1", SourceProvider: "tvdb", SourceID: "500",
		SourceScope: `{"source_season":1,"media_type":"anime"}`, TargetProvider: "anilist",
		Action: "skip", SrcStart: 2, SrcEnd: 2, TargetRange: "skip",
	}); err != nil {
		t.Fatal(err)
	}
	err = d.Dispatch(ctx, &model.OutboxItem{
		ID: "ev-skip", UserID: "u1", Tracker: "anilist", MediaType: "anime",
		MediaItemID: "tvdb:500", SeriesTitle: "Test", SeasonNumber: 1, EpisodeNumber: 2,
	})
	if !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected ErrSuperseded for personal skip override, got %v (calls=%v)", err, calls)
	}
	if len(calls) != 0 {
		t.Fatalf("skip rule should make zero tracker calls, got %v", calls)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func createTestToken(db *database.DB, userID string) (*model.UserToken, string, error) {
	raw := "dango_tok_" + auth.GenerateToken()[:32]
	tok := &model.UserToken{TokenHash: auth.HashToken(raw), UserID: userID, Name: "test", TokenPrefix: raw[:16]}
	return tok, raw, db.CreateUserToken(context.Background(), tok)
}
