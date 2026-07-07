package api

// Session + run routes: the heart of plan 02 (Phase U3 step 3). Ported from
// the BFF (web/apps/bff/src/routes/projects.ts sessions + sessions.ts) with
// the unification changes:
//
//   - The control-plane session id IS the runtime sid. The BFF's
//     carrier_session_id dual state is gone; the session row's primary key is
//     the sid the runtime minted at Server.Open time.
//   - No HTTP hop: input/events call the in-process runtime directly.
//   - ensureCarrierSession (projects.ts:77-157) is replaced by
//     resume-on-demand: when input hits a session whose Flight died with the
//     process, the runtime's resume path rebuilds a Flight for the SAME sid
//     from the durable Store — coalesced per sid via singleflight, mirroring
//     the BFF's `ensuringCarrier` map (projects.ts:92,123-125).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/server"
)

// sessionDTO is the contract SessionSchema shape minus workingCopy (the git
// working-copy state endpoint is not part of U3; the web adapter retargets in
// U5). Field names match the BFF's toSessionDto (projects.ts:61-75).
type sessionDTO struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	PlanMode  bool   `json:"planMode"`
	CreatedAt string `json:"createdAt"`
	Archived  bool   `json:"archived"`
}

func toSessionDTO(s *sessionRow) sessionDTO {
	return sessionDTO{
		ID: s.ID, ProjectID: s.ProjectID, Title: s.Title, Status: s.Status,
		PlanMode: s.PlanMode, CreatedAt: s.CreatedAt, Archived: s.Archived,
	}
}

// runDTO is the wire shape of a run row (camelCase like every /api DTO).
type runDTO struct {
	ID            string   `json:"id"`
	ProjectID     string   `json:"projectId"`
	SessionID     *string  `json:"sessionId"`
	TriggerSource string   `json:"triggerSource"`
	TriggerRef    *string  `json:"triggerRef"`
	Status        string   `json:"status"`
	CreatedAt     string   `json:"createdAt"`
	StartedAt     *string  `json:"startedAt"`
	FinishedAt    *string  `json:"finishedAt"`
	CostUSD       *float64 `json:"costUsd"`
}

func toRunDTO(r cp.Run) runDTO {
	return runDTO{
		ID: r.ID, ProjectID: r.ProjectID, SessionID: r.SessionID,
		TriggerSource: r.TriggerSource, TriggerRef: r.TriggerRef,
		Status: r.Status, CreatedAt: r.CreatedAt,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, CostUSD: r.CostUSD,
	}
}

