package api

// Marketplace registry routes, ported from the BFF
// (web/apps/bff/src/routes/marketplace.ts):
//
//	GET  /api/marketplace/plugins?q=              search → MarketplacePlugin[]
//	GET  /api/marketplace/plugins/{name}/versions
//	GET  /api/marketplace/plugins/{name}/{version} → {manifest, manifestDigest, signature, wasmDigest}
//	POST /api/marketplace/plugins                  publish (verified publisher + detached sig)
//
// plus the publisher registry the BFF never exposed over HTTP (its tests
// seeded plugin_publisher rows directly, test/harness.ts:280-296):
//
//	GET  /api/marketplace/publishers
//	POST /api/marketplace/publishers
//
// Publish verification (marketplace.ts:10-16): (a) the named publisher exists
// AND is verified (403 unverified_publisher), (b) the detached signature
// verifies over the manifest digest against the publisher's registered key
// (400 bad_signature), (c) a referenced WASM artifact's bytes must hash to
// the digest the manifest recorded (400 wasm_digest_mismatch). The stored
// version is pinned by its immutable manifest_digest.

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/wickedev/carrier/internal/server"
)

// ── manifest model (contract PluginManifestSchema, index.ts:474-489) ─────────

type pluginCapabilities struct {
	Network          []string `json:"network"`
	Secrets          []string `json:"secrets"`
	KV               bool     `json:"kv"`
	PermissionsAllow bool     `json:"permissionsAllow"`
}

type manifestWasm struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

type manifestArtifacts struct {
	Wasm *manifestWasm `json:"wasm,omitempty"`
}

// declarativeConfig is the manifest's optional declarative layer — the same
// shape as a SessionConfig contribution (contract index.ts:361-434). The spec
// types are internal/server's SessionOptions members; their exported field
// names match the camelCase wire keys case-insensitively, which is exactly
// encoding/json's matching rule.
type declarativeConfig struct {
	Context       string                  `json:"context,omitempty"`
	Model         string                  `json:"model,omitempty"`
	Effort        string                  `json:"effort,omitempty"`
	MaxSteps      int                     `json:"maxSteps,omitempty"`
	ContextBudget int                     `json:"contextBudget,omitempty"`
	Env           map[string]string       `json:"env,omitempty"`
	MCPServers    []server.MCPServerSpec  `json:"mcpServers,omitempty"`
	Skills        []server.SkillSpec      `json:"skills,omitempty"`
	Subagents     []server.SubagentSpec   `json:"subagents,omitempty"`
	Hooks         []server.HookSpec       `json:"hooks,omitempty"`
	Permissions   []server.PermissionSpec `json:"permissions,omitempty"`
}

type pluginManifest struct {
	Name         string             `json:"name"`
	Version      string             `json:"version"`
	Publisher    string             `json:"publisher"`
	API          string             `json:"api"`
	Description  string             `json:"description"`
	Seams        []string           `json:"seams"`
	Capabilities pluginCapabilities `json:"capabilities"`
	Declarative  *declarativeConfig `json:"declarative,omitempty"`
	Artifacts    manifestArtifacts  `json:"artifacts"`
}

// validSeams is the SeamKindSchema enum (contract index.ts:444-451).
var validSeams = map[string]bool{
	"before_step": true, "tool_before": true, "tool_after": true,
	"permission_ask": true, "session_start": true, "session_end": true,
}

// ── manifest validation + normalization ──────────────────────────────────────

