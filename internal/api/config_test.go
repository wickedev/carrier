package api

// Port of the BFF config CRUD + assembly test scenarios
// (web/apps/bff/src/test/config.test.ts) plus the crypto roundtrip.

import (
	"strings"
	"testing"

	"github.com/wickedev/carrier/internal/server"
)

func TestConfigCryptoRoundtrip(t *testing.T) {
	c := newConfigCrypto("test-secret-key-32-chars-long!!!")
	enc, err := c.Encrypt("super-secret")
	if err != nil {
		t.Fatal(err)
	}
	// Stored format is the BFF's iv:authTag:ciphertext hex triple
	// (crypto.ts:27-40).
	parts := strings.Split(enc, ":")
	if len(parts) != 3 || len(parts[0]) != 24 || len(parts[1]) != 32 {
		t.Fatalf("ciphertext format = %q, want <24-hex-iv>:<32-hex-tag>:<hex>", enc)
	}
	dec, err := c.Decrypt(enc)
	if err != nil || dec != "super-secret" {
		t.Fatalf("decrypt = %q (err %v), want the plaintext back", dec, err)
	}
	// A different key must not decrypt.
	if _, err := newConfigCrypto("some-other-key").Decrypt(enc); err == nil {
		t.Error("wrong key decrypted")
	}
	// Tampered ciphertext fails the GCM tag.
	tampered := parts[0] + ":" + parts[1] + ":" + strings.Repeat("0", len(parts[2]))
	if _, err := c.Decrypt(tampered); err == nil {
		t.Error("tampered ciphertext decrypted")
	}
	if _, err := c.Decrypt("not-three-parts"); err == nil {
		t.Error("malformed ciphertext decrypted")
	}
}

func TestOrgAgentsCRUDWithManagerGating(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	ownerCookie, orgID := loginDev(t, ts)
	memberCookie := seedMemberAccount(t, a, ts, orgID, "member@example.com", "member")

	// member can list (membership) but cannot create (403).
	code, body := request(t, ts, "GET", "/api/orgs/"+orgID+"/config/agents", memberCookie, "")
	if code != 200 || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("member list = %d %s, want 200 []", code, body)
	}
	code, _ = request(t, ts, "POST", "/api/orgs/"+orgID+"/config/agents", memberCookie,
		`{"name":"a","description":"d","prompt":"p","enabled":true}`)
	if code != 403 {
		t.Fatalf("member create = %d, want 403", code)
	}

	// owner creates.
	code, body = request(t, ts, "POST", "/api/orgs/"+orgID+"/config/agents", ownerCookie,
		`{"name":"reviewer","description":"reviews code","prompt":"be a reviewer","model":"claude-sonnet","enabled":true}`)
	if code != 201 {
		t.Fatalf("create = %d %s", code, body)
	}
	agent := decode[map[string]any](t, body)
	if agent["scope"] != "org" || agent["name"] != "reviewer" || agent["model"] != "claude-sonnet" || agent["enabled"] != true {
		t.Errorf("agent = %+v", agent)
	}
	id, _ := agent["id"].(string)
	if id == "" {
		t.Fatal("no id assigned")
	}

	// patch: toggle enabled + change prompt.
	code, body = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/config/agents/"+id, ownerCookie,
		`{"enabled":false,"prompt":"updated"}`)
	if code != 200 {
		t.Fatalf("patch = %d %s", code, body)
	}
	after := decode[map[string]any](t, body)
	if after["enabled"] != false || after["prompt"] != "updated" {
		t.Errorf("patched = %+v", after)
	}

	// delete, then the list is empty again.
	code, body = request(t, ts, "DELETE", "/api/orgs/"+orgID+"/config/agents/"+id, ownerCookie, "")
	if code != 200 || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("delete = %d %s", code, body)
	}
	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/config/agents", ownerCookie, "")
	if strings.TrimSpace(string(body)) != "[]" {
		t.Errorf("final list = %s, want []", body)
	}
}

func TestConfigInvalidCreateBody(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	code, _ := request(t, ts, "POST", "/api/orgs/"+orgID+"/config/agents", cookie,
		`{"description":"missing name"}`)
	if code != 400 {
		t.Fatalf("invalid create = %d, want 400", code)
	}
}

