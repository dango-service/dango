package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/model"
)

func TestUserAndAdminHandlers(t *testing.T) {
	server, db, adminUser, adminSession := setupTestServer(t)
	defer db.Close()

	ctx := context.Background()

	// 1. GET /api/v1/users
	t.Run("GET /api/v1/users", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var users []map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &users)
		if len(users) < 1 {
			t.Fatalf("expected at least 1 user, got %d", len(users))
		}
	})

	// 2. Admin User Lifecycle: Create, Update, Toggle, Reset Password, Delete
	t.Run("Admin User Lifecycle", func(t *testing.T) {
		// Create new profile: POST /api/v1/admin/users
		createBody, _ := json.Marshal(map[string]any{
			"username":     "family_user",
			"display_name": "Family Member",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", bytes.NewReader(createBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on create user, got %d: %s", rr.Code, rr.Body.String())
		}

		// GET /api/v1/admin/users
		req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/users", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on admin users list, got %d", rr.Code)
		}
		var adminUsers []map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &adminUsers)
		if len(adminUsers) != 2 {
			t.Fatalf("expected 2 users in admin list, got %d", len(adminUsers))
		}

		// Update user: PUT /api/v1/admin/users/{username}
		updateBody, _ := json.Marshal(map[string]any{
			"display_name": "Family Member (Updated)",
		})
		req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/users/family_user", bytes.NewReader(updateBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on update user, got %d: %s", rr.Code, rr.Body.String())
		}
		updatedUser, err := db.GetUserByUsername(ctx, "family_user")
		if err != nil || updatedUser == nil || updatedUser.DisplayName != "Family Member (Updated)" {
			t.Errorf("expected updated display name, got %+v", updatedUser)
		}

		// Toggle status: POST /api/v1/admin/users/{username}/toggle-status
		toggleBody, _ := json.Marshal(map[string]any{"enabled": false})
		req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/family_user/toggle-status", bytes.NewReader(toggleBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on toggle status, got %d: %s", rr.Code, rr.Body.String())
		}
		disabledUser, _ := db.GetUserByUsername(ctx, "family_user")
		if disabledUser.Enabled {
			t.Errorf("expected user to be disabled")
		}

		// Self-toggle prevention
		req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/"+adminUser.Username+"/toggle-status", bytes.NewReader(toggleBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("expected 400 when admin disables self, got %d", rr.Code)
		}

		// Reset password: POST /api/v1/admin/users/{username}/reset-password
		req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/family_user/reset-password", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on reset password, got %d: %s", rr.Code, rr.Body.String())
		}
		var resetResponse map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &resetResponse); err != nil {
			t.Fatalf("could not decode reset response: %v", err)
		}
		temporaryPassword, _ := resetResponse["temporary_password"].(string)
		resetUser, _ := db.GetUserByUsername(ctx, "family_user")
		if temporaryPassword == "" || !auth.CheckPassword(resetUser.PasswordHash, temporaryPassword) {
			t.Errorf("expected reset response password to match the stored hash")
		}
		if !resetUser.MustChangePassword {
			t.Errorf("expected a reset account to require a password change")
		}

		// Delete user: DELETE /api/v1/admin/users/{username}
		req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/users/family_user", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on delete user, got %d: %s", rr.Code, rr.Body.String())
		}

		// Self-delete prevention
		req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/users/"+adminUser.Username, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("expected 400 when admin deletes self, got %d", rr.Code)
		}
	})

	// 3. User Self-Service Profile and Password Update
	t.Run("User Profile and Password Update", func(t *testing.T) {
		// Update profile
		profBody, _ := json.Marshal(map[string]any{
			"display_name": "Test SuperAdmin",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/profile", bytes.NewReader(profBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr := httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on update profile, got %d: %s", rr.Code, rr.Body.String())
		}

		// Set initial password for adminUser so we can verify full old->new password flow
		pwHash, _ := auth.HashPassword("initialPassword123!")
		_ = db.UpdateUserPassword(ctx, adminUser.Username, pwHash)

		// Password update: wrong old password
		pwBody, _ := json.Marshal(map[string]any{
			"old_password": "wrong-password",
			"new_password": "brandNewPassword123!",
		})
		req = httptest.NewRequest(http.MethodPost, "/api/v1/user/password", bytes.NewReader(pwBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for wrong old password, got %d", rr.Code)
		}

		// Password update: successful change
		pwBody, _ = json.Marshal(map[string]any{
			"old_password": "initialPassword123!",
			"new_password": "brandNewPassword123!",
		})
		req = httptest.NewRequest(http.MethodPost, "/api/v1/user/password", bytes.NewReader(pwBody))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		rr = httptest.NewRecorder()
		server.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on valid password change, got %d: %s", rr.Code, rr.Body.String())
		}

		// Verify new password works
		reloaded, _ := db.GetUserByUsername(ctx, adminUser.Username)
		if !auth.CheckPassword(reloaded.PasswordHash, "brandNewPassword123!") {
			t.Errorf("expected new password to match hash")
		}
	})
}

