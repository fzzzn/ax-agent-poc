// Package crypto provides AES-256-GCM authenticated encryption helpers for
// storing provider API keys, GitHub tokens, and channel secrets at rest.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrEncryptionKeyRequired is returned when encryption or decryption is
// attempted without a configured 32-byte ENCRYPTION_KEY.
var ErrEncryptionKeyRequired = errors.New("crypto: ENCRYPTION_KEY is not configured")

const tokenPrefix = "v1:"

// Box encrypts and decrypts short secrets using AES-256-GCM.
type Box struct {
	aead cipher.AEAD
}

// New constructs a Box from a 32-byte AES-256 key.
func New(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("crypto: key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: new cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: new gcm: %w", err)
	}
	return &Box{aead: aead}, nil
}

// NewFromEnv parses ENCRYPTION_KEY from 64-char hex or base64 encoding.
// If raw is empty, it returns (nil, nil) so callers can run without encryption
// until a secret needs to be stored.
func NewFromEnv(raw string) (*Box, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if len(s) == 64 {
		if key, err := hex.DecodeString(s); err == nil && len(key) == 32 {
			return New(key)
		}
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.RawURLEncoding,
	} {
		if key, err := enc.DecodeString(s); err == nil && len(key) == 32 {
			return New(key)
		}
	}
	return nil, errors.New("crypto: ENCRYPTION_KEY must be a 32-byte hex (64 chars) or base64 string")
}

// Encrypt seals plaintext using AES-256-GCM and a fresh 12-byte random nonce.
func (b *Box) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if b == nil || b.aead == nil {
		return "", ErrEncryptionKeyRequired
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("crypto: random nonce: %w", err)
	}
	sealed := b.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return tokenPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Decrypt verifies and opens a ciphertext previously produced by Encrypt.
func (b *Box) Decrypt(ciphertext string) (string, error) {
	if ciphertext == "" {
		return "", nil
	}
	if b == nil || b.aead == nil {
		return "", ErrEncryptionKeyRequired
	}
	if !strings.HasPrefix(ciphertext, tokenPrefix) {
		return "", errors.New("crypto: invalid ciphertext format")
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(ciphertext, tokenPrefix))
	if err != nil {
		return "", fmt.Errorf("crypto: decode ciphertext: %w", err)
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("crypto: ciphertext too short")
	}
	plain, err := b.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("crypto: decrypt failed: %w", err)
	}
	return string(plain), nil
}