func TestProjectConfigIsolatedFromOrgScope(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, body)

	if code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/config/agents", cookie,
		`{"name":"org-agent","description":"d","prompt":"p","enabled":true}`); code != 201 {
		t.Fatalf("org create = %d %s", code, b)
	}
	code, body := request(t, ts, "POST", "/api/projects/"+proj.ID+"/config/agents", cookie,
		`{"name":"proj-agent","description":"d","prompt":"p","enabled":true}`)
	if code != 201 {
		t.Fatalf("project create = %d %s", code, body)
	}
	projAgent := decode[map[string]any](t, body)
	if projAgent["scope"] != "project" {
		t.Errorf("scope = %v, want project", projAgent["scope"])
	}

	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/config/agents", cookie, "")
	orgList := decode[[]map[string]any](t, body)
	if len(orgList) != 1 || orgList[0]["name"] != "org-agent" {
		t.Errorf("org list = %+v", orgList)
	}
	_, body = request(t, ts, "GET", "/api/projects/"+proj.ID+"/config/agents", cookie, "")
	projList := decode[[]map[string]any](t, body)
	if len(projList) != 1 || projList[0]["name"] != "proj-agent" {
		t.Errorf("project list = %+v", projList)
	}

	// Cross-scope isolation: deleting the project agent via the org route
	// must not touch it — delete is idempotent (config.test.ts:187-199).
	pid, _ := projAgent["id"].(string)
	if code, _ := request(t, ts, "DELETE", "/api/orgs/"+orgID+"/config/agents/"+pid, cookie, ""); code != 200 {
		t.Fatalf("cross delete = %d, want 200 (idempotent)", code)
	}
	_, body = request(t, ts, "GET", "/api/projects/"+proj.ID+"/config/agents", cookie, "")
	if still := decode[[]map[string]any](t, body); len(still) != 1 {
		t.Errorf("project agent gone after cross-scope delete: %+v", still)
	}
}

func TestSecretEnvIsWriteOnlyAndEncryptedAtRest(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)

	// non-secret value is returned as-is.
	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/config/env", cookie,
		`{"key":"PUBLIC","value":"hello","secret":false}`)
	if code != 201 {
		t.Fatalf("plain env = %d %s", code, body)
	}
	plain := decode[map[string]any](t, body)
	if plain["key"] != "PUBLIC" || plain["value"] != "hello" || plain["secret"] != false || plain["hasValue"] != true {
		t.Errorf("plain env = %+v", plain)
	}

	// secret value is write-only.
	code, body = request(t, ts, "POST", "/api/orgs/"+orgID+"/config/env", cookie,
		`{"key":"TOKEN","value":"s3cr3t","secret":true}`)
	if code != 201 {
		t.Fatalf("secret env = %d %s", code, body)
	}
	secret := decode[map[string]any](t, body)
	if secret["value"] != "" || secret["secret"] != true || secret["hasValue"] != true {
		t.Errorf("secret env = %+v", secret)
	}
	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/config/env", cookie, "")
	var tok map[string]any
	for _, e := range decode[[]map[string]any](t, body) {
		if e["key"] == "TOKEN" {
			tok = e
		}
	}
	if tok == nil || tok["value"] != "" || tok["hasValue"] != true {
		t.Errorf("listed secret = %+v, want write-only value", tok)
	}

	// At-rest: the stored value_enc is NOT the plaintext, and decrypts to it.
	var stored string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT value_enc FROM config_env WHERE key = 'TOKEN'`)).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "s3cr3t" || !strings.Contains(stored, ":") {
		t.Errorf("stored secret = %q, want AES-GCM iv:tag:ct", stored)
	}
	if dec, err := a.crypto.Decrypt(stored); err != nil || dec != "s3cr3t" {
		t.Errorf("decrypt stored = %q (err %v)", dec, err)
	}
}

func TestModelParamsDefaultsUpsertAndGating(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	ownerCookie, orgID := loginDev(t, ts)
	memberCookie := seedMemberAccount(t, a, ts, orgID, "member2@example.com", "member")

	// defaults when no row (config.ts:289-295,433).
	code, body := request(t, ts, "GET", "/api/orgs/"+orgID+"/config/model", ownerCookie, "")
	if code != 200 {
		t.Fatalf("model get = %d", code)
	}
	def := decode[modelParamsDTO](t, body)
	if def != (modelParamsDTO{Model: "claude-opus-4-8"}) {
		t.Errorf("defaults = %+v", def)
	}

	// member cannot PUT.
	code, _ = request(t, ts, "PUT", "/api/orgs/"+orgID+"/config/model", memberCookie,
		`{"model":"m","effort":"high","maxSteps":5,"contextBudget":100,"planMode":true}`)
	if code != 403 {
		t.Fatalf("member put = %d, want 403", code)
	}

	// owner upserts twice — the same row updates.
	if code, b := request(t, ts, "PUT", "/api/orgs/"+orgID+"/config/model", ownerCookie,
		`{"model":"claude-x","effort":"high","maxSteps":7,"contextBudget":200,"planMode":true}`); code != 200 {
		t.Fatalf("put1 = %d %s", code, b)
	}
	if code, b := request(t, ts, "PUT", "/api/orgs/"+orgID+"/config/model", ownerCookie,
		`{"model":"claude-y","effort":"low","maxSteps":1,"contextBudget":10,"planMode":false}`); code != 200 {
		t.Fatalf("put2 = %d %s", code, b)
	}
	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/config/model", ownerCookie, "")
	got := decode[modelParamsDTO](t, body)
	if got.Model != "claude-y" || got.Effort != "low" || got.MaxSteps != 1 {
		t.Errorf("model after upserts = %+v", got)
	}
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM config_model_params`).Scan(&n); err != nil || n != 1 {
		t.Errorf("model params rows = %d (err %v), want 1", n, err)
	}

	// invalid effort → 400 (EffortSchema enum).
	if code, _ := request(t, ts, "PUT", "/api/orgs/"+orgID+"/config/model", ownerCookie,
		`{"model":"m","effort":"extreme","maxSteps":0,"contextBudget":0,"planMode":false}`); code != 400 {
		t.Errorf("bad effort = %d, want 400", code)
	}
}

