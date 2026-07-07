package api

// Phase U3 route tests: the org/project/session/run control plane over a FAKE
// runtime (no engine), exercising the BFF-ported semantics end to end —
// including the resume-on-demand path that replaced ensureCarrierSession.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/server"
)

// ── fake runtime ─────────────────────────────────────────────────────────────

type submittedInput struct {
	Sid, Text string
	Steer     bool
	Turn      server.TurnOptions
}

type approvalCall struct {
	Sid, ReqID string
	Allow      bool
}

type answerCall struct {
	Sid, ReqID, Answer string
}

// fakeRuntime records calls. Open mints "rt-sid-N" for creates and adopts the
// Resume id for resumes (like the real Server.Open). failNextInput makes the
// next SubmitInput for a sid return ErrUnknownSession — the "runtime
// restarted and forgot the session" condition that triggers resume-on-demand.
type fakeRuntime struct {
	mu         sync.Mutex
	opens      []server.SessionOptions
	tenants    []string
	inputs     []submittedInput
	interrupts []string
	approvals  []approvalCall
	answers    []answerCall
	failNext   map[string]bool
	// failSubmitAll makes every SubmitTurn fail regardless of sid — for run
	// paths that mint the sid internally (automation/cron), where the caller
	// can't pre-seed failNext.
	failSubmitAll bool
	// liveReqs marks reqIds with a pending approval/question; resolving any
	// other id returns server.ErrUnknownRequest. A sid absent from liveHITL
	// returns server.ErrUnknownSession.
	liveHITL map[string]map[string]bool
	onEnd    func(sid string)
	n        int
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{failNext: make(map[string]bool), liveHITL: make(map[string]map[string]bool)}
}

func (f *fakeRuntime) Open(_ context.Context, tenant string, opts server.SessionOptions) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens = append(f.opens, opts)
	f.tenants = append(f.tenants, tenant)
	if opts.Resume != "" {
		return opts.Resume, nil
	}
	f.n++
	return fmt.Sprintf("rt-sid-%d", f.n), nil
}

func (f *fakeRuntime) SubmitTurn(_ context.Context, sid, text string, steer bool, turn server.TurnOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSubmitAll {
		return server.ErrUnknownSession
	}
	if f.failNext[sid] {
		delete(f.failNext, sid)
		return server.ErrUnknownSession
	}
	f.inputs = append(f.inputs, submittedInput{Sid: sid, Text: text, Steer: steer, Turn: turn})
	return nil
}

func (f *fakeRuntime) Interrupt(_ context.Context, sid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext[sid] {
		delete(f.failNext, sid)
		return server.ErrUnknownSession
	}
	f.interrupts = append(f.interrupts, sid)
	return nil
}

func (f *fakeRuntime) ResolveApproval(sid, reqID string, allow bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	reqs, live := f.liveHITL[sid]
	if !live {
		return server.ErrUnknownSession
	}
	if !reqs[reqID] {
		return server.ErrUnknownRequest
	}
	f.approvals = append(f.approvals, approvalCall{Sid: sid, ReqID: reqID, Allow: allow})
	return nil
}

func (f *fakeRuntime) AnswerQuestion(sid, reqID, answer string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	reqs, live := f.liveHITL[sid]
	if !live {
		return server.ErrUnknownSession
	}
	if !reqs[reqID] {
		return server.ErrUnknownRequest
	}
	f.answers = append(f.answers, answerCall{Sid: sid, ReqID: reqID, Answer: answer})
	return nil
}

// pendHITL marks a reqId pending for sid, so Resolve/Answer succeed once.
func (f *fakeRuntime) pendHITL(sid, reqID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liveHITL[sid] == nil {
		f.liveHITL[sid] = make(map[string]bool)
	}
	f.liveHITL[sid][reqID] = true
}

func (f *fakeRuntime) ServeSessionEvents(w http.ResponseWriter, _ *http.Request, sid string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "data: {\"seq\":1,\"kind\":\"text\",\"text\":\"fake event for %s\"}\n\n", sid)
}

