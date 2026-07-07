package api

// Port of the BFF marketplace + install test scenarios
// (web/apps/bff/src/test/marketplace.test.ts) plus the U4 E2E: publish →
// install → session creation assembles the plugin into the runtime's
// SessionOptions (plugin-assembly.test.ts semantics over the fake Runtime).

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// seedPublisher inserts a publisher row with a fresh keypair, like the BFF
// harness (test/harness.ts:280-296).
func seedPublisher(t *testing.T, a *API, name string, verified bool) (pubPEM, privPEM string) {
	t.Helper()
	pubPEM, privPEM = testKeypair(t)
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO plugin_publisher (id, name, public_key, verified, created_at) VALUES (?, ?, ?, ?, ?)`),
		newID(), name, pubPEM, boolInt(verified), nowFn()); err != nil {
		t.Fatalf("seed publisher: %v", err)
	}
	return pubPEM, privPEM
}

type builtPlugin struct {
	manifest   map[string]any
	digest     string
	signature  string
	wasmBase64 string
}

// buildSamplePlugin mirrors the BFF harness builder (harness.ts:298-327): a
// complete manifest (defaults filled) + its detached signature.
func buildSamplePlugin(t *testing.T, name, version, publisher, privPEM string, wasm []byte, mutate func(m map[string]any)) builtPlugin {
	t.Helper()
	m := map[string]any{
		"name": name, "version": version, "publisher": publisher,
		"api": "carrier.plugin/v1", "description": "sample " + name,
		"seams": []any{},
		"capabilities": map[string]any{
			"network": []any{}, "secrets": []any{}, "kv": false, "permissionsAllow": false,
		},
		"artifacts": map[string]any{},
	}
	b := builtPlugin{}
	if wasm != nil {
		m["artifacts"] = map[string]any{
			"wasm": map[string]any{"path": "plugin.wasm", "digest": artifactDigest(wasm)},
		}
		b.wasmBase64 = base64.StdEncoding.EncodeToString(wasm)
	}
	if mutate != nil {
		mutate(m)
	}
	digest, err := manifestDigest(m)
	if err != nil {
		t.Fatalf("manifest digest: %v", err)
	}
	sig, err := signDetached(digest, privPEM)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	b.manifest, b.digest, b.signature = m, digest, sig
	return b
}

func publishBody(t *testing.T, b builtPlugin, overrideSig string) string {
	t.Helper()
	sig := b.signature
	if overrideSig != "" {
		sig = overrideSig
	}
	body := map[string]any{"manifest": b.manifest, "signature": sig}
	if b.wasmBase64 != "" {
		body["wasmBase64"] = b.wasmBase64
	}
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// publishVia publishes a built plugin through POST /api/marketplace/plugins.
func publishVia(t *testing.T, ts *httptest.Server, cookie *http.Cookie, b builtPlugin) {
	t.Helper()
	code, body := request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, ""))
	if code != 201 {
		t.Fatalf("publish = %d %s", code, body)
	}
}

func TestMarketplacePublishRequiresVerifiedPublisher(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, _ := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", false) // NOT verified
	b := buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, nil)
	code, body := request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, ""))
	if code != 403 || !strings.Contains(string(body), "unverified_publisher") {
		t.Fatalf("publish = %d %s, want 403 unverified_publisher", code, body)
	}
}

func TestMarketplacePublishRejectsBadSignature(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, _ := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	b := buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, nil)
	code, body := request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, "AAAA"))
	if code != 400 || !strings.Contains(string(body), "bad_signature") {
		t.Fatalf("publish = %d %s, want 400 bad_signature", code, body)
	}
	// A FORGED signature — valid base64, signed by a different key — is
	// equally rejected.
	_, otherPriv := testKeypair(t)
	forged, err := signDetached(b.digest, otherPriv)
	if err != nil {
		t.Fatal(err)
	}
	code, body = request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, forged))
	if code != 400 || !strings.Contains(string(body), "bad_signature") {
		t.Fatalf("forged publish = %d %s, want 400 bad_signature", code, body)
	}
}

func TestMarketplacePublishRejectsWasmDigestMismatch(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, _ := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	b := buildSamplePlugin(t, "acme/active", "1.0.0", "acme", priv, []byte("the-real-wasm-bytes"), nil)
	// Send DIFFERENT bytes than the manifest committed to.
	b.wasmBase64 = base64.StdEncoding.EncodeToString([]byte("different-bytes"))
	code, body := request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, ""))
	if code != 400 || !strings.Contains(string(body), "wasm_digest_mismatch") {
		t.Fatalf("publish = %d %s, want 400 wasm_digest_mismatch", code, body)
	}
	// A wasm artifact with NO bytes provided is the same failure
	// (marketplace.ts:190).
	b.wasmBase64 = ""
	code, body = request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, ""))
	if code != 400 || !strings.Contains(string(body), "wasm_digest_mismatch") {
		t.Fatalf("publish without bytes = %d %s, want 400 wasm_digest_mismatch", code, body)
	}
}

func TestMarketplacePublishSearchVersionsFetch(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, _ := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	wasm := []byte("wasm-module-bytes")
	b := buildSamplePlugin(t, "acme/active", "1.0.0", "acme", priv, wasm, nil)

	code, body := request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, ""))
	if code != 201 {
		t.Fatalf("publish = %d %s", code, body)
	}
	pub := decode[map[string]any](t, body)
	if pub["manifestDigest"] != b.digest {
		t.Errorf("publish digest = %v, want %s", pub["manifestDigest"], b.digest)
	}

	// The artifact is stored content-addressed under the configured root.
	stored, err := a.artifacts.Get(a.artifacts.keyFor(artifactDigest(wasm)))
	if err != nil || string(stored) != string(wasm) {
		t.Errorf("stored artifact = %q (err %v), want the published bytes", stored, err)
	}

	// search
	code, body = request(t, ts, "GET", "/api/marketplace/plugins?q=active", cookie, "")
	if code != 200 {
		t.Fatalf("search = %d %s", code, body)
	}
	listings := decode[[]marketplacePluginDTO](t, body)
	if len(listings) != 1 || listings[0].Name != "acme/active" || listings[0].Publisher != "acme" ||
		!listings[0].Verified || listings[0].LatestVersion != "1.0.0" {
		t.Errorf("listings = %+v", listings)
	}
	// A non-matching query finds nothing.
	if _, body := request(t, ts, "GET", "/api/marketplace/plugins?q=zzz", cookie, ""); string(body) != "[]\n" {
		t.Errorf("empty search = %s, want []", body)
	}

	// versions (plugin names contain '/', so the path segment is escaped —
	// marketplace.test.ts:122-124 used acme%2Factive too).
	esc := url.PathEscape("acme/active")
	code, body = request(t, ts, "GET", "/api/marketplace/plugins/"+esc+"/versions", cookie, "")
	if code != 200 {
		t.Fatalf("versions = %d %s", code, body)
	}
	versions := decode[[]versionDTO](t, body)
	if len(versions) != 1 || versions[0].Version != "1.0.0" || versions[0].Name != "acme/active" {
		t.Errorf("versions = %+v", versions)
	}

	// one version → manifest + signature + wasmDigest
	code, body = request(t, ts, "GET", "/api/marketplace/plugins/"+esc+"/1.0.0", cookie, "")
	if code != 200 {
		t.Fatalf("version fetch = %d %s", code, body)
	}
	var ver struct {
		ManifestDigest string          `json:"manifestDigest"`
		Signature      string          `json:"signature"`
		WasmDigest     *string         `json:"wasmDigest"`
		Manifest       json.RawMessage `json:"manifest"`
	}
	if err := json.Unmarshal(body, &ver); err != nil {
		t.Fatal(err)
	}
	if ver.ManifestDigest != b.digest || ver.Signature != b.signature {
		t.Errorf("version = %+v, want the published digest+signature", ver)
	}
	if ver.WasmDigest == nil || *ver.WasmDigest != artifactDigest(wasm) {
		t.Errorf("wasmDigest = %v, want %s", ver.WasmDigest, artifactDigest(wasm))
	}
	// A missing plugin/version 404s.
	if code, _ := request(t, ts, "GET", "/api/marketplace/plugins/ghost/versions", cookie, ""); code != 404 {
		t.Errorf("missing plugin versions = %d, want 404", code)
	}
	if code, _ := request(t, ts, "GET", "/api/marketplace/plugins/"+esc+"/9.9.9", cookie, ""); code != 404 {
		t.Errorf("missing version = %d, want 404", code)
	}

	// Duplicate (plugin, version) → 409; a different publisher taking the
	// name → 403 name_taken.
	code, body = request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, b, ""))
	if code != 409 || !strings.Contains(string(body), "version_exists") {
		t.Errorf("duplicate publish = %d %s, want 409 version_exists", code, body)
	}
	_, otherPriv := seedPublisher(t, a, "rival", true)
	rival := buildSamplePlugin(t, "acme/active", "2.0.0", "rival", otherPriv, nil, nil)
	code, body = request(t, ts, "POST", "/api/marketplace/plugins", cookie, publishBody(t, rival, ""))
	if code != 403 || !strings.Contains(string(body), "name_taken") {
		t.Errorf("name takeover = %d %s, want 403 name_taken", code, body)
	}
}

// seedMemberAccount provisions a second local account and adds it to orgID
// with the given role, returning its session cookie.
func seedMemberAccount(t *testing.T, a *API, ts *httptest.Server, orgID, email, role string) *http.Cookie {
	t.Helper()
	if _, err := a.provisionLocalAccount(email, "pw", "Member"); err != nil {
		t.Fatal(err)
	}
	cookie := cookieNamed(t, devLogin(t, ts, email, "pw"), SessionCookie)
	if cookie == nil {
		t.Fatal("no cookie for member account")
	}
	_, me := getMe(t, ts, cookie)
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, ?)`),
		me.Account.ID, orgID, role); err != nil {
		t.Fatal(err)
	}
	return cookie
}

