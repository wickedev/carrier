package api

// /v1/runs program API tests (plan 03 Phase 4): api-key bearer auth (valid /
// missing / invalid / revoked / wrong-scope), run creation with
// trigger_source=api, and status/history polling.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wickedev/carrier/internal/cp"
)

// seedAPIKey inserts an api key for orgID with the given scopes and returns its
// id + the plaintext token (which only exists here — the store keeps the hash).
func seedAPIKey(t *testing.T, a *API, orgID string, scopes ...string) (id, token string) {
	t.Helper()
	token = newRawKey()
	sj, _ := json.Marshal(scopes)
	id = newID()
	if err := a.db.CreateAPIKey(context.Background(), cp.APIKey{
		ID: id, OrgID: orgID, Name: "test-key", KeyHash: hashAPIKey(token), ScopesJSON: string(sj),
	}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	return id, token
}

// programServer mounts the /v1/runs handler over the SAME API as the /api
// control plane, so runs created here are visible to both.
func programServer(t *testing.T, a *API) *httptest.Server {
	t.Helper()
	ps := httptest.NewServer(a.ProgramHandler())
	t.Cleanup(ps.Close)
	return ps
}

// bearerRequest performs one JSON request with an Authorization: Bearer header.
func bearerRequest(t *testing.T, ps *httptest.Server, method, path, token, body string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ps.URL+path, rd)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestProgramRunCreateAndPoll(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Web"}`)
	proj := decode[projectDTO](t, b)

	ps := programServer(t, a)
	_, token := seedAPIKey(t, a, orgID, "runs:write", "runs:read")

	before := fake.openCount()
	code, body := bearerRequest(t, ps, "POST", "/v1/runs", token,
		`{"project":"`+proj.ID+`","prompt":"fix the bug","model":"m-1","maxTurns":5}`)
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/runs = %d %s, want 201", code, body)
	}
	run := decode[runDTO](t, body)
	if run.TriggerSource != cp.TriggerAPI {
		t.Errorf("trigger_source = %q, want api", run.TriggerSource)
	}
	if run.Status != cp.RunRunning || run.SessionID == nil {
		t.Errorf("run = %+v, want running with a session", run)
	}
	if got := fake.openCount(); got != before+1 {
		t.Errorf("opens = %d, want %d (one run opened)", got, before+1)
	}
	// The prompt was submitted; the model override reached the runtime.
	opens, inputs := fake.snapshot()
	last := opens[len(opens)-1]
	if last.Model != "m-1" || last.MaxSteps != 5 {
		t.Errorf("opts = model %q maxSteps %d, want m-1/5", last.Model, last.MaxSteps)
	}
	if len(inputs) == 0 || inputs[len(inputs)-1].Text != "fix the bug" {
		t.Errorf("submitted turns = %+v, want the prompt", inputs)
	}

	// GET status.
	code, body = bearerRequest(t, ps, "GET", "/v1/runs/"+run.ID, token, "")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/runs/{id} = %d %s, want 200", code, body)
	}
	if got := decode[runDTO](t, body); got.ID != run.ID {
		t.Errorf("polled run id = %q, want %q", got.ID, run.ID)
	}

	// GET history (?project=).
	code, body = bearerRequest(t, ps, "GET", "/v1/runs?project="+proj.ID, token, "")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/runs?project = %d %s, want 200", code, body)
	}
	if list := decode[[]runDTO](t, body); len(list) != 1 || list[0].ID != run.ID {
		t.Errorf("history = %+v, want [%s]", list, run.ID)
	}
	_ = ctx
}

func TestProgramRunAuthFailures(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Web"}`)
	proj := decode[projectDTO](t, b)
	ps := programServer(t, a)
	valid := `{"project":"` + proj.ID + `","prompt":"x"}`

	// Missing bearer → 401.
	if code, _ := bearerRequest(t, ps, "POST", "/v1/runs", "", valid); code != http.StatusUnauthorized {
		t.Errorf("no bearer = %d, want 401", code)
	}
	// Invalid (unknown) key → 401.
	if code, _ := bearerRequest(t, ps, "POST", "/v1/runs", "ck_deadbeef", valid); code != http.StatusUnauthorized {
		t.Errorf("unknown key = %d, want 401", code)
	}
	// Revoked key → 401.
	revID, revTok := seedAPIKey(t, a, orgID, "runs:write")
	if err := a.db.RevokeAPIKey(context.Background(), revID); err != nil {
		t.Fatal(err)
	}
	if code, _ := bearerRequest(t, ps, "POST", "/v1/runs", revTok, valid); code != http.StatusUnauthorized {
		t.Errorf("revoked key = %d, want 401", code)
	}
	// Wrong scope: a read-only key POSTing → 403.
	_, readTok := seedAPIKey(t, a, orgID, "runs:read")
	if code, _ := bearerRequest(t, ps, "POST", "/v1/runs", readTok, valid); code != http.StatusForbidden {
		t.Errorf("read-only key POST = %d, want 403", code)
	}
	// A write key reading history → 403 (runs:read required).
	_, writeTok := seedAPIKey(t, a, orgID, "runs:write")
	if code, _ := bearerRequest(t, ps, "GET", "/v1/runs?project="+proj.ID, writeTok, ""); code != http.StatusForbidden {
		t.Errorf("write-only key GET = %d, want 403", code)
	}
}

// TestProgramRunCrossOrgIsolation confirms a key cannot trigger a run in a
// project of another org (404, not a leak).
func TestProgramRunCrossOrgIsolation(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Web"}`)
	proj := decode[projectDTO](t, b)
	ps := programServer(t, a)

	// A key for a DIFFERENT org.
	_, token := seedAPIKey(t, a, "some-other-org", "runs:write")
	code, _ := bearerRequest(t, ps, "POST", "/v1/runs", token,
		`{"project":"`+proj.ID+`","prompt":"x"}`)
	if code != http.StatusNotFound {
		t.Errorf("cross-org run = %d, want 404", code)
	}
}