func (f *fakeRuntime) SetOnSessionEnd(fn func(sid string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onEnd = fn
}

func (f *fakeRuntime) endSession(t *testing.T, sid string) {
	t.Helper()
	f.mu.Lock()
	fn := f.onEnd
	f.mu.Unlock()
	if fn == nil {
		t.Fatal("AttachRuntime did not register the session-end hook")
	}
	fn(sid)
}

func (f *fakeRuntime) snapshot() ([]server.SessionOptions, []submittedInput) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]server.SessionOptions(nil), f.opens...), append([]submittedInput(nil), f.inputs...)
}

func (f *fakeRuntime) tenantAt(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tenants[i]
}

func (f *fakeRuntime) openCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.opens)
}

func (f *fakeRuntime) interruptSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.interrupts...)
}

// ── harness ──────────────────────────────────────────────────────────────────

// newControlPlane is newTestAPI plus the U3/U4 wiring: a fake runtime, a
// t.TempDir()-rooted workspace attached under tenant "default", and a
// t.TempDir()-rooted plugin artifact store.
func newControlPlane(t *testing.T) (*API, *httptest.Server, *fakeRuntime, string) {
	t.Helper()
	cfg := devConfig()
	cfg.PluginArtifactsRoot = filepath.Join(t.TempDir(), "plugin-artifacts")
	a, ts := newTestAPI(t, cfg)
	fake := newFakeRuntime()
	root := t.TempDir()
	a.AttachRuntime(fake, &cp.Workspace{Root: root}, "default")
	return a, ts, fake, root
}

// request performs one JSON request with an optional session cookie and
// returns (status, body).
func request(t *testing.T, ts *httptest.Server, method, path string, cookie *http.Cookie, body string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, rd)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s read body: %v", method, path, err)
	}
	return resp.StatusCode, b
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %q: %v", b, err)
	}
	return v
}

// loginDev logs the seeded dev user in and returns the session cookie plus
// the personal org id.
func loginDev(t *testing.T, ts *httptest.Server) (*http.Cookie, string) {
	t.Helper()
	resp := devLogin(t, ts, "dev@example.com", "pw")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dev login = %d", resp.StatusCode)
	}
	cookie := cookieNamed(t, resp, SessionCookie)
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	_, me := getMe(t, ts, cookie)
	if len(me.Orgs) != 1 {
		t.Fatalf("orgs = %+v, want the personal org", me.Orgs)
	}
	return cookie, me.Orgs[0].ID
}

// ── the full happy path ──────────────────────────────────────────────────────

