package api

// Detached attestation for the plugin marketplace, ported from the BFF
// (web/apps/bff/src/plugin-attest.ts) onto crypto/ed25519. Placement note:
// this lives in internal/api (not internal/cp) because it has no store
// dependence and its only callers are the /api marketplace + install routes;
// the runtime's own load-time verification is separate (internal/plugin/wasm
// re-hashes artifact bytes itself, loader.go:47-49).
//
// Shape (plugin-attest.ts:1-17): integrity and signature stay OUT of the
// manifest — a manifest cannot contain a hash/signature of a bundle that
// includes the manifest itself. Instead:
//   - the manifest commits to each referenced artifact by content digest;
//   - the version identity is manifestDigest = "sha256-" + sha256(canonical
//     JSON of the manifest), object keys sorted recursively;
//   - the signature is a DETACHED ed25519 signature over the digest string.
//
// Canonical-JSON parity with the TS reference (canonicalJSON,
// plugin-attest.ts:23-40): Go's encoding/json already sorts map keys at every
// level, its float64 formatting follows ECMAScript Number#toString, and with
// SetEscapeHTML(false) strings are emitted raw exactly like JSON.stringify —
// so a manifest signed against the TS tool verifies here byte-for-byte.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
)

// canonicalJSON serializes v with object keys sorted recursively so the bytes
// are independent of key insertion order; arrays preserve order (they are
// semantically ordered). v must be JSON-shaped (maps/slices/strings/float64/
// bool/nil, i.e. the output of json.Unmarshal into any).
func canonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// manifestDigest is the version identity: "sha256-" + sha256(canonicalJSON
// (manifest)). The manifest MUST NOT carry its own digest/signature
// (plugin-attest.ts:48-50).
func manifestDigest(manifest any) (string, error) {
	b, err := canonicalJSON(manifest)
	if err != nil {
		return "", err
	}
	return "sha256-" + sha256Hex(b), nil
}

// artifactDigest is the content digest of an artifact's raw bytes
// (plugin-attest.ts:53-55).
func artifactDigest(b []byte) string {
	return "sha256-" + sha256Hex(b)
}

// parseEd25519PublicKey decodes a PEM (SPKI) ed25519 public key — the format
// the BFF stored in plugin_publisher.public_key (node's spki/pem export).
func parseEd25519PublicKey(pemStr string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, fmt.Errorf("attest: public key is not PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("attest: parse public key: %w", err)
	}
	ed, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("attest: public key is not ed25519")
	}
	return ed, nil
}

// parseEd25519PrivateKey decodes a PEM (PKCS#8) ed25519 private key (node's
// pkcs8/pem export). Used by tests/publishers, mirroring signDetached's
// contract (plugin-attest.ts:59).
func parseEd25519PrivateKey(pemStr string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, fmt.Errorf("attest: private key is not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("attest: parse private key: %w", err)
	}
	ed, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("attest: private key is not ed25519")
	}
	return ed, nil
}

// signDetached produces a detached ed25519 signature (base64) over the
// manifest digest string (plugin-attest.ts:59-62).
func signDetached(digest, privateKeyPEM string) (string, error) {
	key, err := parseEd25519PrivateKey(privateKeyPEM)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(digest))), nil
}

// verifyDetachedSignature verifies a detached ed25519 signature (base64) over
// the manifest digest against the publisher's PEM public key. False on ANY
// failure — malformed key, malformed base64, or a bad signature
// (plugin-attest.ts:66-81).
func verifyDetachedSignature(digest, signature, publisherPublicKeyPEM string) bool {
	pub, err := parseEd25519PublicKey(publisherPublicKeyPEM)
	if err != nil {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, []byte(digest), sig)
}
