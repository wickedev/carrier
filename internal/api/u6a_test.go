package api

// Phase U6a route tests: the gap-closing /api surface ported before BFF
// retirement — session detail (+ working-copy state), the workspace read
// routes over a REAL temp git repo, per-turn input overrides, interrupt /
// approval / question delegation, promote, org member management, project
// archive + repo bind/unbind, and the GitHub installations listing (empty
// with the App unconfigured, live through an injected fake provider).

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wickedev/carrier/internal/cp"
)

// ── fake GitHub App provider ─────────────────────────────────────────────────

type fakeGithubApp struct {
	installs []GithubInstallationRef
	repos    map[int64][]GithubRepoRef
	prURL    string
	prs      []OpenPullRequestInput
}

func (f *fakeGithubApp) ListInstallations(context.Context) ([]GithubInstallationRef, error) {
	return f.installs, nil
}

func (f *fakeGithubApp) ListInstallationRepos(_ context.Context, id int64) ([]GithubRepoRef, error) {
	return f.repos[id], nil
}

func (f *fakeGithubApp) CloneInfo(context.Context, int64, string) (string, error) {
	// A syntactically valid but unreachable URL: clones/pushes fail fast and
	// the code paths that treat them as best-effort/fallback keep working.
	return "https://x-access-token:tok@invalid.invalid/repo.git", nil
}

func (f *fakeGithubApp) OpenPullRequest(_ context.Context, in OpenPullRequestInput) (string, error) {
	f.prs = append(f.prs, in)
	return f.prURL, nil
}

// newControlPlaneWithApp is newControlPlane with an injected GithubApp.
func newControlPlaneWithApp(t *testing.T, app GithubApp) (*API, *httptest.Server, *fakeRuntime, string) {
	t.Helper()
	cfg := devConfig()
	cfg.PluginArtifactsRoot = filepath.Join(t.TempDir(), "plugin-artifacts")
	cfg.GithubApp = app
	a, ts := newTestAPI(t, cfg)
	fake := newFakeRuntime()
	root := t.TempDir()
	a.AttachRuntime(fake, &cp.Workspace{Root: root}, "default")
	return a, ts, fake, root
}

// gitIn runs one git command inside dir with a deterministic identity.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.local",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.local",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// ── session detail + working copy ────────────────────────────────────────────

type sessionDetailWire struct {
	sessionDTO
	WorkingCopy *workingCopyDTO `json:"workingCopy"`
}

func TestSessionDetailWithWorkingCopy(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"S"}`)
	sess := decode[sessionDTO](t, b)

	code, b := request(t, ts, "GET", "/api/sessions/"+sess.ID, cookie, "")
	if code != 200 {
		t.Fatalf("session detail = %d %s", code, b)
	}
	det := decode[sessionDetailWire](t, b)
	if det.ID != sess.ID || det.ProjectID != proj.ID || det.Title != "S" {
		t.Errorf("detail = %+v", det)
	}
	// The fork checked out carrier/<forkId>; the state must report it, clean.
	if det.WorkingCopy == nil {
		t.Fatal("workingCopy = null, want the git state of the fork")
	}
	if det.WorkingCopy.Branch == nil || !strings.HasPrefix(*det.WorkingCopy.Branch, "carrier/") {
		t.Errorf("workingCopy.branch = %v, want carrier/<id>", det.WorkingCopy.Branch)
	}
	if det.WorkingCopy.Dirty {
		t.Error("fresh fork reported dirty")
	}

	// Dirty after an uncommitted edit (sessions.ts:48-50 semantics).
	var wcPath string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT working_copy_path FROM session WHERE id = ?`), sess.ID).Scan(&wcPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wcPath, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, b = request(t, ts, "GET", "/api/sessions/"+sess.ID, cookie, "")
	if det := decode[sessionDetailWire](t, b); det.WorkingCopy == nil || !det.WorkingCopy.Dirty {
		t.Errorf("detail after edit = %+v, want dirty working copy", det.WorkingCopy)
	}

	// A destroyed working copy degrades to workingCopy: null, not an error.
	if err := os.RemoveAll(wcPath); err != nil {
		t.Fatal(err)
	}
	code, b = request(t, ts, "GET", "/api/sessions/"+sess.ID, cookie, "")
	if code != 200 {
		t.Fatalf("detail after wc removal = %d %s", code, b)
	}
	if det := decode[sessionDetailWire](t, b); det.WorkingCopy != nil {
		t.Errorf("workingCopy = %+v, want null when unreadable", det.WorkingCopy)
	}
}