func TestControlPlaneEndToEnd(t *testing.T) {
	a, ts, fake, root := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()

	// Org detail + members (orgs.ts:63-89 semantics).
	if code, b := request(t, ts, "GET", "/api/orgs/"+orgID, cookie, ""); code != 200 {
		t.Fatalf("get org = %d %s", code, b)
	} else if o := decode[Org](t, b); o.Kind != "personal" || o.Role != "owner" {
		t.Errorf("org = %+v, want personal/owner", o)
	}
	code, b := request(t, ts, "GET", "/api/orgs/"+orgID+"/members", cookie, "")
	if code != 200 {
		t.Fatalf("members = %d %s", code, b)
	}
	if members := decode[[]memberDTO](t, b); len(members) != 1 || members[0].Login != "dev" || members[0].Role != "owner" {
		t.Errorf("members = %+v, want [dev owner]", members)
	}

	// Create project → 201, base provisioned as a git-init repo.
	code, b = request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"My App"}`)
	if code != 201 {
		t.Fatalf("create project = %d %s", code, b)
	}
	proj := decode[projectDTO](t, b)
	if !strings.HasPrefix(proj.Slug, "my-app-") || len(proj.Slug) != len("my-app-")+8 {
		t.Errorf("slug = %q, want my-app-<8 chars>", proj.Slug)
	}
	if proj.Repo != nil || proj.Archived {
		t.Errorf("project = %+v, want unbound and unarchived", proj)
	}
	base := filepath.Join(root, "projects", proj.ID, "base")
	if _, err := os.Stat(filepath.Join(base, ".git")); err != nil {
		t.Errorf("base not provisioned as a git repo: %v", err)
	}

	// List + detail.
	if code, b := request(t, ts, "GET", "/api/orgs/"+orgID+"/projects", cookie, ""); code != 200 {
		t.Fatalf("list projects = %d %s", code, b)
	} else if list := decode[[]projectDTO](t, b); len(list) != 1 || list[0].ID != proj.ID {
		t.Errorf("project list = %+v", list)
	}
	if code, _ := request(t, ts, "GET", "/api/projects/"+proj.ID, cookie, ""); code != 200 {
		t.Fatalf("get project = %d", code)
	}

	// Create session → 201; row id == runtime sid; fork on disk; run running.
	code, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"First"}`)
	if code != 201 {
		t.Fatalf("create session = %d %s", code, b)
	}
	sess := decode[sessionDTO](t, b)
	if sess.ID != "rt-sid-1" {
		t.Errorf("session id = %q, want the runtime sid rt-sid-1", sess.ID)
	}
	if sess.Status != "running" || sess.Title != "First" {
		t.Errorf("session = %+v, want running/First", sess)
	}
	var wcPath string
	if err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT working_copy_path FROM session WHERE id = ?`), sess.ID).Scan(&wcPath); err != nil {
		t.Fatalf("session row missing: %v", err)
	}
	if !strings.HasPrefix(wcPath, filepath.Join(root, "projects", proj.ID, "wc")) {
		t.Errorf("working copy %q not under the project wc dir", wcPath)
	}
	if _, err := os.Stat(filepath.Join(wcPath, ".git")); err != nil {
		t.Errorf("fork not on disk: %v", err)
	}
	opens, _ := fake.snapshot()
	if len(opens) != 1 || opens[0].Cwd != wcPath || opens[0].Resume != "" {
		t.Errorf("runtime opens = %+v, want one create with cwd=%q", opens, wcPath)
	}
	if got := fake.tenantAt(0); got != "default" {
		t.Errorf("open tenant = %q, want default", got)
	}
	// The unified id is the sid: carrier_session_id must stay untouched.
	var cid *string
	if err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT carrier_session_id FROM session WHERE id = ?`), sess.ID).Scan(&cid); err != nil || cid != nil {
		t.Errorf("carrier_session_id = %v (err %v), want NULL — the column is dead", cid, err)
	}

	code, b = request(t, ts, "GET", "/api/projects/"+proj.ID+"/runs", cookie, "")
	if code != 200 {
		t.Fatalf("list runs = %d %s", code, b)
	}
	runs := decode[[]runDTO](t, b)
	if len(runs) != 1 || runs[0].Status != "running" || runs[0].SessionID == nil || *runs[0].SessionID != sess.ID {
		t.Fatalf("runs = %+v, want one running run for %s", runs, sess.ID)
	}
	if runs[0].TriggerSource != "manual" || runs[0].StartedAt == nil {
		t.Errorf("run = %+v, want manual trigger with started_at", runs[0])
	}
	runID := runs[0].ID

	// Status filter.
	if code, b := request(t, ts, "GET", "/api/projects/"+proj.ID+"/runs?status=succeeded", cookie, ""); code != 200 {
		t.Fatalf("filtered runs = %d", code)
	} else if list := decode[[]runDTO](t, b); len(list) != 0 {
		t.Errorf("succeeded runs = %+v, want none yet", list)
	}

	// Session listing.
	if code, b := request(t, ts, "GET", "/api/projects/"+proj.ID+"/sessions", cookie, ""); code != 200 {
		t.Fatalf("list sessions = %d", code)
	} else if list := decode[[]sessionDTO](t, b); len(list) != 1 || list[0].ID != sess.ID {
		t.Errorf("session list = %+v", list)
	}

	// Input, happy path.
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":"hello"}`); code != 200 {
		t.Fatalf("input = %d %s", code, b)
	}
	if _, inputs := fake.snapshot(); len(inputs) != 1 || inputs[0] != (submittedInput{Sid: sess.ID, Text: "hello"}) {
		t.Errorf("inputs = %+v", inputs)
	}

	// Input after a fake runtime "restart": ErrUnknownSession → resume-on-
	// demand (Open with Resume==sid over the same working copy) → retried.
	fake.mu.Lock()
	fake.failNext[sess.ID] = true
	fake.mu.Unlock()
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":"again","steer":true}`); code != 200 {
		t.Fatalf("input after restart = %d %s", code, b)
	}
	opens, inputs := fake.snapshot()
	if len(opens) != 2 || opens[1].Resume != sess.ID || opens[1].Cwd != wcPath {
		t.Fatalf("opens after resume = %+v, want a resume of %s at %s", opens, sess.ID, wcPath)
	}
	if len(inputs) != 2 || inputs[1] != (submittedInput{Sid: sess.ID, Text: "again", Steer: true}) {
		t.Errorf("inputs after resume = %+v, want the retried input", inputs)
	}

	// Events: authz here, stream delegated to the runtime.
	req, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+sess.ID+"/events", nil)
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	evBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(evBody), "fake event for "+sess.ID) {
		t.Errorf("events body = %q, want the fake SSE line", evBody)
	}

	// Session end → row idle, run succeeded + finished_at stamped.
	fake.endSession(t, sess.ID)
	var status string
	if err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT status FROM session WHERE id = ?`), sess.ID).Scan(&status); err != nil || status != "idle" {
		t.Errorf("session status after end = %q (err %v), want idle", status, err)
	}
	code, b = request(t, ts, "GET", "/api/runs/"+runID, cookie, "")
	if code != 200 {
		t.Fatalf("get run = %d %s", code, b)
	}
	if run := decode[runDTO](t, b); run.Status != "succeeded" || run.FinishedAt == nil {
		t.Errorf("run after end = %+v, want succeeded with finished_at", run)
	}
}

// ── error + authz semantics ──────────────────────────────────────────────────

func TestSessionCreateOnArchivedProjectConflicts(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Old"}`)
	proj := decode[projectDTO](t, b)
	if _, err := a.db.Exec(a.db.Rebind(`UPDATE project SET archived = 1 WHERE id = ?`), proj.ID); err != nil {
		t.Fatal(err)
	}
	// projects.ts:333-335: archived project → 409 project_archived.
	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`); code != 409 || !strings.Contains(string(b), "project_archived") {
		t.Fatalf("session on archived project = %d %s, want 409 project_archived", code, b)
	}
}

func TestCreateProjectInvalidBody(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	for _, body := range []string{``, `{}`, `{"name":""}`, `not json`} {
		if code, _ := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, body); code != 400 {
			t.Errorf("create project with body %q = %d, want 400", body, code)
		}
	}
}

func TestInputInvalidBody(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)
	// SendInputSchema requires non-empty text.
	if code, _ := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":""}`); code != 400 {
		t.Errorf("empty text = %d, want 400", code)
	}
}

