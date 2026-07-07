package api

// Password hashing, ported from the BFF (web/apps/bff/src/auth/password.ts):
// Node's crypto.scrypt with a random 16-byte salt and a 64-byte key, stored
// as "scrypt$<saltHex>$<keyHex>" and verified in constant time. Node's scrypt
// defaults are N=16384, r=8, p=1 (Node docs, crypto.scrypt), so the same
// parameters are used here — golang.org/x/crypto/scrypt is the Go equivalent.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"

	"golang.org/x/crypto/scrypt"
)

const (
	scryptN      = 16384 // Node crypto.scrypt default cost
	scryptR      = 8     // Node default blockSize
	scryptP      = 1     // Node default parallelization
	scryptKeyLen = 64    // password.ts:9 KEYLEN
)

// HashPassword hashes a plaintext password with a random salt
// (password.ts:12-16).
func HashPassword(plain string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("api: generate salt: %w", err)
	}
	key, err := scrypt.Key([]byte(plain), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return "", fmt.Errorf("api: scrypt: %w", err)
	}
	return "scrypt$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(key), nil
}

// VerifyPassword checks plain against a stored "scrypt$salt$key" hash
// (password.ts:19-30). Malformed or empty hashes verify false.
func VerifyPassword(plain, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 3 || parts[0] != "scrypt" || parts[1] == "" || parts[2] == "" {
		return false
	}
	salt, err := hex.DecodeString(parts[1])
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(parts[2])
	if err != nil || len(expected) == 0 {
		return false
	}
	key, err := scrypt.Key([]byte(plain), salt, scryptN, scryptR, scryptP, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(key, expected) == 1
}