// ── tree / file / diff over a real git working copy ──────────────────────────

func TestWorkspaceTreeFileDiff(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)
	var wcPath string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT working_copy_path FROM session WHERE id = ?`), sess.ID).Scan(&wcPath); err != nil {
		t.Fatal(err)
	}

	// Seed: a committed file (then modified), an untracked file, a directory.
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(wcPath, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("committed.txt", "before\n")
	gitIn(t, wcPath, "add", "-A")
	gitIn(t, wcPath, "commit", "-q", "-m", "seed")
	write("committed.txt", "after\n") // → M
	write("untracked.txt", "new\n")   // → U
	write("sub/inner.txt", "inner\n") // → dir listing + nested read

	// Tree: dirs first, names ascending, git statuses attached to files.
	code, b := request(t, ts, "GET", "/api/sessions/"+sess.ID+"/tree", cookie, "")
	if code != 200 {
		t.Fatalf("tree = %d %s", code, b)
	}
	entries := decode[[]treeEntryDTO](t, b)
	var names []string
	byName := map[string]treeEntryDTO{}
	for _, e := range entries {
		names = append(names, e.Name)
		byName[e.Name] = e
	}
	if len(entries) != 3 || names[0] != "sub" {
		t.Fatalf("tree = %v, want [sub committed.txt untracked.txt] (dir first)", names)
	}
	if e := byName["sub"]; e.Type != "dir" || e.Git != "" {
		t.Errorf("sub = %+v, want dir with no git status", e)
	}
	if e := byName["committed.txt"]; e.Type != "file" || e.Git != "M" {
		t.Errorf("committed.txt = %+v, want git M", e)
	}
	if e := byName["untracked.txt"]; e.Git != "U" {
		t.Errorf("untracked.txt = %+v, want git U", e)
	}
	// .git is never listed.
	if _, ok := byName[".git"]; ok {
		t.Error(".git leaked into the tree listing")
	}

	// Subdirectory listing via ?path=. Porcelain collapses an untracked dir to
	// `?? sub/`, so the nested file falls back to "clean" — BFF parity
	// (workspace.ts:213 `statuses.get(rel) ?? "clean"`).
	_, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/tree?path=sub", cookie, "")
	if sub := decode[[]treeEntryDTO](t, b); len(sub) != 1 || sub[0].Path != filepath.Join("sub", "inner.txt") || sub[0].Git != "clean" {
		t.Errorf("tree?path=sub = %+v", sub)
	}

	// File read.
	code, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/file?path=committed.txt", cookie, "")
	if code != 200 {
		t.Fatalf("file = %d %s", code, b)
	}
	if f := decode[fileContentDTO](t, b); f.Content != "after\n" || f.Binary || f.Truncated || f.Path != "committed.txt" {
		t.Errorf("file = %+v", f)
	}

	// Binary detection: NUL byte → content withheld.
	if err := os.WriteFile(filepath.Join(wcPath, "bin.dat"), []byte{1, 0, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	_, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/file?path=bin.dat", cookie, "")
	if f := decode[fileContentDTO](t, b); !f.Binary || f.Content != "" {
		t.Errorf("binary file = %+v, want binary with empty content", f)
	}

	// Truncation cap (workspace.ts:231 — 256 KiB).
	big := strings.Repeat("a", 256*1024+10)
	if err := os.WriteFile(filepath.Join(wcPath, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	_, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/file?path=big.txt", cookie, "")
	if f := decode[fileContentDTO](t, b); !f.Truncated || len(f.Content) != 256*1024 {
		t.Errorf("big file truncated=%v len=%d, want capped at 256KiB", f.Truncated, len(f.Content))
	}

	// Diff: committed file — HEAD vs worktree.
	code, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/diff?path=committed.txt", cookie, "")
	if code != 200 {
		t.Fatalf("diff = %d %s", code, b)
	}
	if d := decode[fileDiffDTO](t, b); d.Before != "before\n" || d.After != "after\n" {
		t.Errorf("diff = %+v", d)
	}
	// Diff: new file — empty before.
	_, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/diff?path=untracked.txt", cookie, "")
	if d := decode[fileDiffDTO](t, b); d.Before != "" || d.After != "new\n" {
		t.Errorf("diff(new) = %+v", d)
	}

	// Error mapping (sessions.ts:88-101,412-417).
	for _, tc := range [][3]string{
		{"/file", "", "400"},                        // path_required
		{"/file?path=../../etc/passwd", "", "400"},  // invalid_path
		{"/file?path=nope.txt", "", "404"},          // not_found
		{"/diff", "", "400"},                        // path_required
		{"/diff?path=../x", "", "400"},              // invalid_path
		{"/tree?path=../..", "", "400"},             // invalid_path
		{"/tree?path=committed.txt", "", "404"},     // not a directory
		{"/tree?path=missing-dir", "", "404"},       // not_found
		{"/file?path=" + wcPath + "/x.txt", "", ""}, // absolute outside handled below
	} {
		if tc[2] == "" {
			continue
		}
		code, body := request(t, ts, "GET", "/api/sessions/"+sess.ID+tc[0], cookie, "")
		want := map[string]int{"400": 400, "404": 404}[tc[2]]
		if code != want {
			t.Errorf("GET %s = %d %s, want %d", tc[0], code, body, want)
		}
	}
	// Absolute path OUTSIDE the working copy → traversal.
	if code, _ := request(t, ts, "GET", "/api/sessions/"+sess.ID+"/file?path=%2Fetc%2Fpasswd", cookie, ""); code != 400 {
		t.Errorf("absolute outside path = %d, want 400", code)
	}
}

// ── model params (composer defaults) ─────────────────────────────────────────

func TestSessionModelParams(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"planMode":true}`)
	sess := decode[sessionDTO](t, b)

	type mp struct {
		Model    string `json:"model"`
		Effort   string `json:"effort"`
		PlanMode bool   `json:"planMode"`
	}
	// Nothing configured → the runtime default model (sessions.ts:30-32,63-69).
	code, b := request(t, ts, "GET", "/api/sessions/"+sess.ID+"/model-params", cookie, "")
	if code != 200 {
		t.Fatalf("model-params = %d %s", code, b)
	}
	if got := decode[mp](t, b); got.Model != runtimeDefaultModel || got.Effort != "" || !got.PlanMode {
		t.Errorf("model-params = %+v, want default model + session planMode", got)
	}

	// A project-scope model-params row becomes the resolved default.
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO config_model_params (id, scope, owner_id, model, effort, max_steps, context_budget, plan_mode)
		 VALUES (?, 'project', ?, 'model-x', 'high', 0, 0, 0)`), newID(), proj.ID); err != nil {
		t.Fatal(err)
	}
	_, b = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/model-params", cookie, "")
	if got := decode[mp](t, b); got.Model != "model-x" || got.Effort != "high" || !got.PlanMode {
		t.Errorf("model-params with config = %+v", got)
	}
}

// ── per-turn input overrides ─────────────────────────────────────────────────

func TestInputPerTurnOverrides(t *testing.T) {
	_, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)

	// Overrides present → they reach the runtime as-is.
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie,
		`{"text":"go","model":"model-y","effort":"high","planMode":true}`); code != 200 {
		t.Fatalf("input with overrides = %d %s", code, b)
	}
	_, inputs := fake.snapshot()
	if len(inputs) != 1 {
		t.Fatalf("inputs = %+v", inputs)
	}
	turn := inputs[0].Turn
	if turn.Model != "model-y" || turn.Effort == nil || *turn.Effort != "high" ||
		turn.PlanMode == nil || !*turn.PlanMode {
		t.Errorf("turn = %+v, want model-y/high/planMode:true", turn)
	}

	// The explicit adaptive override: effort present but empty ≠ absent.
	request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":"go","effort":""}`)
	_, inputs = fake.snapshot()
	if turn := inputs[1].Turn; turn.Effort == nil || *turn.Effort != "" || turn.Model != "" || turn.PlanMode != nil {
		t.Errorf("adaptive turn = %+v, want Effort=&\"\" only", turn)
	}

	// No overrides → all zero/nil (session defaults).
	request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":"plain"}`)
	_, inputs = fake.snapshot()
	if turn := inputs[2].Turn; turn.Model != "" || turn.Effort != nil || turn.PlanMode != nil {
		t.Errorf("plain turn = %+v, want zero TurnOptions", turn)
	}

	// Overrides survive the resume-on-demand retry.
	fake.mu.Lock()
	fake.failNext[sess.ID] = true
	fake.mu.Unlock()
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie,
		`{"text":"retry","model":"model-z"}`); code != 200 {
		t.Fatalf("input after restart = %d %s", code, b)
	}
	_, inputs = fake.snapshot()
	if turn := inputs[3].Turn; turn.Model != "model-z" {
		t.Errorf("retried turn = %+v, want model-z", turn)
	}
}

