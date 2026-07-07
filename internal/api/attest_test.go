package api

// Port of the BFF attest test scenarios
// (web/apps/bff/src/test/plugin-attest.test.ts).

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
)

// testKeypair generates an ed25519 keypair as node-compatible PEMs
// (spki public / pkcs8 private), like the BFF harness pems() helper.
func testKeypair(t *testing.T) (pubPEM, privPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	return pubPEM, privPEM
}

// jsonValue round-trips v through JSON so digests operate on the same shapes
// (map[string]any / []any / float64) a decoded request body would carry.
func jsonValue(t *testing.T, src string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(src), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func mustDigest(t *testing.T, v any) string {
	t.Helper()
	d, err := manifestDigest(v)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

const baseManifest = `{
  "name": "acme/lint",
  "version": "1.2.0",
  "publisher": "acme",
  "capabilities": { "network": ["api.acme.com"], "kv": true }
}`

func TestDigestStableAcrossKeyReorder(t *testing.T) {
	reordered := `{
	  "capabilities": { "kv": true, "network": ["api.acme.com"] },
	  "version": "1.2.0",
	  "publisher": "acme",
	  "name": "acme/lint"
	}`
	if a, b := mustDigest(t, jsonValue(t, baseManifest)), mustDigest(t, jsonValue(t, reordered)); a != b {
		t.Errorf("digest differs across key reorder: %s vs %s", a, b)
	}
	// canonicalJSON sorts keys recursively.
	if got, err := canonicalJSON(jsonValue(t, `{"b":1,"a":2}`)); err != nil || string(got) != `{"a":2,"b":1}` {
		t.Errorf("canonicalJSON = %s (err %v), want {\"a\":2,\"b\":1}", got, err)
	}
}

func TestTamperedManifestYieldsDifferentDigest(t *testing.T) {
	tampered := strings.Replace(baseManifest, "1.2.0", "1.2.1", 1)
	if mustDigest(t, jsonValue(t, baseManifest)) == mustDigest(t, jsonValue(t, tampered)) {
		t.Error("tampered manifest digests equal")
	}
}

func TestArrayOrderIsPreserved(t *testing.T) {
	a := jsonValue(t, `{"seams":["a","b"]}`)
	b := jsonValue(t, `{"seams":["b","a"]}`)
	if mustDigest(t, a) == mustDigest(t, b) {
		t.Error("array reorder digests equal (arrays are semantically ordered)")
	}
}

func TestSignatureRoundtripAndForgery(t *testing.T) {
	pub, priv := testKeypair(t)
	digest := mustDigest(t, jsonValue(t, baseManifest))
	sig, err := signDetached(digest, priv)
	if err != nil {
		t.Fatal(err)
	}
	if !verifyDetachedSignature(digest, sig, pub) {
		t.Error("valid signature did not verify")
	}
	// The wrong key must fail (a FORGED publisher).
	otherPub, _ := testKeypair(t)
	if verifyDetachedSignature(digest, sig, otherPub) {
		t.Error("signature verified against the wrong key")
	}
	// A tampered digest no longer verifies against the original signature.
	tampered := mustDigest(t, jsonValue(t, strings.Replace(baseManifest, "1.2.0", "9.9.9", 1)))
	if verifyDetachedSignature(tampered, sig, pub) {
		t.Error("signature verified over a tampered digest")
	}
	// Garbage inputs return false, never panic (plugin-attest.ts:70-80).
	if verifyDetachedSignature(digest, "AAAA", pub) {
		t.Error("garbage signature verified")
	}
	if verifyDetachedSignature(digest, "%%%not-base64%%%", pub) {
		t.Error("non-base64 signature verified")
	}
	if verifyDetachedSignature(digest, sig, "not a pem") {
		t.Error("non-PEM key verified")
	}
}

func TestDigestPrefixes(t *testing.T) {
	if d := mustDigest(t, jsonValue(t, baseManifest)); !strings.HasPrefix(d, "sha256-") {
		t.Errorf("manifest digest = %q, want sha256- prefix", d)
	}
	if d := artifactDigest([]byte("hello")); !strings.HasPrefix(d, "sha256-") {
		t.Errorf("artifact digest = %q, want sha256- prefix", d)
	}
}
