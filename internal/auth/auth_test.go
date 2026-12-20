package auth_test

import (
	"crypto/tls"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/auth"
)

func TestHashAndCheckPassword(t *testing.T) {
	password := "SecretP@ssw0rd123"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("unexpected error hashing password: %v", err)
	}

	if !auth.CheckPassword(hash, password) {
		t.Errorf("expected password to match hash")
	}

	if auth.CheckPassword(hash, "wrong-password") {
		t.Errorf("expected wrong password to fail check")
	}

	// Test boundary: password too short (<8)
	if _, err := auth.HashPassword("short"); err == nil {
		t.Errorf("expected error for password < 8 chars")
	}

	// Test boundary: password > 72 bytes
	longPassword := make([]byte, 73)
	for i := range longPassword {
		longPassword[i] = 'a'
	}
	if _, err := auth.HashPassword(string(longPassword)); err == nil {
		t.Errorf("expected error for password > 72 bytes")
	}
}

func TestGenerateAndHashToken(t *testing.T) {
	t1 := auth.GenerateToken()
	t2 := auth.GenerateToken()

	if len(t1) != 64 {
		t.Errorf("expected 64 hex chars (32 bytes), got %d", len(t1))
	}
	if t1 == t2 {
		t.Errorf("expected unique tokens, got duplicate: %s", t1)
	}

	h1 := auth.HashToken(t1)
	h2 := auth.HashToken(t1)
	if h1 != h2 {
		t.Errorf("expected deterministic SHA-256 token hash")
	}
	if len(h1) != 64 {
		t.Errorf("expected 64-char hex SHA-256 hash")
	}
}

func TestSessionCookies(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://localhost:8787/", nil)
	token := "test-session-token-12345"
	exp := time.Now().UTC().Add(24 * time.Hour)

	// In plain HTTP, Secure flag should be false
	auth.SetSessionCookie(rec, req, token, exp)

	res := rec.Result()
	cookies := res.Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie in response")
	}

	c := cookies[0]
	if c.Name != auth.SessionCookieName || c.Value != token {
		t.Errorf("unexpected cookie: %+v", c)
	}
	if !c.HttpOnly {
		t.Errorf("expected HttpOnly cookie")
	}
	if c.Secure {
		t.Errorf("expected Secure=false on plain HTTP")
	}

	// In HTTPS (TLS), Secure flag must be true
	recHTTPS := httptest.NewRecorder()
	reqHTTPS := httptest.NewRequest("GET", "https://dango.example.com/", nil)
	reqHTTPS.TLS = &tls.ConnectionState{}
	auth.SetSessionCookie(recHTTPS, reqHTTPS, token, exp)
	if !recHTTPS.Result().Cookies()[0].Secure {
		t.Errorf("expected Secure=true on HTTPS request")
	}

	// Test clear cookie
	recClear := httptest.NewRecorder()
	auth.ClearSessionCookie(recClear, reqHTTPS)
	clearCookies := recClear.Result().Cookies()
	if len(clearCookies) == 0 || clearCookies[0].MaxAge != -1 || !clearCookies[0].Secure {
		t.Errorf("expected HTTPS cookie to be cleared with MaxAge -1 and Secure=true")
	}
}