// ── interrupt / approvals / questions ────────────────────────────────────────

func TestInterruptApprovalQuestionDelegation(t *testing.T) {
	_, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)

	// Interrupt delegates to the runtime.
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/interrupt", cookie, ""); code != 200 {
		t.Fatalf("interrupt = %d %s", code, b)
	}
	fake.mu.Lock()
	interrupts := append([]string(nil), fake.interrupts...)
	fake.mu.Unlock()
	if len(interrupts) != 1 || interrupts[0] != sess.ID {
		t.Errorf("interrupts = %v, want [%s]", interrupts, sess.ID)
	}
	// A dead Flight is a no-op success (sessions.ts:160-163 semantics).
	fake.mu.Lock()
	fake.failNext[sess.ID] = true
	fake.mu.Unlock()
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/interrupt", cookie, ""); code != 200 {
		t.Fatalf("interrupt of dead session = %d %s, want 200 ok", code, b)
	}

	// Approval: pending request resolved with the decision.
	fake.pendHITL(sess.ID, "req-1")
	code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/approvals/req-1", cookie, `{"allow":true}`)
	if code != 200 {
		t.Fatalf("approval = %d %s", code, b)
	}
	var appr struct {
		Ok    bool   `json:"ok"`
		ReqID string `json:"reqId"`
		Allow bool   `json:"allow"`
	}
	if err := json.Unmarshal(b, &appr); err != nil || !appr.Ok || appr.ReqID != "req-1" || !appr.Allow {
		t.Errorf("approval body = %s", b)
	}
	fake.mu.Lock()
	approvals := append([]approvalCall(nil), fake.approvals...)
	fake.mu.Unlock()
	if len(approvals) != 1 || approvals[0] != (approvalCall{Sid: sess.ID, ReqID: "req-1", Allow: true}) {
		t.Errorf("approvals = %+v", approvals)
	}
	// Missing/invalid body → 400 (ApprovalDecisionSchema).
	for _, body := range []string{``, `{}`, `{"allow":"yes"}`} {
		if code, _ := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/approvals/req-1", cookie, body); code != 400 {
			t.Errorf("approval with body %q = %d, want 400", body, code)
		}
	}
	// Unknown request id on a live session → 404.
	if code, _ := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/approvals/req-9", cookie, `{"allow":false}`); code != 404 {
		t.Errorf("approval unknown req = %d, want 404", code)
	}

	// Question: pending request answered.
	fake.pendHITL(sess.ID, "q-1")
	code, b = request(t, ts, "POST", "/api/sessions/"+sess.ID+"/questions/q-1", cookie, `{"answer":"blue"}`)
	if code != 200 {
		t.Fatalf("question = %d %s", code, b)
	}
	fake.mu.Lock()
	answers := append([]answerCall(nil), fake.answers...)
	fake.mu.Unlock()
	if len(answers) != 1 || answers[0] != (answerCall{Sid: sess.ID, ReqID: "q-1", Answer: "blue"}) {
		t.Errorf("answers = %+v", answers)
	}
	if code, _ := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/questions/q-1", cookie, `{}`); code != 400 {
		t.Errorf("question without answer = %d, want 400", code)
	}

	// A session with no live HITL registry → 409 no_carrier_session.
	fake.mu.Lock()
	delete(fake.liveHITL, sess.ID)
	fake.mu.Unlock()
	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/approvals/req-1", cookie, `{"allow":true}`); code != 409 || !strings.Contains(string(b), "no_carrier_session") {
		t.Errorf("approval on dead session = %d %s, want 409 no_carrier_session", code, b)
	}
	if code, _ := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/questions/q-1", cookie, `{"answer":"x"}`); code != 409 {
		t.Errorf("question on dead session = %d, want 409", code)
	}
}

