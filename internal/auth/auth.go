package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const SessionCookieName = "dango_session"

// MaxPasswordBytes defines the maximum input size supported by bcrypt without truncation.
const MaxPasswordBytes = 72

// HashPassword computes a secure bcrypt hash of the plain-text password.
func HashPassword(password string) (string, error) {
	if len(password) < 8 {
		return "", errors.New("dango: password must be at least 8 characters")
	}
	if len([]byte(password)) > MaxPasswordBytes {
		return "", errors.New("dango: password exceeds maximum length of 72 bytes")
	}

	bytes, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("dango: hash password: %w", err)
	}
	return string(bytes), nil
}

// CheckPassword verifies whether a plain-text password matches a bcrypt hash.
func CheckPassword(hashedPassword, password string) bool {
	if len([]byte(password)) > MaxPasswordBytes {
		return false
	}
	err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
	return err == nil
}

// GenerateToken generates a cryptographically secure 32-byte hex string (64 characters).
func GenerateToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable")
	}
	return hex.EncodeToString(b)
}

// HashToken computes a SHA-256 digest of the session token for secure storage at rest.
func HashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// SetSessionCookie writes a secure, HttpOnly session cookie to the response.
func SetSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiresAt time.Time) {
	isSecure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie deletes the active session cookie, matching Secure when served over HTTPS.
func ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	isSecure := r != nil && (r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https")
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
}
