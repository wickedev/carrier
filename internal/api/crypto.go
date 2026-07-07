package api

// AES-256-GCM encryption for config secrets (env var values flagged secret),
// ported from the BFF (web/apps/bff/src/crypto.ts). The 32-byte key is
// derived from the CONFIG_SECRET_KEY env (BFF name kept, config.ts:54-57) via
// SHA-256, so any secret string length is accepted. Encrypt returns
// "iv:authTag:ciphertext" as hex-joined fields; Decrypt reverses it.
// Non-secret env values are stored plaintext and never pass through here.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// gcmIVLen is the 96-bit nonce recommended for GCM (crypto.ts:16).
const gcmIVLen = 12

type configCrypto struct {
	key [32]byte
}

func newConfigCrypto(secret string) *configCrypto {
	return &configCrypto{key: sha256.Sum256([]byte(secret))}
}

func (c *configCrypto) gcm() (cipher.AEAD, error) {
	block, err := aes.NewCipher(c.key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Encrypt encrypts plain → "iv:authTag:ciphertext" (all hex), matching the
// BFF's on-disk format (crypto.ts:27-40) so the semantics survive the port.
func (c *configCrypto) Encrypt(plain string) (string, error) {
	aead, err := c.gcm()
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcmIVLen)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	// Go's GCM Seal appends the 16-byte tag AFTER the ciphertext; node keeps
	// them separate — split so the stored format matches the BFF's.
	sealed := aead.Seal(nil, iv, []byte(plain), nil)
	ct, tag := sealed[:len(sealed)-aead.Overhead()], sealed[len(sealed)-aead.Overhead():]
	return hex.EncodeToString(iv) + ":" + hex.EncodeToString(tag) + ":" + hex.EncodeToString(ct), nil
}

// Decrypt reverses Encrypt (crypto.ts:43-59).
func (c *configCrypto) Decrypt(s string) (string, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return "", fmt.Errorf("invalid ciphertext format")
	}
	iv, err := hex.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("invalid ciphertext iv")
	}
	tag, err := hex.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("invalid ciphertext tag")
	}
	ct, err := hex.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("invalid ciphertext body")
	}
	aead, err := c.gcm()
	if err != nil {
		return "", err
	}
	plain, err := aead.Open(nil, iv, append(ct, tag...), nil)
	if err != nil {
		return "", fmt.Errorf("decrypt failed: %w", err)
	}
	return string(plain), nil
}
