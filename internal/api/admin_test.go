package api

// Admin route tests (plan 03 Phase 4): automations / sources / keys CRUD with
// the manager gate (non-manager 403, non-member 404), source create returning
// the endpoint URL + secret once, secret rotation, delivery log, and dry-run
// counts against seeded deliveries.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/wickedev/carrier/internal/cp"
)

// ── automations CRUD ──────────────────────────────────────────────────────────

func TestAdminAutomationCRUD(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Web"}`)
	proj := decode[projectDTO](t, b)

	// Create with valid trigger + playbook JSON.
	createBody := `{"projectId":"` + proj.ID + `","name":"Auto Fix","policy":"gate_pr",` +
		`"trigger":{"source":"github","event":"issues.labeled","filters":[{"key":"label.name","op":"=","value":"agent-fix"}]},` +
		`"playbook":{"prompt":"fix {{issue.title}}"}}`
	code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/automations", cookie, createBody)
	if code != http.StatusCreated {
		t.Fatalf("create automation = %d %s, want 201", code, b)
	}
	au := decode[automationDTO](t, b)
	if au.Name != "Auto Fix" || au.Policy != "gate_pr" || au.Enabled {
		t.Errorf("automation = %+v, want Auto Fix/gate_pr/disabled", au)
	}

	// List.
	code, b = request(t, ts, "GET", "/api/orgs/"+orgID+"/automations", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, b)
	}
	if list := decode[[]automationDTO](t, b); len(list) != 1 || list[0].ID != au.ID {
		t.Errorf("list = %+v, want [%s]", list, au.ID)
	}

	// Enable → enabled true.
	code, b = request(t, ts, "POST", "/api/automations/"+au.ID+"/enable", cookie, "")
	if code != http.StatusOK || !decode[automationDTO](t, b).Enabled {
		t.Fatalf("enable = %d %s, want enabled", code, b)
	}

	// Patch the name.
	code, b = request(t, ts, "PATCH", "/api/automations/"+au.ID, cookie, `{"name":"Renamed"}`)
	if code != http.StatusOK || decode[automationDTO](t, b).Name != "Renamed" {
		t.Fatalf("patch = %d %s, want Renamed", code, b)
	}

	// Invalid trigger JSON on write → 400.
	if code, _ := request(t, ts, "POST", "/api/orgs/"+orgID+"/automations", cookie,
		`{"projectId":"`+proj.ID+`","name":"Bad","trigger":"not-an-object"}`); code != http.StatusBadRequest {
		t.Errorf("invalid trigger = %d, want 400", code)
	}

	// Delete.
	code, _ = request(t, ts, "DELETE", "/api/automations/"+au.ID, cookie, "")
	if code != http.StatusOK {
		t.Fatalf("delete = %d", code)
	}
	if code, _ := request(t, ts, "GET", "/api/automations/"+au.ID, cookie, ""); code != http.StatusNotFound {
		t.Errorf("get after delete = %d, want 404", code)
	}
}

// TestAdminManagerGate: a plain member of a shared org gets 403 on a mutation;
// a non-member gets 404 on read.
func TestAdminManagerGate(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	loginDev(t, ts)

	if _, err := a.provisionLocalAccount("member@example.com", "pw", "Member"); err != nil {
		t.Fatal(err)
	}
	member := cookieNamed(t, devLogin(t, ts, "member@example.com", "pw"), SessionCookie)
	_, me := getMe(t, ts, member)
	memberID := me.Account.ID

	// A shared org owned by dev, with the second account as a plain member.
	sharedID := newID()
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO org (id, kind, slug, name, owner_account_id, created_at) VALUES (?, 'org', 'shared', 'Shared', ?, ?)`),
		sharedID, "dev-owner", nowFn()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, 'member')`),
		memberID, sharedID); err != nil {
		t.Fatal(err)
	}

	// Plain member creating an automation → 403 forbidden.
	body := `{"projectId":"p","name":"x"}`
	if code, b := request(t, ts, "POST", "/api/orgs/"+sharedID+"/automations", member, body); code != http.StatusForbidden || !strings.Contains(string(b), "forbidden") {
		t.Errorf("member create = %d %s, want 403 forbidden", code, b)
	}

	// A THIRD account, not a member of the shared org at all → 404 on read.
	if _, err := a.provisionLocalAccount("outsider@example.com", "pw", "Out"); err != nil {
		t.Fatal(err)
	}
	outsider := cookieNamed(t, devLogin(t, ts, "outsider@example.com", "pw"), SessionCookie)
	if code, b := request(t, ts, "GET", "/api/orgs/"+sharedID+"/automations", outsider, ""); code != http.StatusNotFound || !strings.Contains(string(b), "not_found") {
		t.Errorf("non-member list = %d %s, want 404 not_found", code, b)
	}
}