func TestUnauthenticatedIs401(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	for _, rt := range [][2]string{
		{"GET", "/api/orgs"},
		{"GET", "/api/orgs/some-org"},
		{"GET", "/api/orgs/some-org/members"},
		{"GET", "/api/orgs/some-org/projects"},
		{"POST", "/api/orgs/some-org/projects"},
		{"GET", "/api/projects/p1"},
		{"GET", "/api/projects/p1/sessions"},
		{"POST", "/api/projects/p1/sessions"},
		{"POST", "/api/sessions/s1/input"},
		{"GET", "/api/sessions/s1/events"},
		{"GET", "/api/projects/p1/runs"},
		{"GET", "/api/runs/r1"},
	} {
		if code, _ := request(t, ts, rt[0], rt[1], nil, ""); code != 401 {
			t.Errorf("%s %s without cookie = %d, want 401", rt[0], rt[1], code)
		}
	}
}

// Non-members get the same 404 as a missing resource — never a 403 that
// would leak existence (authz.ts:1-3, e.g. orgs.ts:45, projects.ts:166,214,
// sessions.ts:47,121).
func TestNonMemberGets404(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	devCookie, orgID := loginDev(t, ts)

	// Dev's project + session + run to probe against.
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", devCookie, `{"name":"Secret"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", devCookie, `{}`)
	sess := decode[sessionDTO](t, b)
	_, b = request(t, ts, "GET", "/api/projects/"+proj.ID+"/runs", devCookie, "")
	runID := decode[[]runDTO](t, b)[0].ID

	// A second, unrelated account.
	if _, err := a.provisionLocalAccount("other@example.com", "pw", "Other"); err != nil {
		t.Fatal(err)
	}
	other := cookieNamed(t, devLogin(t, ts, "other@example.com", "pw"), SessionCookie)
	if other == nil {
		t.Fatal("no cookie for the second account")
	}

	openCount := fake.openCount()
	for _, rt := range [][3]string{
		{"GET", "/api/orgs/" + orgID, ""},
		{"GET", "/api/orgs/" + orgID + "/members", ""},
		{"GET", "/api/orgs/" + orgID + "/projects", ""},
		{"POST", "/api/orgs/" + orgID + "/projects", `{"name":"x"}`},
		{"GET", "/api/projects/" + proj.ID, ""},
		{"GET", "/api/projects/" + proj.ID + "/sessions", ""},
		{"POST", "/api/projects/" + proj.ID + "/sessions", `{}`},
		{"POST", "/api/sessions/" + sess.ID + "/input", `{"text":"hi"}`},
		{"GET", "/api/sessions/" + sess.ID + "/events", ""},
		{"GET", "/api/projects/" + proj.ID + "/runs", ""},
		{"GET", "/api/runs/" + runID, ""},
	} {
		if code, body := request(t, ts, rt[0], rt[1], other, rt[2]); code != 404 || !strings.Contains(string(body), "not_found") {
			t.Errorf("%s %s as non-member = %d %s, want 404 not_found", rt[0], rt[1], code, body)
		}
	}
	// Authz must reject BEFORE any runtime/workspace side effect.
	if got := fake.openCount(); got != openCount {
		t.Errorf("non-member request reached the runtime: opens %d → %d", openCount, got)
	}
}