// normalizeManifest validates a decoded manifest object and applies the Zod
// defaults (PluginManifestSchema: description "", seams [], the capability
// flags, artifacts {}), mutating m in place so the canonical digest is
// computed over the same shape Zod's .parse() produced in the BFF. Deviation
// from Zod (documented): unknown keys are REJECTED instead of silently
// stripped — stricter, and it keeps the digest honest (a stripped key would
// otherwise sign differently than it was sent). Returns "" on success or an
// error token.
func normalizeManifest(m map[string]any) string {
	reqStr := func(key string, min1 bool) (string, bool) {
		v, ok := m[key].(string)
		if !ok || (min1 && v == "") {
			return "", false
		}
		return v, true
	}
	if _, ok := reqStr("name", true); !ok {
		return "invalid manifest.name"
	}
	if _, ok := reqStr("version", true); !ok {
		return "invalid manifest.version"
	}
	if _, ok := reqStr("publisher", true); !ok {
		return "invalid manifest.publisher"
	}
	if _, ok := reqStr("api", false); !ok {
		return "invalid manifest.api"
	}
	if _, present := m["description"]; !present {
		m["description"] = ""
	} else if _, ok := m["description"].(string); !ok {
		return "invalid manifest.description"
	}
	seams, err := normalizeStringArray(m, "seams")
	if err != "" {
		return "invalid manifest.seams"
	}
	for _, s := range seams {
		if !validSeams[s] {
			return "invalid manifest.seams"
		}
	}

	caps, ok := m["capabilities"].(map[string]any)
	if !ok {
		return "invalid manifest.capabilities"
	}
	if _, err := normalizeStringArray(caps, "network"); err != "" {
		return "invalid manifest.capabilities.network"
	}
	if _, err := normalizeStringArray(caps, "secrets"); err != "" {
		return "invalid manifest.capabilities.secrets"
	}
	for _, key := range []string{"kv", "permissionsAllow"} {
		if _, present := caps[key]; !present {
			caps[key] = false
		} else if _, ok := caps[key].(bool); !ok {
			return "invalid manifest.capabilities." + key
		}
	}
	for key := range caps {
		switch key {
		case "network", "secrets", "kv", "permissionsAllow":
		default:
			return "unknown manifest.capabilities key"
		}
	}

	if decl, present := m["declarative"]; present {
		if _, ok := decl.(map[string]any); !ok {
			return "invalid manifest.declarative"
		}
	}

	if _, present := m["artifacts"]; !present {
		m["artifacts"] = map[string]any{}
	}
	arts, ok := m["artifacts"].(map[string]any)
	if !ok {
		return "invalid manifest.artifacts"
	}
	for key := range arts {
		if key != "wasm" {
			return "unknown manifest.artifacts key"
		}
	}
	if wasmRaw, present := arts["wasm"]; present {
		wasm, ok := wasmRaw.(map[string]any)
		if !ok {
			return "invalid manifest.artifacts.wasm"
		}
		if p, ok := wasm["path"].(string); !ok || p == "" {
			return "invalid manifest.artifacts.wasm.path"
		}
		if d, ok := wasm["digest"].(string); !ok || d == "" {
			return "invalid manifest.artifacts.wasm.digest"
		}
		for key := range wasm {
			if key != "path" && key != "digest" {
				return "unknown manifest.artifacts.wasm key"
			}
		}
	}

	for key := range m {
		switch key {
		case "name", "version", "publisher", "api", "description", "seams",
			"capabilities", "declarative", "artifacts":
		default:
			return "unknown manifest key"
		}
	}
	return ""
}

// normalizeStringArray defaults a missing key to [] and requires an array of
// strings otherwise; returns the strings.
func normalizeStringArray(m map[string]any, key string) ([]string, string) {
	v, present := m[key]
	if !present || v == nil {
		m[key] = []any{}
		return nil, ""
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, "not_array"
	}
	out := make([]string, 0, len(arr))
	for _, el := range arr {
		s, ok := el.(string)
		if !ok {
			return nil, "not_string"
		}
		out = append(out, s)
	}
	return out, ""
}

// parseManifest decodes, validates, and canonicalizes a manifest. It returns
// the typed manifest, its canonical JSON (the stored manifest_json), and the
// manifest digest.
func parseManifest(raw json.RawMessage) (*pluginManifest, string, string, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, "", "", errors.New("invalid manifest")
	}
	if msg := normalizeManifest(obj); msg != "" {
		return nil, "", "", errors.New(msg)
	}
	canon, err := canonicalJSON(obj)
	if err != nil {
		return nil, "", "", err
	}
	var m pluginManifest
	if err := json.Unmarshal(canon, &m); err != nil {
		return nil, "", "", err
	}
	return &m, string(canon), "sha256-" + sha256Hex(canon), nil
}

// ── row lookups ───────────────────────────────────────────────────────────────

type pluginRow struct {
	ID            string
	Name          string
	PublisherID   string
	Description   string
	LatestVersion *string
}