func TestTemporaryPasswordMustBeChangedBeforeAPIUse(t *testing.T) {
	server, db, _, adminSession := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	createBody, _ := json.Marshal(map[string]any{"username": "temp_member"})
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", bytes.NewReader(createBody))
	createReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
	createRes := httptest.NewRecorder()
	server.ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusOK {
		t.Fatalf("create account: expected 200, got %d: %s", createRes.Code, createRes.Body.String())
	}
	var createResponse struct {
		TemporaryPassword string `json:"temporary_password"`
	}
	if err := json.Unmarshal(createRes.Body.Bytes(), &createResponse); err != nil || createResponse.TemporaryPassword == "" {
		t.Fatalf("create response must contain a temporary password: err=%v", err)
	}

	createdUser, err := db.GetUserByUsername(ctx, "temp_member")
	if err != nil || createdUser == nil || !createdUser.MustChangePassword {
		t.Fatalf("new account must require password change: user=%+v err=%v", createdUser, err)
	}

	login := func(password string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"username": "temp_member", "password": password})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
		req.RemoteAddr = "192.0.2.45:4321"
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	if res := login("dango"); res.Code != http.StatusUnauthorized {
		t.Fatalf("shared default password must not authenticate, got %d", res.Code)
	}
	loginRes := login(createResponse.TemporaryPassword)
	if loginRes.Code != http.StatusOK {
		t.Fatalf("temporary password login: expected 200, got %d: %s", loginRes.Code, loginRes.Body.String())
	}
	var memberCookie *http.Cookie
	for _, cookie := range loginRes.Result().Cookies() {
		if cookie.Name == auth.SessionCookieName {
			memberCookie = cookie
			break
		}
	}
	if memberCookie == nil {
		t.Fatal("login did not return a session cookie")
	}

	secondToken := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(secondToken),
		UserID:    createdUser.ID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("create second session: %v", err)
	}

	blockedReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	blockedReq.AddCookie(memberCookie)
	blockedRes := httptest.NewRecorder()
	server.ServeHTTP(blockedRes, blockedReq)
	if blockedRes.Code != http.StatusForbidden {
		t.Fatalf("temporary-password session should be restricted, got %d", blockedRes.Code)
	}

	changeBody, _ := json.Marshal(map[string]string{
		"old_password": createResponse.TemporaryPassword,
		"new_password": "NewUniquePassword123!",
	})
	changeReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/password", bytes.NewReader(changeBody))
	changeReq.AddCookie(memberCookie)
	changeRes := httptest.NewRecorder()
	server.ServeHTTP(changeRes, changeReq)
	if changeRes.Code != http.StatusOK {
		t.Fatalf("change temporary password: expected 200, got %d: %s", changeRes.Code, changeRes.Body.String())
	}
	if staleSession, err := db.GetSession(ctx, auth.HashToken(secondToken)); err != nil || staleSession != nil {
		t.Fatalf("password change should revoke other sessions: session=%+v err=%v", staleSession, err)
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.AddCookie(memberCookie)
	meRes := httptest.NewRecorder()
	server.ServeHTTP(meRes, meReq)
	if meRes.Code != http.StatusOK {
		t.Fatalf("session should remain active after password change, got %d", meRes.Code)
	}
	updatedUser, err := db.GetUserByUsername(ctx, "temp_member")
	if err != nil || updatedUser == nil || updatedUser.MustChangePassword {
		t.Fatalf("password change should clear forced-change state: user=%+v err=%v", updatedUser, err)
	}
}

func TestMemberCannotReadGlobalAdminDataAndDisableRevokesSessions(t *testing.T) {
	server, db, _, adminSession := setupTestServer(t)
	defer db.Close()
	ctx := context.Background()

	passwordHash, err := auth.HashPassword("MemberPassword123!")
	if err != nil {
		t.Fatal(err)
	}
	member := &model.User{
		ID:           "member-isolation-test",
		Username:     "member_test",
		DisplayName:  "Test Member",
		PasswordHash: passwordHash,
		Role:         "member",
		Enabled:      true,
	}
	if err := db.CreateUser(ctx, member); err != nil {
		t.Fatal(err)
	}
	memberToken := auth.GenerateToken()
	if err := db.CreateSession(ctx, &model.UserSession{
		TokenHash: auth.HashToken(memberToken),
		UserID:    member.ID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/users"},
		{http.MethodGet, "/api/v1/logs"},
		{http.MethodGet, "/api/v1/integrations/profiles"},
		{http.MethodPost, "/api/v1/mappings/rebuild"},
	} {
		req := httptest.NewRequest(route.method, route.path, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: memberToken})
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		if res.Code != http.StatusForbidden {
			t.Errorf("member request to %s should return 403, got %d", route.path, res.Code)
		}
	}

	toggle := func(enabled bool) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]bool{"enabled": enabled})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/member_test/toggle-status", bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: adminSession})
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		return res
	}
	if res := toggle(false); res.Code != http.StatusOK {
		t.Fatalf("disable member: expected 200, got %d: %s", res.Code, res.Body.String())
	}
	if active, err := db.GetSession(ctx, auth.HashToken(memberToken)); err != nil || active != nil {
		t.Fatalf("disabling a user should revoke active sessions: session=%+v err=%v", active, err)
	}
	if res := toggle(true); res.Code != http.StatusOK {
		t.Fatalf("re-enable member: expected 200, got %d: %s", res.Code, res.Body.String())
	}
	if active, err := db.GetSession(ctx, auth.HashToken(memberToken)); err != nil || active != nil {
		t.Fatalf("re-enabling a user must not restore old sessions: session=%+v err=%v", active, err)
	}
}