// ── promote ──────────────────────────────────────────────────────────────────

func TestPromoteUnboundMergesIntoBase(t *testing.T) {
	a, ts, _, root := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)
	var wcPath string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT working_copy_path FROM session WHERE id = ?`), sess.ID).Scan(&wcPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wcPath, "feature.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/promote", cookie, "")
	if code != 200 {
		t.Fatalf("promote = %d %s", code, b)
	}
	var res struct {
		Ok             bool    `json:"ok"`
		Merged         bool    `json:"merged"`
		PullRequestURL *string `json:"pullRequestUrl"`
	}
	if err := json.Unmarshal(b, &res); err != nil || !res.Ok || !res.Merged || res.PullRequestURL != nil {
		t.Fatalf("promote body = %s, want ok+merged with null pullRequestUrl", b)
	}
	// The base advanced: the promoted file is on the base branch.
	base := filepath.Join(root, "projects", proj.ID, "base")
	if _, err := os.Stat(filepath.Join(base, "feature.txt")); err != nil {
		t.Errorf("promoted file not in base: %v", err)
	}
}

func TestPromoteConflictIs409(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)

	// Two sessions forked from the same base HEAD, editing the same file.
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	s1 := decode[sessionDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	s2 := decode[sessionDTO](t, b)
	wc := func(sid string) string {
		var p string
		if err := a.db.QueryRow(a.db.Rebind(
			`SELECT working_copy_path FROM session WHERE id = ?`), sid).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := os.WriteFile(filepath.Join(wc(s1.ID), "same.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wc(s2.ID), "same.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if code, b := request(t, ts, "POST", "/api/sessions/"+s1.ID+"/promote", cookie, ""); code != 200 {
		t.Fatalf("first promote = %d %s", code, b)
	}
	code, b := request(t, ts, "POST", "/api/sessions/"+s2.ID+"/promote", cookie, "")
	if code != 409 || !strings.Contains(string(b), "conflict") {
		t.Fatalf("conflicting promote = %d %s, want 409 conflict", code, b)
	}
}

// A stored binding is re-verified at USE time; with the GitHub App
// unconfigured the ownership check fails → 403 binding_not_owned, exactly the
// BFF's behavior without GITHUB_APP creds (sessions.ts:341-358).
func TestPromoteBoundWithoutAppIs403(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)
	if _, err := a.db.Exec(a.db.Rebind(
		`UPDATE project SET repo_bound = 1, repo_full_name = 'dev/app', repo_default_branch = 'main', installation_id = 7 WHERE id = ?`),
		proj.ID); err != nil {
		t.Fatal(err)
	}
	code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/promote", cookie, "")
	if code != 403 || !strings.Contains(string(b), "binding_not_owned") {
		t.Fatalf("bound promote without App = %d %s, want 403 binding_not_owned", code, b)
	}
}

// ── GitHub installations + repo bind/unbind ──────────────────────────────────

func TestInstallationsEmptyWithoutApp(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	code, b := request(t, ts, "GET", "/api/github/orgs/"+orgID+"/installations", cookie, "")
	if code != 200 || strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("installations without App = %d %s, want 200 []", code, b)
	}
}

func TestBindWithoutAppIs403(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/bind", cookie,
		`{"installationId":1,"repoFullName":"dev/app"}`)
	if code != 403 || !strings.Contains(string(b), "installation_not_owned") {
		t.Fatalf("bind without App = %d %s, want 403 installation_not_owned", code, b)
	}
}

func TestBindUnbindWithFakeApp(t *testing.T) {
	// The dev user's personal org slug is "dev"; the fake App has an
	// installation on that account with one repo.
	app := &fakeGithubApp{
		installs: []GithubInstallationRef{
			{InstallationID: 1, AccountLogin: "dev"},
			{InstallationID: 2, AccountLogin: "someone-else"},
		},
		repos: map[int64][]GithubRepoRef{
			1: {{FullName: "dev/app", DefaultBranch: "trunk", Private: true}},
		},
	}
	_, ts, _, _ := newControlPlaneWithApp(t, app)
	cookie, orgID := loginDev(t, ts)

	// Installations are org-scoped: only the matching account is listed.
	code, b := request(t, ts, "GET", "/api/github/orgs/"+orgID+"/installations", cookie, "")
	if code != 200 {
		t.Fatalf("installations = %d %s", code, b)
	}
	installs := decode[[]installationDTO](t, b)
	if len(installs) != 1 || installs[0].InstallationID != 1 || len(installs[0].Repos) != 1 ||
		installs[0].Repos[0].FullName != "dev/app" || installs[0].Repos[0].DefaultBranch != "trunk" {
		t.Fatalf("installations = %+v, want only the dev-account install", installs)
	}

	_, b = request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)

	// Bind against an installation the org doesn't own → 403.
	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/bind", cookie,
		`{"installationId":2,"repoFullName":"dev/app"}`); code != 403 || !strings.Contains(string(b), "installation_not_owned") {
		t.Errorf("foreign install bind = %d %s", code, b)
	}
	// Bind a repo the installation can't reach → 403.
	if code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/bind", cookie,
		`{"installationId":1,"repoFullName":"dev/other"}`); code != 403 || !strings.Contains(string(b), "repo_not_accessible") {
		t.Errorf("inaccessible repo bind = %d %s", code, b)
	}

	// A legitimate bind updates the row and answers the bound DTO.
	code, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/bind", cookie,
		`{"installationId":1,"repoFullName":"dev/app","defaultBranch":"trunk"}`)
	if code != 200 {
		t.Fatalf("bind = %d %s", code, b)
	}
	bound := decode[projectDTO](t, b)
	if bound.Repo == nil || bound.Repo.RepoFullName != "dev/app" ||
		bound.Repo.DefaultBranch != "trunk" || bound.Repo.InstallationID != 1 {
		t.Fatalf("bound project = %+v", bound)
	}

	// Unbind clears the binding.
	code, b = request(t, ts, "DELETE", "/api/projects/"+proj.ID+"/bind", cookie, "")
	if code != 200 {
		t.Fatalf("unbind = %d %s", code, b)
	}
	if unbound := decode[projectDTO](t, b); unbound.Repo != nil {
		t.Fatalf("unbound project = %+v, want repo null", unbound)
	}
}

// Promote on a project with a VERIFIED binding pushes (best-effort) and opens
// a PR through the App seam (workspace.ts:348-379).
func TestPromoteBoundOpensPullRequest(t *testing.T) {
	app := &fakeGithubApp{
		installs: []GithubInstallationRef{{InstallationID: 1, AccountLogin: "dev"}},
		repos:    map[int64][]GithubRepoRef{1: {{FullName: "dev/app", DefaultBranch: "main"}}},
		prURL:    "https://github.com/dev/app/pull/7",
	}
	a, ts, _, _ := newControlPlaneWithApp(t, app)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	if code, _ := request(t, ts, "POST", "/api/projects/"+proj.ID+"/bind", cookie,
		`{"installationId":1,"repoFullName":"dev/app"}`); code != 200 {
		t.Fatal("bind failed")
	}
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, b)
	var wcPath, branch string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT working_copy_path, working_branch FROM session WHERE id = ?`), sess.ID).Scan(&wcPath, &branch); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wcPath, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/promote", cookie, "")
	if code != 200 {
		t.Fatalf("bound promote = %d %s", code, b)
	}
	var res struct {
		Ok             bool    `json:"ok"`
		Merged         bool    `json:"merged"`
		PullRequestURL *string `json:"pullRequestUrl"`
	}
	if err := json.Unmarshal(b, &res); err != nil || !res.Ok || !res.Merged ||
		res.PullRequestURL == nil || *res.PullRequestURL != app.prURL {
		t.Fatalf("promote body = %s", b)
	}
	if len(app.prs) != 1 || app.prs[0].Head != branch || app.prs[0].Base != "main" ||
		app.prs[0].RepoFullName != "dev/app" || app.prs[0].InstallationID != 1 {
		t.Errorf("opened PR = %+v", app.prs)
	}
}