func TestPluginInstallNonManagerForbidden(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	publishVia(t, ts, cookie, buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, nil))

	member := seedMemberAccount(t, a, ts, orgID, "member@example.com", "member")
	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", member,
		`{"name":"acme/lint","version":"1.0.0"}`)
	if code != 403 {
		t.Fatalf("member install = %d %s, want 403", code, body)
	}
	// The member CAN list installs (membership suffices).
	if code, _ := request(t, ts, "GET", "/api/orgs/"+orgID+"/plugins", member, ""); code != 200 {
		t.Errorf("member list = %d, want 200", code)
	}
}

func TestPluginInstallMissingVersionRejected(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"ghost/plugin","version":"9.9.9"}`)
	if code != 400 || !strings.Contains(string(body), "version_not_found") {
		t.Fatalf("install = %d %s, want 400 version_not_found", code, body)
	}
}

func TestPluginInstallPinsDigestAndLists(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	b := buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, func(m map[string]any) {
		m["capabilities"] = map[string]any{
			"network": []any{"api.acme.com"}, "secrets": []any{},
			"kv": false, "permissionsAllow": true,
		}
	})
	publishVia(t, ts, cookie, b)

	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/lint","version":"1.0.0","grantedCaps":["network:api.acme.com"],"allowPermissions":true}`)
	if code != 201 {
		t.Fatalf("install = %d %s", code, body)
	}
	install := decode[installDTO](t, body)
	if install.ManifestDigest != b.digest {
		t.Errorf("lockfile digest = %s, want %s", install.ManifestDigest, b.digest)
	}
	if len(install.GrantedCaps) != 1 || install.GrantedCaps[0] != "network:api.acme.com" || !install.AllowPermissions {
		t.Errorf("install = %+v", install)
	}
	code, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/plugins", cookie, "")
	if code != 200 {
		t.Fatalf("list = %d %s", code, body)
	}
	if list := decode[[]installDTO](t, body); len(list) != 1 {
		t.Errorf("installs = %+v, want 1", list)
	}
}

