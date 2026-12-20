package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestUserPreferencesAreScopedPerUser(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "dango.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	userA := &model.User{ID: "u-alice", Username: "alice", Role: "admin", Enabled: true}
	userB := &model.User{ID: "u-bob", Username: "bob", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, userA); err != nil {
		t.Fatalf("create userA: %v", err)
	}
	if err := db.CreateUser(ctx, userB); err != nil {
		t.Fatalf("create userB: %v", err)
	}

	s := &Server{db: db, cfg: &config.Config{DevMode: false}}

	putPrefs := func(u *model.User, authKind string, payload map[string]string) int {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/user/preferences", bytes.NewReader(body))
		req = req.WithContext(withAuthKind(withUser(req.Context(), u), authKind))
		rec := httptest.NewRecorder()
		s.handleUserPreferences(rec, req)
		return rec.Code
	}

	getMePrefs := func(u *model.User) (string, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req = req.WithContext(withAuthKind(withUser(req.Context(), u), authKindSession))
		rec := httptest.NewRecorder()
		s.handleMe(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("handleMe returned %d", rec.Code)
		}
		var payload struct {
			Theme    string `json:"theme"`
			Language string `json:"language"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode handleMe: %v", err)
		}
		return payload.Theme, payload.Language
	}

	if code := putPrefs(userA, authKindSession, map[string]string{"theme": "dango-dark", "language": "es"}); code != http.StatusOK {
		t.Fatalf("alice PUT prefs failed: %d", code)
	}
	if code := putPrefs(userB, authKindSession, map[string]string{"theme": "dango-mitarashi", "language": "ca"}); code != http.StatusOK {
		t.Fatalf("bob PUT prefs failed: %d", code)
	}
	if theme, lang := getMePrefs(userA); theme != "dango-dark" || lang != "es" {
		t.Fatalf("expected alice (dango-dark, es), got (%q, %q)", theme, lang)
	}
	if theme, lang := getMePrefs(userB); theme != "dango-mitarashi" || lang != "ca" {
		t.Fatalf("expected bob (dango-mitarashi, ca), got (%q, %q)", theme, lang)
	}
	if code := putPrefs(userA, authKindSession, map[string]string{"theme": "not-a-theme"}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid theme, got %d", code)
	}
	if code := putPrefs(userA, authKindSession, map[string]string{"language": "xx"}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid language, got %d", code)
	}
	if code := putPrefs(userA, authKindAPIToken, map[string]string{"theme": "default"}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for API token in prod mode, got %d", code)
	}
}