// handleListSessions is GET /api/projects/{id}/sessions (projects.ts:310-327,
// minus the per-row workingCopyState — see sessionDTO).
func (a *API) handleListSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	p, _, err := a.resolveProject(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT `+sessionColumns+` FROM session WHERE project_id = ? ORDER BY created_at DESC`), p.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	defer rows.Close()
	out := []sessionDTO{}
	for rows.Next() {
		s, err := scanSession(rows.Scan)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "session scan failed")
			return
		}
		out = append(out, toSessionDTO(s))
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateSession is POST /api/projects/{id}/sessions
// (projects.ts:329-386), unified: fork an isolated working copy, open the
// Flight in-process, and persist the session row under the runtime sid.
//
// Id note: Server.Open mints the sid (create) or adopts it (resume); it does
// not accept a caller-chosen id, and reimplementing Open here is off the
// table. So one newID() names the fork directory/branch, and the row's
// primary key is the sid Open returns — the invariant that matters
// (control-plane id == runtime sid) holds by construction, and
// working_copy_path/working_branch record where the fork actually lives.
func (a *API) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	p, _, err := a.resolveProject(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if p.Archived {
		writeError(w, http.StatusConflict, "project_archived")
		return
	}
	// CreateSessionSchema: title and planMode both optional; the BFF treated
	// a missing/invalid body as {} (projects.ts:336-339 `.catch(() => ({}))`).
	var body struct {
		Title    string `json:"title"`
		PlanMode bool   `json:"planMode"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if a.rt == nil || a.ws == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}

	// Fork an ISOLATED working copy from the base — never the base itself
	// (projects.ts:341-348).
	forkID := newID()
	wcPath, err := a.ws.Fork(ctx, p.ID, forkID, p.RepoBound)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "workspace fork failed")
		return
	}

	// Assemble the effective per-session config (org⊕project config_* +
	// installed plugins → SessionOptions, secrets resolved) exactly as the BFF
	// spread assembleSessionConfig into createSession (projects.ts:350-362).
	// planMode is the assembled model-params planMode OR the request body's
	// (projects.ts:353).
	opts, asmPlanMode, err := a.assembleSessionOptions(ctx, p)
	if err != nil {
		_ = os.RemoveAll(wcPath)
		writeError(w, http.StatusInternalServerError, "config assembly failed")
		return
	}
	planMode := asmPlanMode || body.PlanMode
	opts.Cwd = wcPath
	opts.PlanMode = planMode

	// Open the Flight in-process with cwd = the per-session working copy
	// (projects.ts:356-362, minus the HTTP hop).
	//
	// Unlike the BFF — which stored a row with a null carrier id and healed
	// later — a failed Open fails the create: resume-on-demand can only revive
	// sids the Store has seen, and an in-process Open failing means the
	// runtime itself can't build engines, which no retry-at-input fixes.
	sid, err := a.rt.Open(ctx, a.tenant, opts)
	if err != nil {
		_ = os.RemoveAll(wcPath) // best-effort: don't leak the fork
		writeError(w, openStatus(err), "session open failed: "+err.Error())
		return
	}

	title := body.Title
	if title == "" {
		title = "Untitled session" // projects.ts:371
	}
	branch := "carrier/" + forkID // the branch Fork created (workspace.ts:130)
	now := nowFn()
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO session (id, project_id, title, status, plan_mode, created_by, archived, working_copy_path, working_branch, created_at)
		 VALUES (?, ?, ?, 'running', ?, ?, 0, ?, ?, ?)`),
		sid, p.ID, title, boolInt(planMode), acct.ID, wcPath, branch, now,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "session insert failed")
		return
	}
	// One manual run per interactively created session (plan 02 U3 step 4):
	// running from birth, started now; finalized by onSessionEnd.
	if err := a.db.CreateRun(ctx, cp.Run{
		ID: newID(), ProjectID: p.ID, SessionID: &sid,
		TriggerSource: cp.TriggerManual, Status: cp.RunRunning,
		CreatedAt: now, StartedAt: &now,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "run insert failed")
		return
	}
	writeJSON(w, http.StatusCreated, sessionDTO{
		ID: sid, ProjectID: p.ID, Title: title, Status: "running",
		PlanMode: planMode, CreatedAt: now,
	})
}

// handleSessionInput is POST /api/sessions/{id}/input (sessions.ts:118-154),
// unified: authz via session→project→org membership, then in-process
// SubmitInput with resume-on-demand instead of ensureCarrierSession healing.
func (a *API) handleSessionInput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, proj, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	var body struct {
		Text  string `json:"text"`
		Steer bool   `json:"steer"`
		// Optional per-turn overrides of the session-default model params
		// (SendInputSchema, contract index.ts:192-200): absent = session
		// default; effort "" is the explicit adaptive override, so presence
		// matters — hence the pointers, mirroring /v1's inputRequest.
		Model    string  `json:"model"`
		Effort   *string `json:"effort"`
		PlanMode *bool   `json:"planMode"`
	}
	// SendInputSchema requires non-empty text (contract index.ts:192-194).
	if err := readJSON(r, &body); err != nil || body.Text == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if a.rt == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	turn := server.TurnOptions{Model: body.Model, Effort: body.Effort, PlanMode: body.PlanMode}

	err = a.rt.SubmitTurn(ctx, sess.ID, body.Text, body.Steer, turn)
	if errors.Is(err, server.ErrUnknownSession) {
		// The runtime has no live Flight for this sid (process restarted, or
		// the Flight ended). Resume-on-demand over the same working copy,
		// then retry ONCE — the same shape as the BFF's stale-id heal + retry
		// (sessions.ts:143-149).
		if rerr := a.resumeSession(ctx, sess, proj); rerr != nil {
			// The runtime genuinely can't revive the session — the BFF's
			// "carrier unreachable" analogue (sessions.ts:130,147).
			writeError(w, http.StatusServiceUnavailable, "carrier_unavailable")
			return
		}
		err = a.rt.SubmitTurn(ctx, sess.ID, body.Text, body.Steer, turn)
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "input failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// resumeSession revives a dead session's Flight over its existing working
// copy. It replaces ensureCarrierSession (projects.ts:77-157) with the
// in-process resume path:
//
//   - singleflight per sid stands in for the BFF's `ensuringCarrier` map
//     (projects.ts:92,123-125,151-157): concurrent inputs racing the same
//     dead session coalesce into ONE runtime.Open, so two Flights are never
//     spawned for one sid.
//   - The BFF's under-the-lock re-check ("a racer may have healed already",
//     projects.ts:126-129) maps onto Open's own ErrSessionLive: if a racer
//     resumed between our failed SubmitInput and our turn in the
//     singleflight, Open reports the session live — which IS the healed
//     state, so it is success here.
//   - No new id is persisted (the BFF stored the fresh carrier id,
//     projects.ts:143-148): resume rebuilds a Flight for the SAME sid, which
//     is the whole point of the unification.
//   - The revived Flight carries the SAME assembled options as a fresh
//     create: ensureCarrierSession also assembled the config and spread it
//     into createSession (projects.ts:131-139), so the resumed session sees
//     the current org⊕project config, plugins, and secrets. planMode is the
//     assembled planMode OR the session row's (projects.ts:132).
func (a *API) resumeSession(ctx context.Context, sess *sessionRow, proj *projectRow) error {
	_, err, _ := a.resume.Do(sess.ID, func() (any, error) {
		opts, asmPlanMode, err := a.assembleSessionOptions(ctx, proj)
		if err != nil {
			return nil, err
		}
		opts.Resume = sess.ID
		opts.Cwd = sess.WorkingCopyPath
		opts.PlanMode = asmPlanMode || sess.PlanMode
		_, err = a.rt.Open(ctx, a.tenant, opts)
		if err != nil && !errors.Is(err, server.ErrSessionLive) {
			return nil, err
		}
		// The Flight is live again; reflect it on the row (the session-end
		// hook set it idle when the previous Flight ended).
		if _, uerr := a.db.ExecContext(ctx, a.db.Rebind(
			`UPDATE session SET status = 'running' WHERE id = ?`), sess.ID); uerr != nil {
			fmt.Fprintf(os.Stderr, "carrier: api: mark session %s running: %v\n", sess.ID, uerr)
		}
		return nil, nil
	})
	return err
}

// workingCopyDTO is the contract WorkingCopyStateSchema shape.
type workingCopyDTO struct {
	Branch *string `json:"branch"`
	Dirty  bool    `json:"dirty"`
	Ahead  int     `json:"ahead"`
	Behind int     `json:"behind"`
}

// sessionDetailDTO is the full contract SessionSchema: the list DTO plus the
// nullable workingCopy state (sessions.ts:44-52 + projects.ts:61-75).
type sessionDetailDTO struct {
	sessionDTO
	WorkingCopy *workingCopyDTO `json:"workingCopy"`
}

// handleGetSession is GET /api/sessions/{id} (sessions.ts:44-52): the session
// row plus its git working-copy state, null when the working copy can't be
// read (the BFF's `.catch(() => null)`).
func (a *API) handleGetSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, _, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	writeJSON(w, http.StatusOK, sessionDetailDTO{
		sessionDTO:  toSessionDTO(sess),
		WorkingCopy: a.workingCopy(ctx, sess),
	})
}

// workingCopy loads a session's working-copy state, nil on any failure
// (sessions.ts:48-50).
func (a *API) workingCopy(ctx context.Context, sess *sessionRow) *workingCopyDTO {
	if a.ws == nil {
		return nil
	}
	branch := ""
	if sess.WorkingBranch != nil {
		branch = *sess.WorkingBranch
	}
	st, err := a.ws.State(ctx, sess.WorkingCopyPath, branch)
	if err != nil {
		return nil
	}
	dto := &workingCopyDTO{Dirty: st.Dirty, Ahead: st.Ahead, Behind: st.Behind}
	if st.Branch != "" {
		b := st.Branch
		dto.Branch = &b
	}
	return dto
}

// runtimeDefaultModel mirrors the runtime's built-in model
// (internal/engine/anthropic.go defaultAnthropicModel, unexported there) so
// the composer shows a real model when none is configured at any scope — the
// BFF kept the same mirror constant (sessions.ts:30-32).
const runtimeDefaultModel = "claude-opus-4-8"

// handleSessionModelParams is GET /api/sessions/{id}/model-params
// (sessions.ts:58-70): the EFFECTIVE model params the runtime uses by
// default, resolved the same way session creation does (org⊕project⊕plugins);
// planMode is the session's own persisted value.
func (a *API) handleSessionModelParams(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, proj, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	opts, _, err := a.assembleSessionOptions(ctx, proj)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "config assembly failed")
		return
	}
	model := opts.Model
	if model == "" {
		model = runtimeDefaultModel
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model": model, "effort": opts.Effort, "planMode": sess.PlanMode,
	})
}

// handleSessionInterrupt is POST /api/sessions/{id}/interrupt
// (sessions.ts:156-164): steer the active turn to a stop. A session with no
// live Flight is a no-op success — the BFF skipped the runtime call when the
// row had no carrier id and still answered ok (sessions.ts:160-163).
func (a *API) handleSessionInterrupt(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, _, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if a.rt == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	if err := a.rt.Interrupt(ctx, sess.ID); err != nil && !errors.Is(err, server.ErrUnknownSession) {
		writeError(w, http.StatusServiceUnavailable, "interrupt failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleSessionApproval is POST /api/sessions/{id}/approvals/{reqId}
// (sessions.ts:283-302): deliver the human approve/deny decision, correlated
// by reqId. A dead Flight maps onto the BFF's 409 no_carrier_session; an
// unknown reqId is 404 (the BFF let the runtime's 404 escape as a 5xx — the
// unified server can do better without changing what the UI relies on).
func (a *API) handleSessionApproval(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, _, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	// ApprovalDecisionSchema requires a boolean `allow` (index.ts:201).
	var body struct {
		Allow *bool `json:"allow"`
	}
	if err := readJSON(r, &body); err != nil || body.Allow == nil {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if a.rt == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	reqID := r.PathValue("reqId")
	switch err := a.rt.ResolveApproval(sess.ID, reqID, *body.Allow); {
	case errors.Is(err, server.ErrUnknownSession):
		writeError(w, http.StatusConflict, "no_carrier_session")
		return
	case errors.Is(err, server.ErrUnknownRequest):
		writeError(w, http.StatusNotFound, "not_found")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "approval failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reqId": reqID, "allow": *body.Allow})
}

// handleSessionQuestion is POST /api/sessions/{id}/questions/{reqId}
// (sessions.ts:305-324): deliver the user's ask_user answer, correlated by
// reqId. Error mapping mirrors handleSessionApproval.
func (a *API) handleSessionQuestion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, _, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	// AnswerDecisionSchema requires a string `answer` (index.ts:203); "" is a
	// valid answer, so presence is what's validated.
	var body struct {
		Answer *string `json:"answer"`
	}
	if err := readJSON(r, &body); err != nil || body.Answer == nil {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if a.rt == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	reqID := r.PathValue("reqId")
	switch err := a.rt.AnswerQuestion(sess.ID, reqID, *body.Answer); {
	case errors.Is(err, server.ErrUnknownSession):
		writeError(w, http.StatusConflict, "no_carrier_session")
		return
	case errors.Is(err, server.ErrUnknownRequest):
		writeError(w, http.StatusNotFound, "not_found")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "answer failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reqId": reqID})
}

// handleSessionEvents is GET /api/sessions/{id}/events: cookie auth + ACL
// here, then the runtime streams SSE directly (no relay — the BFF's
// normalize-and-forward loop in sessions.ts:167-272 is gone; the wire format
// is the /v1 DTO, adapted web-side in U5).
func (a *API) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, _, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if a.rt == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	a.rt.ServeSessionEvents(w, r, sess.ID)
}

// handleListRuns is GET /api/projects/{id}/runs?status=… (plan 02 U3 step 4).
func (a *API) handleListRuns(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	p, _, err := a.resolveProject(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	runs, err := a.db.ListRuns(ctx, p.ID, r.URL.Query().Get("status"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run lookup failed")
		return
	}
	out := make([]runDTO, 0, len(runs))
	for _, run := range runs {
		out = append(out, toRunDTO(run))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetRun is GET /api/runs/{id}: the run, gated by membership in its
// project's org (same don't-leak-existence 404 as the resolvers).
func (a *API) handleGetRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	run, ok, err := a.db.GetRun(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run lookup failed")
		return
	}
	if ok {
		p, _, perr := a.resolveProject(ctx, acct.ID, run.ProjectID)
		if perr != nil {
			writeError(w, http.StatusInternalServerError, "project lookup failed")
			return
		}
		ok = p != nil
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	writeJSON(w, http.StatusOK, toRunDTO(run))
}

// onSessionEnd finalizes control-plane rows when a session's Flight ends
// (registered on the runtime by AttachRuntime): the session row goes back to
// idle and its non-terminal run(s) become terminal. The hook only carries the
// sid — sid→run goes through the run table's session_id.
//
// TODO(plan 02 U6): the hook carries no error/outcome, so a finished Flight
// is recorded as succeeded. Failure detection needs the flight status /
// outcome plumbing scheduled for U6; do not invent it here.
func (a *API) onSessionEnd(sid string) {
	ctx := context.Background()
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`UPDATE session SET status = 'idle' WHERE id = ? AND status = 'running'`), sid); err != nil {
		fmt.Fprintf(os.Stderr, "carrier: api: session-end %s: mark idle: %v\n", sid, err)
	}
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT id FROM run WHERE session_id = ? AND status IN (?, ?, ?)`),
		sid, cp.RunQueued, cp.RunRunning, cp.RunAwaitingApproval)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: api: session-end %s: find runs: %v\n", sid, err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			fmt.Fprintf(os.Stderr, "carrier: api: session-end %s: scan run: %v\n", sid, err)
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if err := a.db.SetRunStatus(ctx, id, cp.RunSucceeded); err != nil {
			fmt.Fprintf(os.Stderr, "carrier: api: session-end %s: finish run %s: %v\n", sid, id, err)
		}
	}
	// Persist the session's cumulative usage (plan 02 U4 step 3, usage.go).
	a.recordSessionUsage(ctx, sid)
}

// openStatus maps Server.Open's typed errors onto /api status codes — the
// same mapping the /v1 handler uses (internal/server openErrStatus, which is
// unexported).
func openStatus(err error) int {
	switch {
	case errors.Is(err, server.ErrUnknownSession):
		return http.StatusNotFound
	case errors.Is(err, server.ErrWrongTenant), errors.Is(err, server.ErrNoOwner):
		return http.StatusForbidden
	case errors.Is(err, server.ErrSessionLive):
		return http.StatusConflict
	case errors.Is(err, server.ErrLaunchFailed):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// boolInt maps a Go bool onto the schema's INTEGER 0/1 boolean convention.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
