package crypto

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
)

func TestSecretboxRoundTripAndKeys(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	boxHex, err := NewFromEnv(hex.EncodeToString(key))
	if err != nil {
		t.Fatalf("NewFromEnv(hex): %v", err)
	}
	boxB64, err := NewFromEnv(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatalf("NewFromEnv(b64): %v", err)
	}

	ct1, err := boxHex.Encrypt("sk-test-secret-123")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	ct2, err := boxHex.Encrypt("sk-test-secret-123")
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}
	if ct1 == ct2 {
		t.Fatal("expected unique nonces to produce different ciphertexts")
	}

	pt, err := boxB64.Decrypt(ct1)
	if err != nil || pt != "sk-test-secret-123" {
		t.Fatalf("Decrypt = %q, %v", pt, err)
	}

	// Tampered ciphertext must fail.
	tampered := ct1[:len(ct1)-2] + "AA"
	if _, err := boxHex.Decrypt(tampered); err == nil {
		t.Fatal("expected tampered ciphertext to fail decryption")
	}

	// Empty plaintext/ciphertext passes through even on nil box.
	nilBox, err := NewFromEnv("")
	if err != nil || nilBox != nil {
		t.Fatalf("NewFromEnv(empty) = %v, %v", nilBox, err)
	}
	if empty, err := nilBox.Encrypt(""); err != nil || empty != "" {
		t.Fatalf("nilBox.Encrypt(empty) = %q, %v", empty, err)
	}
	if _, err := nilBox.Encrypt("secret"); !errors.Is(err, ErrEncryptionKeyRequired) {
		t.Fatalf("nilBox.Encrypt = %v, want ErrEncryptionKeyRequired", err)
	}
	if _, err := NewFromEnv("short"); err == nil {
		t.Fatal("expected invalid ENCRYPTION_KEY to fail")
	}
}