// ── sources ───────────────────────────────────────────────────────────────────

func TestAdminSourceCreateRotateDelete(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()

	// Create → endpoint URL + secret returned ONCE.
	code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/sources", cookie, `{"provider":"github"}`)
	if code != http.StatusCreated {
		t.Fatalf("create source = %d %s, want 201", code, b)
	}
	var created struct {
		sourceDTO
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(b, &created); err != nil {
		t.Fatal(err)
	}
	if created.Secret == "" {
		t.Error("create source did not return the signing secret")
	}
	wantURL := "/v1/webhooks/github/" + created.ID
	if created.EndpointURL != wantURL {
		t.Errorf("endpointUrl = %q, want %q", created.EndpointURL, wantURL)
	}
	// The stored secret decrypts back to what was returned (encrypted at rest).
	src, _, _ := a.db.GetWebhookSource(ctx, created.ID)
	if dec, err := a.crypto.Decrypt(src.SigningSecretEnc); err != nil || dec != created.Secret {
		t.Errorf("stored secret = %q (err %v), want the returned secret", dec, err)
	}

	// List never carries the secret.
	code, b = request(t, ts, "GET", "/api/orgs/"+orgID+"/sources", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("list sources = %d %s", code, b)
	}
	if strings.Contains(string(b), created.Secret) {
		t.Error("list sources leaked the signing secret")
	}

	// Rotate → a NEW secret; the stored ciphertext changes.
	oldEnc := src.SigningSecretEnc
	code, b = request(t, ts, "POST", "/api/sources/"+created.ID+"/rotate", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("rotate = %d %s", code, b)
	}
	rotated := decode[map[string]string](t, b)
	if rotated["secret"] == "" || rotated["secret"] == created.Secret {
		t.Errorf("rotate secret = %q, want a new secret different from %q", rotated["secret"], created.Secret)
	}
	src2, _, _ := a.db.GetWebhookSource(ctx, created.ID)
	if src2.SigningSecretEnc == oldEnc {
		t.Error("rotate did not change the stored secret")
	}
	if dec, err := a.crypto.Decrypt(src2.SigningSecretEnc); err != nil || dec != rotated["secret"] {
		t.Errorf("rotated stored secret = %q (err %v), want the new secret", dec, err)
	}

	// Delete.
	if code, _ := request(t, ts, "DELETE", "/api/sources/"+created.ID, cookie, ""); code != http.StatusOK {
		t.Fatalf("delete source = %d", code)
	}
	if _, ok, _ := a.db.GetWebhookSource(ctx, created.ID); ok {
		t.Error("source still present after delete")
	}
}

// ── deliveries log + dry-run ──────────────────────────────────────────────────

func TestAdminDeliveriesAndDryRun(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()

	src := seedWebhookSource(t, a, orgID, "")

	// Seed three verified deliveries: two labeled agent-fix (would fire), one
	// labeled other (filter drop), plus a non-matching event.
	mk := func(ext, payload, event string) {
		e := ext
		if err := a.db.CreateDelivery(ctx, cp.Delivery{
			ID: newID(), SourceID: src, Provider: "github",
			SignatureOK: true, EventType: event, ExternalID: &e, PayloadJSON: payload,
		}); err != nil {
			t.Fatalf("seed delivery: %v", err)
		}
	}
	mk("d1", `{"action":"labeled","issue":{"number":1,"title":"A"},"label":{"name":"agent-fix"}}`, "issues")
	mk("d2", `{"action":"labeled","issue":{"number":2,"title":"B"},"label":{"name":"other"}}`, "issues")
	mk("d3", `{"action":"labeled","issue":{"number":3,"title":"C"},"label":{"name":"agent-fix"}}`, "issues")

	// Deliveries log lists all three.
	code, b := request(t, ts, "GET", "/api/sources/"+src+"/deliveries", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("deliveries = %d %s", code, b)
	}
	if list := decode[[]deliveryDTO](t, b); len(list) != 3 {
		t.Errorf("deliveries = %d, want 3", len(list))
	}

	// Dry-run: label==agent-fix filter → 2 would fire, 1 filter-dropped, 3 received.
	dryBody := `{"sourceId":"` + src + `","trigger":{"source":"github","event":"issues.labeled","filters":[{"key":"label.name","op":"=","value":"agent-fix"}]}}`
	code, b = request(t, ts, "POST", "/api/automations/dry-run", cookie, dryBody)
	if code != http.StatusOK {
		t.Fatalf("dry-run = %d %s", code, b)
	}
	resp := decode[dryRunResponse](t, b)
	if resp.Received != 3 || resp.WouldFire != 2 || resp.FilterDropped != 1 {
		t.Errorf("dry-run = %+v, want received=3 wouldFire=2 filterDropped=1", resp)
	}
	if resp.LatestMatch == nil || resp.LatestMatch.ExternalID == nil || *resp.LatestMatch.ExternalID != "d3" {
		t.Errorf("latestMatch = %+v, want the newest firing delivery d3", resp.LatestMatch)
	}
}

// ── api keys ──────────────────────────────────────────────────────────────────

func TestAdminAPIKeyCRUD(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()

	// Create → the raw key is returned ONCE; only its hash is stored.
	code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/keys", cookie, `{"name":"ci","scopes":["runs:write","runs:read"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create key = %d %s, want 201", code, b)
	}
	var created struct {
		apiKeyDTO
		Key string `json:"key"`
	}
	if err := json.Unmarshal(b, &created); err != nil {
		t.Fatal(err)
	}
	if created.Key == "" || !strings.HasPrefix(created.Key, "ck_") {
		t.Errorf("returned key = %q, want a ck_ prefixed token", created.Key)
	}
	// Stored row holds the HASH, not the plaintext.
	stored, ok, _ := a.db.GetAPIKeyByHash(ctx, hashAPIKey(created.Key))
	if !ok || stored.ID != created.ID {
		t.Fatalf("key not stored by hash")
	}

	// Invalid scope → 400.
	if code, _ := request(t, ts, "POST", "/api/orgs/"+orgID+"/keys", cookie, `{"name":"x","scopes":["bogus"]}`); code != http.StatusBadRequest {
		t.Errorf("invalid scope = %d, want 400", code)
	}

	// List never carries the key or its hash.
	code, b = request(t, ts, "GET", "/api/orgs/"+orgID+"/keys", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("list keys = %d %s", code, b)
	}
	if strings.Contains(string(b), created.Key) || strings.Contains(string(b), stored.KeyHash) {
		t.Error("list keys leaked the key or its hash")
	}
	if list := decode[[]apiKeyDTO](t, b); len(list) != 1 || list[0].ID != created.ID {
		t.Errorf("list = %+v, want [%s]", list, created.ID)
	}

	// Revoke → the key row carries revoked_at.
	if code, _ := request(t, ts, "DELETE", "/api/keys/"+created.ID, cookie, ""); code != http.StatusOK {
		t.Fatalf("revoke key = %d", code)
	}
	after, _, _ := a.db.GetAPIKeyByHash(ctx, hashAPIKey(created.Key))
	if after.RevokedAt == nil {
		t.Error("key not revoked")
	}
}