func TestNonMemberCannotReadConfig(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	_, orgID := loginDev(t, ts)
	if _, err := a.provisionLocalAccount("stranger@example.com", "pw", "Stranger"); err != nil {
		t.Fatal(err)
	}
	stranger := cookieNamed(t, devLogin(t, ts, "stranger@example.com", "pw"), SessionCookie)
	code, body := request(t, ts, "GET", "/api/orgs/"+orgID+"/config/agents", stranger, "")
	if code != 404 || !strings.Contains(string(body), "not_found") {
		t.Fatalf("stranger read = %d %s, want 404", code, body)
	}
}

// The BFF's big assembly scenario (config.test.ts:327-495) asserted through
// the fake Runtime: org+project merge (project overrides), disabled excluded,
// context concat org-first, secret decrypt, MCP env resolution, model params
// project-wins, permission rules attached.
func TestAssemblyMergesOrgAndProjectIntoSessionOptions(t *testing.T) {
	_, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"App"}`)
	proj := decode[projectDTO](t, body)

	post := func(path, payload string) {
		t.Helper()
		if code, b := request(t, ts, "POST", path, cookie, payload); code != 201 {
			t.Fatalf("POST %s = %d %s", path, code, b)
		}
	}
	// agents: org "shared" overridden by project "shared"; disabled excluded.
	post("/api/orgs/"+orgID+"/config/agents", `{"name":"shared","description":"org version","prompt":"org","enabled":true}`)
	post("/api/projects/"+proj.ID+"/config/agents", `{"name":"shared","description":"project version","prompt":"project","model":"claude-z","enabled":true}`)
	post("/api/orgs/"+orgID+"/config/agents", `{"name":"disabled-one","description":"x","prompt":"x","enabled":false}`)
	// context docs org-first.
	post("/api/orgs/"+orgID+"/config/context", `{"name":"guide","body":"ORG-CONTEXT","enabled":true}`)
	post("/api/projects/"+proj.ID+"/config/context", `{"name":"proj-guide","body":"PROJECT-CONTEXT","enabled":true}`)
	// a secret env the mcp server references + a plain project var.
	post("/api/orgs/"+orgID+"/config/env", `{"key":"API_KEY","value":"super-secret","secret":true}`)
	post("/api/projects/"+proj.ID+"/config/env", `{"key":"PUBLIC_VAR","value":"plain","secret":false}`)
	post("/api/orgs/"+orgID+"/config/mcp", `{"name":"fetcher","command":"mcp-fetch","args":["--flag"],"envKeys":["API_KEY"],"enabled":true}`)
	// hooks land too.
	post("/api/orgs/"+orgID+"/config/hooks", `{"name":"audit","event":"PreToolUse","command":"echo hi","matcher":"Bash","enabled":true}`)
	// permission rule on the project.
	post("/api/projects/"+proj.ID+"/permissions", `{"action":"bash","pattern":"rm *","effect":"deny"}`)
	// model params: project overrides org.
	put := func(path, payload string) {
		t.Helper()
		if code, b := request(t, ts, "PUT", path, cookie, payload); code != 200 {
			t.Fatalf("PUT %s = %d %s", path, code, b)
		}
	}
	put("/api/orgs/"+orgID+"/config/model", `{"model":"org-model","effort":"low","maxSteps":3,"contextBudget":50,"planMode":false}`)
	put("/api/projects/"+proj.ID+"/config/model", `{"model":"project-model","effort":"high","maxSteps":9,"contextBudget":500,"planMode":true}`)

	code, body := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"s"}`)
	if code != 201 {
		t.Fatalf("create session = %d %s", code, body)
	}
	sess := decode[sessionDTO](t, body)
	// planMode from project model-params propagates to the session row/DTO
	// (config.test.ts:548-549).
	if !sess.PlanMode {
		t.Error("session planMode = false, want true from project model params")
	}

	opens, _ := fake.snapshot()
	opts := opens[len(opens)-1]

	// agents: "shared" is the project override; disabled excluded.
	var shared *string
	for _, s := range opts.Subagents {
		if s.Name == "shared" {
			p := s.Prompt
			shared = &p
			if s.Model != "claude-z" {
				t.Errorf("shared model = %q, want claude-z", s.Model)
			}
		}
		if s.Name == "disabled-one" {
			t.Error("disabled agent assembled")
		}
	}
	if shared == nil || *shared != "project" {
		t.Errorf("shared agent = %v, want the project override", shared)
	}

	// context concatenated org-first.
	if opts.Context != "ORG-CONTEXT\n\nPROJECT-CONTEXT" {
		t.Errorf("context = %q", opts.Context)
	}

	// env: secret decrypted, plaintext as-is.
	if opts.Env["API_KEY"] != "super-secret" || opts.Env["PUBLIC_VAR"] != "plain" {
		t.Errorf("env = %+v", opts.Env)
	}

	// mcp env resolved from the merged decrypted env (config.test.ts:477-482).
	if len(opts.MCPServers) != 1 {
		t.Fatalf("mcpServers = %+v", opts.MCPServers)
	}
	srv := opts.MCPServers[0]
	if srv.Name != "fetcher" || srv.Command != "mcp-fetch" ||
		len(srv.Args) != 1 || srv.Args[0] != "--flag" || srv.Env["API_KEY"] != "super-secret" {
		t.Errorf("mcp server = %+v", srv)
	}

	// hooks attached.
	if len(opts.Hooks) != 1 || opts.Hooks[0].Event != "PreToolUse" || opts.Hooks[0].Matcher != "Bash" {
		t.Errorf("hooks = %+v", opts.Hooks)
	}

	// model params: project wins (config.test.ts:485-491).
	if opts.Model != "project-model" || opts.Effort != "high" || opts.MaxSteps != 9 || opts.ContextBudget != 500 || !opts.PlanMode {
		t.Errorf("model params = model:%s effort:%s maxSteps:%d budget:%d plan:%v",
			opts.Model, opts.Effort, opts.MaxSteps, opts.ContextBudget, opts.PlanMode)
	}

	// permission rules attached.
	want := server.PermissionSpec{Action: "bash", Pattern: "rm *", Effect: "deny"}
	if len(opts.Permissions) != 1 || opts.Permissions[0] != want {
		t.Errorf("permissions = %+v, want [%+v]", opts.Permissions, want)
	}
}