// pluginByName resolves a plugin row by name (marketplace.ts:50-60); nil when
// absent.
func (a *API) pluginByName(r *http.Request, name string) (*pluginRow, error) {
	var p pluginRow
	err := a.db.QueryRowContext(r.Context(), a.db.Rebind(
		`SELECT id, name, publisher_id, description, latest_version FROM plugin WHERE name = ? LIMIT 1`), name,
	).Scan(&p.ID, &p.Name, &p.PublisherID, &p.Description, &p.LatestVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

type publisherRow struct {
	ID        string
	Name      string
	PublicKey string
	Verified  bool
	CreatedAt string
}

func (a *API) publisherByName(r *http.Request, name string) (*publisherRow, error) {
	var p publisherRow
	var verified int64
	err := a.db.QueryRowContext(r.Context(), a.db.Rebind(
		`SELECT id, name, public_key, verified, created_at FROM plugin_publisher WHERE name = ? LIMIT 1`), name,
	).Scan(&p.ID, &p.Name, &p.PublicKey, &verified, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.Verified = verified != 0
	return &p, nil
}

// ── publishers (no BFF HTTP equivalent — see the header note) ────────────────

type publisherDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Verified  bool   `json:"verified"`
	CreatedAt string `json:"createdAt"`
}

// handleListPublishers is GET /api/marketplace/publishers.
func (a *API) handleListPublishers(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.QueryContext(r.Context(),
		`SELECT id, name, verified, created_at FROM plugin_publisher ORDER BY name`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "publisher lookup failed")
		return
	}
	defer rows.Close()
	out := []publisherDTO{}
	for rows.Next() {
		var p publisherDTO
		var verified int64
		if err := rows.Scan(&p.ID, &p.Name, &verified, &p.CreatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "publisher scan failed")
			return
		}
		p.Verified = verified != 0
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "publisher lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreatePublisher is POST /api/marketplace/publishers: register a
// publisher name + ed25519 public key (PEM). The verified flag gates publish
// (marketplace.ts:167-176); the BFF had no API for setting it (rows were
// seeded), so accepting it here from any authenticated account is a
// dev-convenience stopgap until an operator/admin surface exists.
func (a *API) handleCreatePublisher(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		PublicKey string `json:"publicKey"`
		Verified  bool   `json:"verified"`
	}
	if err := readJSON(r, &body); err != nil || body.Name == "" || body.PublicKey == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if _, err := parseEd25519PublicKey(body.PublicKey); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_public_key")
		return
	}
	existing, err := a.publisherByName(r, body.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "publisher lookup failed")
		return
	}
	if existing != nil {
		writeError(w, http.StatusConflict, "name_taken")
		return
	}
	id := newID()
	now := nowFn()
	if _, err := a.db.ExecContext(r.Context(), a.db.Rebind(
		`INSERT INTO plugin_publisher (id, name, public_key, verified, created_at) VALUES (?, ?, ?, ?, ?)`),
		id, body.Name, body.PublicKey, boolInt(body.Verified), now,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "publisher insert failed")
		return
	}
	writeJSON(w, http.StatusCreated, publisherDTO{
		ID: id, Name: body.Name, Verified: body.Verified, CreatedAt: now,
	})
}

// ── search / versions ─────────────────────────────────────────────────────────

// marketplacePluginDTO is the contract MarketplacePluginSchema
// (index.ts:492-498).
type marketplacePluginDTO struct {
	Name          string `json:"name"`
	Publisher     string `json:"publisher"`
	Verified      bool   `json:"verified"`
	Description   string `json:"description"`
	LatestVersion string `json:"latestVersion"`
}

// handleMarketplaceSearch is GET /api/marketplace/plugins?q=
// (marketplace.ts:80-113): LIKE over name/description, publisher joined for
// the verified badge.
func (a *API) handleMarketplaceSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	sqlq := `SELECT p.name, COALESCE(pub.name, ''), COALESCE(pub.verified, 0), p.description, COALESCE(p.latest_version, '')
	         FROM plugin p LEFT JOIN plugin_publisher pub ON pub.id = p.publisher_id`
	args := []any{}
	if q != "" {
		sqlq += ` WHERE p.name LIKE ? OR p.description LIKE ?`
		args = append(args, "%"+q+"%", "%"+q+"%")
	}
	sqlq += ` ORDER BY p.name`
	rows, err := a.db.QueryContext(r.Context(), a.db.Rebind(sqlq), args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "plugin lookup failed")
		return
	}
	defer rows.Close()
	out := []marketplacePluginDTO{}
	for rows.Next() {
		var d marketplacePluginDTO
		var verified int64
		if err := rows.Scan(&d.Name, &d.Publisher, &verified, &d.Description, &d.LatestVersion); err != nil {
			writeError(w, http.StatusInternalServerError, "plugin scan failed")
			return
		}
		d.Verified = verified != 0
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "plugin lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// versionDTO is the contract PluginVersionSchema (index.ts:502-508).
type versionDTO struct {
	Name           string          `json:"name"`
	Version        string          `json:"version"`
	ManifestDigest string          `json:"manifestDigest"`
	Manifest       json.RawMessage `json:"manifest"`
	CreatedAt      string          `json:"createdAt"`
}

// handleMarketplaceVersions is GET /api/marketplace/plugins/{name}/versions
// (marketplace.ts:116-131).
func (a *API) handleMarketplaceVersions(w http.ResponseWriter, r *http.Request) {
	p, err := a.pluginByName(r, r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "plugin lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), a.db.Rebind(
		`SELECT version, manifest_digest, manifest_json, created_at FROM plugin_version WHERE plugin_id = ?`), p.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "version lookup failed")
		return
	}
	defer rows.Close()
	out := []versionDTO{}
	for rows.Next() {
		var d versionDTO
		var manifestJSON string
		if err := rows.Scan(&d.Version, &d.ManifestDigest, &manifestJSON, &d.CreatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "version scan failed")
			return
		}
		d.Name = p.Name
		d.Manifest = json.RawMessage(manifestJSON)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "version lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleMarketplaceVersion is GET /api/marketplace/plugins/{name}/{version}