func TestPluginInstallCannotGrantUndeclaredCapability(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	// The manifest declares only network:api.acme.com — nothing else.
	publishVia(t, ts, cookie, buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, func(m map[string]any) {
		m["capabilities"] = map[string]any{
			"network": []any{"api.acme.com"}, "secrets": []any{},
			"kv": false, "permissionsAllow": false,
		}
	}))

	for _, body := range []string{
		`{"name":"acme/lint","version":"1.0.0","grantedCaps":["network:evil.com"]}`, // undeclared host
		`{"name":"acme/lint","version":"1.0.0","grantedCaps":["secret:STOLEN"]}`,    // undeclared secret
		`{"name":"acme/lint","version":"1.0.0","grantedCaps":["kv"]}`,               // kv not requested
		`{"name":"acme/lint","version":"1.0.0","allowPermissions":true}`,            // permissions.allow not requested
	} {
		code, respBody := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie, body)
		if code != 400 || !strings.Contains(string(respBody), "capability_not_declared") {
			t.Errorf("install %s = %d %s, want 400 capability_not_declared", body, code, respBody)
		}
	}
	// A grant within the manifest succeeds.
	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/lint","version":"1.0.0","grantedCaps":["network:api.acme.com"]}`)
	if code != 201 {
		t.Errorf("in-manifest grant = %d %s, want 201", code, body)
	}
}

