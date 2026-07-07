package api

// Content-addressed artifact store for plugin WASM bytes, ported from the BFF
// (web/apps/bff/src/plugin-artifacts.ts). Artifacts are written under a local
// directory keyed by their content digest, so the stored bytes are exactly
// what the manifest committed to; the recorded artifact_ref is the
// digest-derived key.
//
// Layout note: for a canonical "sha256-<hex>" digest the key IS the digest,
// which is also exactly the filename the runtime's wasm CAS resolver expects
// (internal/plugin/wasm/loader.go:42 joins the digest with ":"→"-" replaced —
// an identity transform on "sha256-<hex>"). Pointing CARRIER_PLUGIN_CACHE at
// the same directory therefore makes published artifacts loadable as-is.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// artifactKeyRe strips anything outside the BFF's filesystem-safe alphabet
// (plugin-artifacts.ts:14-16).
var artifactKeyRe = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

type artifactStore struct {
	root string
}

// keyFor maps a content digest to a filesystem-safe key.
func (s *artifactStore) keyFor(digest string) string {
	return artifactKeyRe.ReplaceAllString(digest, "_")
}

// Put persists artifact bytes keyed by digest; returns the artifact_ref
// (plugin-artifacts.ts:23-28).
func (s *artifactStore) Put(digest string, b []byte) (string, error) {
	if s.root == "" {
		return "", fmt.Errorf("artifact store: no root configured (PLUGIN_ARTIFACTS_ROOT)")
	}
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return "", err
	}
	ref := s.keyFor(digest)
	if err := os.WriteFile(filepath.Join(s.root, ref), b, 0o644); err != nil {
		return "", err
	}
	return ref, nil
}

// Get reads previously-stored artifact bytes by ref; (nil, nil) when absent
// (plugin-artifacts.ts:31-35).
func (s *artifactStore) Get(ref string) ([]byte, error) {
	if s.root == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(s.root, ref))
	if os.IsNotExist(err) {
		return nil, nil
	}
	return b, err
}