// (marketplace.ts:134-156): manifest + detached signature + artifact refs.
func (a *API) handleMarketplaceVersion(w http.ResponseWriter, r *http.Request) {
	p, err := a.pluginByName(r, r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "plugin lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	var manifestJSON, digest, signature string
	var wasmDigest *string
	err = a.db.QueryRowContext(r.Context(), a.db.Rebind(
		`SELECT manifest_json, manifest_digest, signature, wasm_digest
		 FROM plugin_version WHERE plugin_id = ? AND version = ? LIMIT 1`),
		p.ID, r.PathValue("version"),
	).Scan(&manifestJSON, &digest, &signature, &wasmDigest)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "version lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"manifest":       json.RawMessage(manifestJSON),
		"manifestDigest": digest,
		"signature":      signature,
		"wasmDigest":     wasmDigest,
	})
}

// ── publish ───────────────────────────────────────────────────────────────────

// handleMarketplacePublish is POST /api/marketplace/plugins
// (marketplace.ts:159-256).
func (a *API) handleMarketplacePublish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		Manifest   json.RawMessage `json:"manifest"`
		Signature  string          `json:"signature"`
		WasmBase64 string          `json:"wasmBase64"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Manifest) == 0 || body.Signature == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	manifest, canon, digest, err := parseManifest(body.Manifest)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}

	// (a) publisher must exist AND be verified (marketplace.ts:167-176).
	publisher, err := a.publisherByName(r, manifest.Publisher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "publisher lookup failed")
		return
	}
	if publisher == nil || !publisher.Verified {
		writeError(w, http.StatusForbidden, "unverified_publisher")
		return
	}

	// (b) the detached signature must verify over the manifest digest
	// (marketplace.ts:178-182).
	if !verifyDetachedSignature(digest, body.Signature, publisher.PublicKey) {
		writeError(w, http.StatusBadRequest, "bad_signature")
		return
	}

	// (c) a referenced WASM artifact's bytes must hash to the recorded digest;
	// store them content-addressed (marketplace.ts:184-197).
	var wasmDigest *string
	var artifactRef *string
	if wasm := manifest.Artifacts.Wasm; wasm != nil {
		if body.WasmBase64 == "" {
			writeError(w, http.StatusBadRequest, "wasm_digest_mismatch")
			return
		}
		bytes, err := base64.StdEncoding.DecodeString(body.WasmBase64)
		if err != nil || artifactDigest(bytes) != wasm.Digest {
			writeError(w, http.StatusBadRequest, "wasm_digest_mismatch")
			return
		}
		ref, err := a.artifacts.Put(wasm.Digest, bytes)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "artifact store failed")
			return
		}
		wasmDigest, artifactRef = &wasm.Digest, &ref
	}

	// Upsert the plugin row, owned by this publisher (marketplace.ts:199-215).
	p, err := a.pluginByName(r, manifest.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "plugin lookup failed")
		return
	}
	if p != nil && p.PublisherID != publisher.ID {
		writeError(w, http.StatusForbidden, "name_taken")
		return
	}
	if p == nil {
		id := newID()
		if _, err := a.db.ExecContext(ctx, a.db.Rebind(
			`INSERT INTO plugin (id, name, publisher_id, description, latest_version) VALUES (?, ?, ?, ?, ?)`),
			id, manifest.Name, publisher.ID, manifest.Description, manifest.Version,
		); err != nil {
			writeError(w, http.StatusInternalServerError, "plugin insert failed")
			return
		}
		p = &pluginRow{ID: id, Name: manifest.Name, PublisherID: publisher.ID}
	}

	// Reject a duplicate (plugin_id, version) (marketplace.ts:217-228).
	var one int
	err = a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT 1 FROM plugin_version WHERE plugin_id = ? AND version = ? LIMIT 1`),
		p.ID, manifest.Version).Scan(&one)
	if err == nil {
		writeError(w, http.StatusConflict, "version_exists")
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "version lookup failed")
		return
	}

	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO plugin_version (id, plugin_id, version, manifest_digest, manifest_json, signature, wasm_digest, artifact_ref, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		newID(), p.ID, manifest.Version, digest, canon, body.Signature,
		wasmDigest, artifactRef, nowFn(),
	); err != nil {
		writeError(w, http.StatusInternalServerError, "version insert failed")
		return
	}

	// Track latest version + keep the description fresh (marketplace.ts:241-245).
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`UPDATE plugin SET latest_version = ?, description = ? WHERE id = ?`),
		manifest.Version, manifest.Description, p.ID,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "plugin update failed")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"name":           manifest.Name,
		"version":        manifest.Version,
		"manifestDigest": digest,
		"wasmDigest":     wasmDigest,
	})
}