func TestPluginPatchCannotEscalateCapabilities(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	publishVia(t, ts, cookie, buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, func(m map[string]any) {
		m["capabilities"] = map[string]any{
			"network": []any{"api.acme.com"}, "secrets": []any{},
			"kv": false, "permissionsAllow": false,
		}
	}))
	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/lint","version":"1.0.0","grantedCaps":["network:api.acme.com"]}`)
	created := decode[installDTO](t, body)

	// Widening caps via PATCH is rejected.
	code, respBody := request(t, ts, "PATCH", "/api/orgs/"+orgID+"/plugins/"+created.ID, cookie,
		`{"grantedCaps":["network:evil.com"]}`)
	if code != 400 || !strings.Contains(string(respBody), "capability_not_declared") {
		t.Fatalf("escalating patch = %d %s, want 400 capability_not_declared", code, respBody)
	}
	// An enabled-only toggle still works.
	code, respBody = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/plugins/"+created.ID, cookie,
		`{"enabled":false}`)
	if code != 200 {
		t.Fatalf("toggle = %d %s, want 200", code, respBody)
	}
	if toggled := decode[installDTO](t, respBody); toggled.Enabled {
		t.Errorf("toggled = %+v, want enabled=false", toggled)
	}
}

func TestOrgAllowlistBlocksUnlistedPlugin(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv1 := seedPublisher(t, a, "pub-lint", true)
	publishVia(t, ts, cookie, buildSamplePlugin(t, "acme/lint", "1.0.0", "pub-lint", priv1, nil, nil))
	_, priv2 := seedPublisher(t, a, "pub-other", true)
	publishVia(t, ts, cookie, buildSamplePlugin(t, "acme/other", "1.0.0", "pub-other", priv2, nil, nil))

	// Allowlist only acme/other → acme/lint is blocked (the BFF seeded
	// allowlist rows directly too — marketplace.test.ts:298-301).
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO org_plugin_allowlist (org_id, plugin_name) VALUES (?, ?)`),
		orgID, "acme/other"); err != nil {
		t.Fatal(err)
	}
	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/lint","version":"1.0.0"}`)
	if code != 403 || !strings.Contains(string(body), "not_allowlisted") {
		t.Fatalf("blocked install = %d %s, want 403 not_allowlisted", code, body)
	}
	code, body = request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/other","version":"1.0.0"}`)
	if code != 201 {
		t.Fatalf("allowed install = %d %s, want 201", code, body)
	}
	// The allowlist gates PROJECT installs of the same org too (the project
	// resolver carries orgId for exactly this — plugin-install.ts:388-398).
	_, body = request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, body)
	code, body = request(t, ts, "POST", "/api/projects/"+proj.ID+"/plugins", cookie,
		`{"name":"acme/lint","version":"1.0.0"}`)
	if code != 403 || !strings.Contains(string(body), "not_allowlisted") {
		t.Fatalf("blocked project install = %d %s, want 403 not_allowlisted", code, body)
	}
}