// projects.ts:179-181: creating a project requires owner/admin UNLESS the org
// is personal — a plain member of a shared org gets 403; a plain member of a
// personal org is allowed.
func TestProjectCreateRoleGate(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	_, devOrg := loginDev(t, ts)

	if _, err := a.provisionLocalAccount("member@example.com", "pw", "Member"); err != nil {
		t.Fatal(err)
	}
	member := cookieNamed(t, devLogin(t, ts, "member@example.com", "pw"), SessionCookie)
	_, me := getMe(t, ts, member)
	memberID := me.Account.ID

	// A shared (kind='org') org owned by dev, with the second account as a
	// plain member.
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
	if code, b := request(t, ts, "POST", "/api/orgs/"+sharedID+"/projects", member, `{"name":"x"}`); code != 403 || !strings.Contains(string(b), "forbidden") {
		t.Errorf("member create in shared org = %d %s, want 403 forbidden", code, b)
	}

	// Personal org bypass: a plain member of dev's PERSONAL org may create.
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, 'member')`),
		memberID, devOrg); err != nil {
		t.Fatal(err)
	}
	if code, b := request(t, ts, "POST", "/api/orgs/"+devOrg+"/projects", member, `{"name":"y"}`); code != 201 {
		t.Errorf("member create in personal org = %d %s, want 201", code, b)
	}
}

// Org resolution accepts the slug as well as the id (authz.ts:29-47).
func TestOrgResolvedBySlug(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, _ := loginDev(t, ts)
	if code, b := request(t, ts, "GET", "/api/orgs/dev", cookie, ""); code != 200 {
		t.Fatalf("get org by slug = %d %s", code, b)
	} else if o := decode[Org](t, b); o.Slug != "dev" {
		t.Errorf("org = %+v", o)
	}
}