// ── org member management ────────────────────────────────────────────────────

func TestMemberAddUpdateRemove(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)

	if _, err := a.provisionLocalAccount("new@example.com", "pw", "Newbie"); err != nil {
		t.Fatal(err)
	}
	var newLogin, newAcctID string
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT id, login FROM account WHERE email = ?`), "new@example.com").Scan(&newAcctID, &newLogin); err != nil {
		t.Fatal(err)
	}

	// Unknown login → 404 account_not_found.
	if code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/members", cookie,
		`{"login":"ghost","role":"member"}`); code != 404 || !strings.Contains(string(b), "account_not_found") {
		t.Errorf("add unknown login = %d %s", code, b)
	}
	// Invalid role → 400.
	if code, _ := request(t, ts, "POST", "/api/orgs/"+orgID+"/members", cookie,
		`{"login":"`+newLogin+`","role":"chief"}`); code != 400 {
		t.Errorf("add invalid role = %d, want 400", code)
	}

	// Fresh membership → 201.
	code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/members", cookie,
		`{"login":"`+newLogin+`","role":"member"}`)
	if code != 201 {
		t.Fatalf("add member = %d %s", code, b)
	}
	if m := decode[memberDTO](t, b); m.AccountID != newAcctID || m.Role != "member" {
		t.Errorf("member = %+v", m)
	}
	// Role upsert → 200, no duplicate rows.
	code, b = request(t, ts, "POST", "/api/orgs/"+orgID+"/members", cookie,
		`{"login":"`+newLogin+`","role":"admin"}`)
	if code != 200 {
		t.Fatalf("update member = %d %s", code, b)
	}
	if m := decode[memberDTO](t, b); m.Role != "admin" {
		t.Errorf("updated member = %+v", m)
	}
	var rows int
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT COUNT(*) FROM membership WHERE org_id = ? AND account_id = ?`), orgID, newAcctID).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("membership rows = %d (err %v), want 1", rows, err)
	}
	_, b = request(t, ts, "GET", "/api/orgs/"+orgID+"/members", cookie, "")
	if members := decode[[]memberDTO](t, b); len(members) != 2 {
		t.Errorf("members = %+v, want 2", members)
	}

	// The org owner cannot be removed (orgs.ts:158-161).
	_, me := getMe(t, ts, cookie)
	if code, b := request(t, ts, "DELETE", "/api/orgs/"+orgID+"/members/"+me.Account.ID, cookie, ""); code != 409 || !strings.Contains(string(b), "cannot_remove_owner") {
		t.Errorf("remove owner = %d %s, want 409 cannot_remove_owner", code, b)
	}
	// Removing the added member works.
	if code, _ := request(t, ts, "DELETE", "/api/orgs/"+orgID+"/members/"+newAcctID, cookie, ""); code != 200 {
		t.Errorf("remove member = %d, want 200", code)
	}
	_, b = request(t, ts, "GET", "/api/orgs/"+orgID+"/members", cookie, "")
	if members := decode[[]memberDTO](t, b); len(members) != 1 {
		t.Errorf("members after remove = %+v, want 1", members)
	}

	// Member management is manager-gated: the (removed, then re-added as
	// plain member) second account gets 403.
	if _, err := a.db.Exec(a.db.Rebind(
		`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, 'member')`), newAcctID, orgID); err != nil {
		t.Fatal(err)
	}
	other := cookieNamed(t, devLogin(t, ts, "new@example.com", "pw"), SessionCookie)
	if code, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/members", other,
		`{"login":"dev","role":"member"}`); code != 403 || !strings.Contains(string(b), "forbidden") {
		t.Errorf("member add as plain member = %d %s, want 403", code, b)
	}
	if code, _ := request(t, ts, "DELETE", "/api/orgs/"+orgID+"/members/"+newAcctID, other, ""); code != 403 {
		t.Errorf("member remove as plain member = %d, want 403", code)
	}
}