func TestPluginPatchUpgradeRepinsDigestThenUninstall(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	v1 := buildSamplePlugin(t, "acme/lint", "1.0.0", "acme", priv, nil, nil)
	publishVia(t, ts, cookie, v1)
	v2 := buildSamplePlugin(t, "acme/lint", "2.0.0", "acme", priv, nil, nil)
	publishVia(t, ts, cookie, v2)

	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/lint","version":"1.0.0"}`)
	install := decode[installDTO](t, body)

	code, body := request(t, ts, "PATCH", "/api/orgs/"+orgID+"/plugins/"+install.ID, cookie,
		`{"version":"2.0.0"}`)
	if code != 200 {
		t.Fatalf("upgrade = %d %s", code, body)
	}
	after := decode[installDTO](t, body)
	if after.Version != "2.0.0" || after.ManifestDigest != v2.digest || after.ManifestDigest == v1.digest {
		t.Errorf("after upgrade = %+v, want re-pinned v2 digest", after)
	}
	// Upgrading to a version that does not exist is rejected.
	if code, body := request(t, ts, "PATCH", "/api/orgs/"+orgID+"/plugins/"+install.ID, cookie,
		`{"version":"3.0.0"}`); code != 400 || !strings.Contains(string(body), "version_not_found") {
		t.Errorf("missing upgrade = %d %s, want 400 version_not_found", code, body)
	}

	// disable + delete
	code, body = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/plugins/"+install.ID, cookie, `{"enabled":false}`)
	if code != 200 || decode[installDTO](t, body).Enabled {
		t.Fatalf("disable = %d %s", code, body)
	}
	if code, _ := request(t, ts, "DELETE", "/api/orgs/"+orgID+"/plugins/"+install.ID, cookie, ""); code != 200 {
		t.Fatalf("uninstall = %d", code)
	}
	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/plugins", cookie, "")
	if list := decode[[]installDTO](t, body); len(list) != 0 {
		t.Errorf("installs after uninstall = %+v, want none", list)
	}
}

