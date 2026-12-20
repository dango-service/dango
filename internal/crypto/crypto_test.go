package crypto_test

import (
	"encoding/hex"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
)

func TestAES256GCM_EncryptDecrypt(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}

	plaintext := "secret-plex-token-XYZ-123456789"
	ciphertext, err := crypto.Encrypt(plaintext, key)
	if err != nil {
		t.Fatalf("failed to encrypt: %v", err)
	}

	if ciphertext == plaintext {
		t.Errorf("ciphertext should not match plaintext")
	}

	decrypted, err := crypto.Decrypt(ciphertext, key)
	if err != nil {
		t.Fatalf("failed to decrypt: %v", err)
	}

	if decrypted != plaintext {
		t.Errorf("expected %q, got %q", plaintext, decrypted)
	}
}

func TestAES256GCM_TamperDetection(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	plaintext := "sensitive data"
	ciphertext, err := crypto.Encrypt(plaintext, key)
	if err != nil {
		t.Fatalf("failed to encrypt: %v", err)
	}

	raw, err := hex.DecodeString(ciphertext)
	if err != nil {
		t.Fatalf("failed to decode ciphertext hex: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("empty raw ciphertext")
	}

	// Tamper with the authentication tag by flipping a bit
	raw[len(raw)-1] ^= 0x01
	tampered := hex.EncodeToString(raw)

	_, err = crypto.Decrypt(tampered, key)
	if err == nil {
		t.Errorf("expected decryption to fail on tampered ciphertext")
	}
}

func TestAES256GCM_InvalidKeyLength(t *testing.T) {
	shortKey := []byte("too-short")
	_, err := crypto.Encrypt("data", shortKey)
	if err == nil {
		t.Errorf("expected error for invalid key length")
	}
}