// ── project archive ──────────────────────────────────────────────────────────

func TestArchiveProject(t *testing.T) {
	_, ts, _, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Old"}`)
	proj := decode[projectDTO](t, b)

	code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/archive", cookie, "")
	if code != 200 {
		t.Fatalf("archive = %d %s", code, b)
	}
	if p := decode[projectDTO](t, b); !p.Archived {
		t.Errorf("archived project = %+v", p)
	}
	// The archived state persists and blocks session creation (409).
	_, b = request(t, ts, "GET", "/api/projects/"+proj.ID, cookie, "")
	if p := decode[projectDTO](t, b); !p.Archived {
		t.Errorf("project after archive = %+v", p)
	}
	if code, _ := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`); code != 409 {
		t.Errorf("session on archived project = %d, want 409", code)
	}
}

// The new U6a routes are cookie-gated and 404 for non-members, like every
// other /api route (authz.ts:1-3).
func TestU6aRoutesAuthz(t *testing.T) {
	a, ts, _, _ := newControlPlane(t)
	devCookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", devCookie, `{"name":"P"}`)
	proj := decode[projectDTO](t, b)
	_, b = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", devCookie, `{}`)
	sess := decode[sessionDTO](t, b)

	routes := [][3]string{
		{"GET", "/api/sessions/" + sess.ID, ""},
		{"GET", "/api/sessions/" + sess.ID + "/model-params", ""},
		{"GET", "/api/sessions/" + sess.ID + "/tree", ""},
		{"GET", "/api/sessions/" + sess.ID + "/file?path=x", ""},
		{"GET", "/api/sessions/" + sess.ID + "/diff?path=x", ""},
		{"POST", "/api/sessions/" + sess.ID + "/interrupt", ""},
		{"POST", "/api/sessions/" + sess.ID + "/approvals/r1", `{"allow":true}`},
		{"POST", "/api/sessions/" + sess.ID + "/questions/r1", `{"answer":"x"}`},
		{"POST", "/api/sessions/" + sess.ID + "/promote", ""},
		{"POST", "/api/orgs/" + orgID + "/members", `{"login":"dev","role":"member"}`},
		{"DELETE", "/api/orgs/" + orgID + "/members/a1", ""},
		{"GET", "/api/github/orgs/" + orgID + "/installations", ""},
		{"POST", "/api/projects/" + proj.ID + "/archive", ""},
		{"POST", "/api/projects/" + proj.ID + "/bind", `{"installationId":1,"repoFullName":"a/b"}`},
		{"DELETE", "/api/projects/" + proj.ID + "/bind", ""},
	}
	// No cookie → 401.
	for _, rt := range routes {
		if code, _ := request(t, ts, rt[0], rt[1], nil, rt[2]); code != 401 {
			t.Errorf("%s %s without cookie = %d, want 401", rt[0], rt[1], code)
		}
	}
	// A non-member → 404 not_found (no existence leak).
	if _, err := a.provisionLocalAccount("other@example.com", "pw", "Other"); err != nil {
		t.Fatal(err)
	}
	other := cookieNamed(t, devLogin(t, ts, "other@example.com", "pw"), SessionCookie)
	for _, rt := range routes {
		if code, body := request(t, ts, rt[0], rt[1], other, rt[2]); code != 404 || !strings.Contains(string(body), "not_found") {
			t.Errorf("%s %s as non-member = %d %s, want 404 not_found", rt[0], rt[1], code, body)
		}
	}
}