// The U4 E2E: marketplace publish → org install → session creation assembles
// the plugin (declarative skill + context merged, active WASM ref forwarded
// with the granted caps) into the SessionOptions the runtime receives —
// plugin-assembly.test.ts scenarios asserted over the fake Runtime.
func TestPublishInstallAssembleIntoSessionE2E(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	wasm := []byte("wasm-bytes")
	b := buildSamplePlugin(t, "acme/active", "1.0.0", "acme", priv, wasm, func(m map[string]any) {
		m["seams"] = []any{"tool_before"}
		m["capabilities"] = map[string]any{
			"network": []any{}, "secrets": []any{}, "kv": true, "permissionsAllow": true,
		}
		m["declarative"] = map[string]any{
			"context": "PLUGIN CONTEXT",
			"skills": []any{map[string]any{
				"name": "review", "description": "review code", "body": "do review",
			}},
			"env": map[string]any{"PLUGIN_VAR": "from-plugin"},
		}
	})
	publishVia(t, ts, cookie, b)

	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/active","version":"1.0.0","grantedCaps":["kv"],"allowPermissions":true}`)
	if code != 201 {
		t.Fatalf("install = %d %s", code, body)
	}

	// Explicit org env — must arrive alongside the plugin's declarative env.
	_, body = request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"App"}`)
	proj := decode[projectDTO](t, body)
	if code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/config/env", cookie,
		`{"key":"EXPLICIT_VAR","value":"explicit","secret":false}`); code != 201 {
		t.Fatalf("env create = %d %s", code, b)
	}

	code, body = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"S"}`)
	if code != 201 {
		t.Fatalf("create session = %d %s", code, body)
	}
	sess := decode[sessionDTO](t, body)

	opens, _ := fake.snapshot()
	if len(opens) != 1 {
		t.Fatalf("opens = %d, want 1", len(opens))
	}
	opts := opens[0]
	// Declarative skill + context merged (plugin-assembly.test.ts:60-87).
	foundSkill := false
	for _, s := range opts.Skills {
		if s.Name == "review" && s.Body == "do review" {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Errorf("skills = %+v, want the plugin's review skill", opts.Skills)
	}
	if !strings.Contains(opts.Context, "PLUGIN CONTEXT") {
		t.Errorf("context = %q, want the plugin context merged", opts.Context)
	}
	// Env: explicit + declarative both present.
	if opts.Env["EXPLICIT_VAR"] != "explicit" || opts.Env["PLUGIN_VAR"] != "from-plugin" {
		t.Errorf("env = %+v", opts.Env)
	}
	// Active ref with wasm digest + granted caps
	// (plugin-assembly.test.ts:89-122).
	if len(opts.Plugins) != 1 {
		t.Fatalf("plugins = %+v, want 1 ref", opts.Plugins)
	}
	ref := opts.Plugins[0]
	if ref.Name != "acme/active" || ref.Version != "1.0.0" ||
		ref.ManifestDigest != b.digest || ref.WasmDigest != artifactDigest(wasm) ||
		len(ref.GrantedCaps) != 1 || ref.GrantedCaps[0] != "kv" || !ref.AllowPermissions {
		t.Errorf("plugin ref = %+v", ref)
	}

	// Resume-on-demand assembles the SAME options (projects.ts:131-139): fail
	// the next input so the runtime "forgot" the session, then submit.
	fake.mu.Lock()
	fake.failNext[sess.ID] = true
	fake.mu.Unlock()
	if code, body := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":"hi"}`); code != 200 {
		t.Fatalf("input after restart = %d %s", code, body)
	}
	opens, _ = fake.snapshot()
	if len(opens) != 2 || opens[1].Resume != sess.ID {
		t.Fatalf("opens = %+v, want a resume", opens)
	}
	resumed := opens[1]
	if len(resumed.Plugins) != 1 || resumed.Plugins[0].Name != "acme/active" {
		t.Errorf("resumed plugins = %+v, want the same assembled ref", resumed.Plugins)
	}
	if resumed.Env["EXPLICIT_VAR"] != "explicit" || !strings.Contains(resumed.Context, "PLUGIN CONTEXT") {
		t.Errorf("resumed options lost the assembled config: env=%+v context=%q", resumed.Env, resumed.Context)
	}

	// Disabled installs are ignored (plugin-assembly.test.ts:124-143).
	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/plugins", cookie, "")
	install := decode[[]installDTO](t, body)[0]
	if code, _ := request(t, ts, "PATCH", "/api/orgs/"+orgID+"/plugins/"+install.ID, cookie, `{"enabled":false}`); code != 200 {
		t.Fatal("disable failed")
	}
	if code, _ := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`); code != 201 {
		t.Fatal("second session failed")
	}
	opens, _ = fake.snapshot()
	if got := opens[len(opens)-1]; len(got.Plugins) != 0 {
		t.Errorf("disabled install still assembled: %+v", got.Plugins)
	}
}

// A project-scope install of the same plugin overrides the org install's
// active ref (plugin-assembly.test.ts:145-202).
func TestProjectPluginOverridesOrgPluginRef(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	v1 := buildSamplePlugin(t, "acme/active", "1.0.0", "acme", priv, []byte("v1-bytes"), nil)
	publishVia(t, ts, cookie, v1)
	v2 := buildSamplePlugin(t, "acme/active", "2.0.0", "acme", priv, []byte("v2-bytes"), nil)
	publishVia(t, ts, cookie, v2)

	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, body)

	if code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/active","version":"1.0.0"}`); code != 201 {
		t.Fatalf("org install = %d %s", code, b)
	}
	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/plugins", cookie,
		`{"name":"acme/active","version":"2.0.0"}`); code != 201 {
		t.Fatalf("project install = %d %s", code, b)
	}

	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`); code != 201 {
		t.Fatalf("session = %d %s", code, b)
	}
	opens, _ := fake.snapshot()
	opts := opens[len(opens)-1]
	if len(opts.Plugins) != 1 || opts.Plugins[0].Version != "2.0.0" || opts.Plugins[0].ManifestDigest != v2.digest {
		t.Errorf("plugins = %+v, want only the project's v2 ref", opts.Plugins)
	}
}

// Explicit config wins over a plugin's declarative skill of the same name
// (plugin-assembly.test.ts:204-245).
func TestExplicitSkillWinsOverPluginDeclarative(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, priv := seedPublisher(t, a, "acme", true)
	publishVia(t, ts, cookie, buildSamplePlugin(t, "acme/skills", "1.0.0", "acme", priv, nil, func(m map[string]any) {
		m["declarative"] = map[string]any{
			"skills": []any{map[string]any{
				"name": "review", "description": "PLUGIN", "body": "plugin body",
			}},
		}
	}))
	if code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/plugins", cookie,
		`{"name":"acme/skills","version":"1.0.0"}`); code != 201 {
		t.Fatalf("install = %d %s", code, b)
	}

	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, body)
	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/config/skills", cookie,
		`{"name":"review","description":"EXPLICIT","body":"explicit body","enabled":true}`); code != 201 {
		t.Fatalf("skill create = %d %s", code, b)
	}

	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`); code != 201 {
		t.Fatalf("session = %d %s", code, b)
	}
	opens, _ := fake.snapshot()
	opts := opens[len(opens)-1]
	var reviews []string
	for _, s := range opts.Skills {
		if s.Name == "review" {
			reviews = append(reviews, s.Description)
		}
	}
	if len(reviews) != 1 || reviews[0] != "EXPLICIT" {
		t.Errorf("review skills = %v, want exactly the EXPLICIT one", reviews)
	}
}