// Toggling the secret flag WITHOUT sending a value must re-code the stored
// value to match the new flag — otherwise plaintext gets marked secret (and
// fed to Decrypt) or ciphertext gets exposed as the plain value. Codex review
// caught the original port (and the BFF, config.ts:378-386) desyncing here.
func TestEnvSecretToggleWithoutValueRecodesStored(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)

	// plain → secret: stored value must become ciphertext that decrypts back.
	code, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/config/env", cookie,
		`{"key":"FLIP","value":"keep-me","secret":false}`)
	if code != 201 {
		t.Fatalf("create = %d %s", code, body)
	}
	id := decode[map[string]any](t, body)["id"].(string)

	code, body = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/config/env/"+id, cookie,
		`{"secret":true}`)
	if code != 200 {
		t.Fatalf("patch secret=true = %d %s", code, body)
	}
	dto := decode[map[string]any](t, body)
	if dto["value"] != "" || dto["secret"] != true || dto["hasValue"] != true {
		t.Errorf("after plain→secret: %+v", dto)
	}
	var stored string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT value_enc FROM config_env WHERE id = ?`), id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "keep-me" {
		t.Fatal("stored value still plaintext after secret=true")
	}
	if dec, err := a.crypto.Decrypt(stored); err != nil || dec != "keep-me" {
		t.Fatalf("stored value does not decrypt to original: %q %v", dec, err)
	}

	// secret → plain: stored value must become the original plaintext again.
	code, body = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/config/env/"+id, cookie,
		`{"secret":false}`)
	if code != 200 {
		t.Fatalf("patch secret=false = %d %s", code, body)
	}
	dto = decode[map[string]any](t, body)
	if dto["value"] != "keep-me" || dto["secret"] != false {
		t.Errorf("after secret→plain: %+v", dto)
	}
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT value_enc FROM config_env WHERE id = ?`), id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "keep-me" {
		t.Fatalf("stored = %q, want plaintext keep-me", stored)
	}

	// no-op PATCH (same flag, no value) leaves the stored value untouched.
	if code, body = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/config/env/"+id, cookie,
		`{"secret":false}`); code != 200 {
		t.Fatalf("noop patch = %d %s", code, body)
	}
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT value_enc FROM config_env WHERE id = ?`), id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "keep-me" {
		t.Fatalf("noop patch changed stored value: %q", stored)
	}
}

// Rows already desynced by the pre-fix bug must be healed, not bricked, by a
// flag flip: whether the stored form is encrypted is decided by decryptability
// under our key, not by the (possibly wrong) current flag.
func TestEnvSecretToggleHealsCorruptedRows(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)

	seed := func(key, storedValue string, secretFlag int) string {
		t.Helper()
		id := newID()
		if _, err := a.db.Exec(a.db.Rebind(
			`INSERT INTO config_env (id, scope, owner_id, key, value_enc, secret)
			 VALUES (?, 'org', ?, ?, ?, ?)`),
			id, orgID, key, storedValue, secretFlag); err != nil {
			t.Fatal(err)
		}
		return id
	}
	storedOf := func(id string) string {
		t.Helper()
		var s string
		if err := a.db.QueryRow(a.db.Rebind(
			`SELECT value_enc FROM config_env WHERE id = ?`), id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Corruption A: plaintext stored but flagged secret (old toggle path).
	// secret→plain must NOT 500 on the failed decrypt — pass through.
	idA := seed("CORRUPT_A", "im-plaintext", 1)
	code, body := request(t, ts, "PATCH", "/api/orgs/"+orgID+"/config/env/"+idA, cookie,
		`{"secret":false}`)
	if code != 200 {
		t.Fatalf("heal A = %d %s, want 200", code, body)
	}
	if got := storedOf(idA); got != "im-plaintext" {
		t.Fatalf("heal A stored = %q, want passthrough plaintext", got)
	}

	// Corruption B: ciphertext stored but flagged plain. plain→secret must NOT
	// double-encrypt — flag flip only.
	enc, err := a.crypto.Encrypt("real-secret")
	if err != nil {
		t.Fatal(err)
	}
	idB := seed("CORRUPT_B", enc, 0)
	code, body = request(t, ts, "PATCH", "/api/orgs/"+orgID+"/config/env/"+idB, cookie,
		`{"secret":true}`)
	if code != 200 {
		t.Fatalf("heal B = %d %s, want 200", code, body)
	}
	if dec, err := a.crypto.Decrypt(storedOf(idB)); err != nil || dec != "real-secret" {
		t.Fatalf("heal B stored decrypts to %q (%v), want real-secret (no double encryption)", dec, err)
	}
}