func TestPublisherRegistry(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, _ := loginDev(t, ts)
	pub, _ := testKeypair(t)
	payload, _ := json.Marshal(map[string]any{"name": "acme", "publicKey": pub, "verified": true})
	code, body := request(t, ts, "POST", "/api/marketplace/publishers", cookie, string(payload))
	if code != 201 {
		t.Fatalf("create publisher = %d %s", code, body)
	}
	created := decode[publisherDTO](t, body)
	if created.Name != "acme" || !created.Verified {
		t.Errorf("publisher = %+v", created)
	}
	// Duplicate name → 409; a non-key publicKey → 400.
	if code, _ := request(t, ts, "POST", "/api/marketplace/publishers", cookie, string(payload)); code != 409 {
		t.Errorf("duplicate publisher = %d, want 409", code)
	}
	bad, _ := json.Marshal(map[string]any{"name": "junk", "publicKey": "not-a-key"})
	if code, _ := request(t, ts, "POST", "/api/marketplace/publishers", cookie, string(bad)); code != 400 {
		t.Errorf("bad key = %d, want 400", code)
	}
	code, body = request(t, ts, "GET", "/api/marketplace/publishers", cookie, "")
	if code != 200 {
		t.Fatalf("list publishers = %d", code)
	}
	if list := decode[[]publisherDTO](t, body); len(list) != 1 || list[0].Name != "acme" {
		t.Errorf("publishers = %+v", list)
	}
}
