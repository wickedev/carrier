package api

// Automation routing (plan 03 Phase 3): the async worker's real body. A
// VERIFIED delivery (already persisted with signature_ok=1 by the Phase 2
// ingress handler) is routed here to: resolve its source scope, match it
// against the enabled automations, dedup, and — on a match — create a headless
// run as a SYSTEM ACTOR (no browser authz: the signature already authenticated
// the request at ingress, so there is no AccountFrom / membership check here).
//
// Trust boundary: processDelivery runs ONLY on deliveries whose signature was
// verified over the raw body on the request path (webhooks.go). Parsing the
// payload JSON here is therefore post-verification and safe — the bytes are
// already trusted. Values pulled out of that payload and bound into a playbook
// prompt are still attacker-influenced, so they pass through a small allowlist
// + sanitizer (see renderPrompt) to shrink the prompt-injection surface.
//
// Run-creation reuse: this path deliberately does NOT go through the
// browser-authed handleCreateSession (which requires AccountFrom + project
// membership) and does NOT reimplement Server.Open. It calls the SAME
// underlying pieces handleCreateSession uses — a.ws.Fork, a.assembleSessionOptions,
// a.rt.Open, the session-row insert, and a.db.CreateRun — inline in
// createAutomationRun. Inlining (rather than extracting a shared helper) is the
// lower-risk choice here: handleCreateSession maps each stage's failure onto a
// specific HTTP status (openStatus(err) etc.) and writes a DTO, whereas this
// path logs + sets a delivery outcome, so a single shared signature would have
// to thread stage-typed errors through both. Keeping handleCreateSession
// byte-identical (its tests must stay green) is worth the ~20 duplicated lines,
// and none of Server.Open's logic is duplicated — both call a.rt.Open.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/server"
)

// ── contract structs: the JSON shapes Phase 4's admin routes will WRITE ───────

// triggerSpec is the parsed shape of automation.trigger_json. It is the routing
// contract: which provider+event a delivery must carry, the AND-list of filters
// its payload must satisfy, and the dedup rule. Kept intentionally minimal —
// Phase 4 admin UI writes exactly these fields.
type triggerSpec struct {
	Source  string       `json:"source"`  // provider: github | sentry | generic ("" = any)
	Event   string       `json:"event"`   // "issues" or "issues.labeled" ("/" also accepted); "" = any
	Filters []filterSpec `json:"filters"` // ALL must pass (AND)
	Dedup   string       `json:"dedup"`   // "field/window", e.g. "delivery/24h" or "fingerprint/1h"
	// Cron is the 5-field schedule (or "@daily"/etc) for a time-triggered
	// automation. It is honored only when Source=="cron" (the cron scheduler in
	// cron.go filters ListEnabledAutomations on that source); it is ignored for
	// webhook routing. Kept on triggerSpec — not a separate column — so the admin
	// UI writes one JSON contract for every trigger kind.
	Cron string `json:"cron"`
}

// filterSpec is one payload predicate. Key is a dotted path into the payload
// JSON (e.g. "label.name", "issue.number", "level"). Op is "=" (string equality)
// or ">="/"≥" (numeric). Value is compared against the extracted payload value.
type filterSpec struct {
	Key   string `json:"key"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// playbookSpec is the parsed shape of automation.playbook_json: the prompt
// template (with {{dotted.path}} vars bound from the delivery payload) plus the
// per-run overrides layered onto the assembled SessionOptions.
type playbookSpec struct {
	Prompt   string  `json:"prompt"`   // template; {{...}} vars resolved against the payload (allowlisted)
	System   string  `json:"system"`   // → SessionOptions.System (override)
	Context  string  `json:"context"`  // appended to SessionOptions.Context
	Model    string  `json:"model"`    // → SessionOptions.Model (override)
	MaxTurns int     `json:"maxTurns"` // → SessionOptions.MaxSteps (override)
	CostCap  float64 `json:"costCap"`  // reserved; not yet plumbed into the runtime (see TODO below)
}

// ── the router (replaces the Phase 2 stub; wired in api.go New) ───────────────

// routeDelivery is the real processDelivery: verified delivery → source scope →
// automation match → dedup → headless run. It is invoked by the async worker
// (webhooks.go) and by restart recovery. On any classification it calls
// SetDeliveryOutcome, which removes the delivery from the unprocessed set; a
// failure to CREATE the run leaves the outcome NULL so restart recovery retries.
func (a *API) routeDelivery(ctx context.Context, id string) {
	dl, ok, err := a.loadDelivery(ctx, id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: load delivery %s: %v\n", id, err)
		return
	}
	if !ok {
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: delivery %s not found\n", id)
		return
	}
	// Idempotency: an already-classified delivery (outcome set) is never
	// re-routed — restart recovery only re-enqueues NULL-outcome rows, but the
	// queue could also hold a stale id.
	if dl.Outcome != nil {
		return
	}
	// Defense in depth: the worker is only ever fed verified deliveries, but a
	// row without signature_ok must never create a run.
	if !dl.SignatureOK {
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: delivery %s not signature-verified; skipping\n", id)
		return
	}

	src, ok, err := a.db.GetWebhookSource(ctx, dl.SourceID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: source lookup for delivery %s: %v\n", id, err)
		return
	}
	if !ok {
		// Source deleted after the delivery landed: nothing to route to.
		a.setOutcome(ctx, id, "no_match", nil)
		return
	}

	// Post-verification parse of the (already trusted) raw body. A non-object
	// or malformed payload routes as an empty object — filters/vars simply miss.
	var payload map[string]any
	if err := json.Unmarshal([]byte(dl.PayloadJSON), &payload); err != nil || payload == nil {
		payload = map[string]any{}
	}

	autos, err := a.db.ListEnabledAutomations(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: list automations for delivery %s: %v\n", id, err)
		return
	}

	// Match: scope (org/project) → provider → event → filters (AND). The first
	// automation passing every gate wins (ListEnabledAutomations is newest-first,
	// so ties resolve to the most recently created). sawCandidate distinguishes
	// "matched the scope+event but failed a filter" (filter_drop) from "nothing
	// even in scope for this provider/event" (no_match).
	var matched *cp.Automation
	var matchedTrig triggerSpec
	sawCandidate := false
	for i := range autos {
		au := autos[i]
		if au.OrgID != src.OrgID {
			continue
		}
		if src.ProjectID != nil && au.ProjectID != *src.ProjectID {
			continue
		}
		var trig triggerSpec
		if au.TriggerJSON != "" {
			if err := json.Unmarshal([]byte(au.TriggerJSON), &trig); err != nil {
				continue // an unparsable trigger can never match
			}
		}
		if trig.Source != "" && !strings.EqualFold(trig.Source, dl.Provider) {
			continue
		}
		if !eventMatches(trig.Event, dl.EventType, payload) {
			continue
		}
		sawCandidate = true
		if !evalFilters(trig.Filters, payload) {
			continue
		}
		matched = &au
		matchedTrig = trig
		break
	}
	if matched == nil {
		outcome := "no_match"
		if sawCandidate {
			outcome = "filter_drop"
		}
		a.setOutcome(ctx, id, outcome, nil)
		return
	}

	// Dedup, using the MATCHED automation's window. Ordered after matching (not
	// before, as the prose lists it) because the dedup window is per-automation
	// and a dedup_drop is only meaningful once an automation would otherwise
	// fire — deriving a key before knowing which automation matched would pick
	// an arbitrary window. A prior in-window delivery with the SAME dedup key
	// that already produced a run (outcome "run:…") suppresses this one.
	if key := dedupKey(matchedTrig.Dedup, dl, payload); key != "" {
		since := time.Now().UTC().Add(-dedupWindow(matchedTrig.Dedup)).Format(time.RFC3339Nano)
		recent, err := a.db.RecentDeliveriesByExternalID(ctx, dl.SourceID, key, since)
		if err != nil {
			fmt.Fprintf(os.Stderr, "carrier: webhook: route: dedup lookup for delivery %s: %v\n", id, err)
			return
		}
		for _, r := range recent {
			if r.ID == dl.ID {
				continue
			}
			if r.Outcome != nil && strings.HasPrefix(*r.Outcome, "run:") {
				a.setOutcome(ctx, id, "dedup_drop", nil)
				return
			}
		}
	}

	runID, err := a.createAutomationRun(ctx, *matched, dl, payload)
	autoID := matched.ID
	if runID != "" {
		// A run row exists — record a terminal outcome even if the prompt submit
		// failed (createAutomationRun already marked that run failed). Re-processing
		// would fork a second session and orphan this one, so never leave NULL once
		// a run exists.
		a.setOutcome(ctx, id, "run:"+runID, &autoID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "carrier: webhook: route: automation %s run %s failed to start for delivery %s: %v\n", matched.ID, runID, id, err)
		}
		return
	}
	if err != nil {
		// No run was created (fork/open failed before any row). Leave the outcome
		// NULL: carrier owns re-processing (Phase 2), so a transient failure is
		// retried by restart recovery rather than silently dropped.
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: automation %s run creation for delivery %s: %v\n", matched.ID, id, err)
	}
}

// setOutcome records a terminal classification, logging (but not surfacing) a
// write error — the delivery stays durable either way.
func (a *API) setOutcome(ctx context.Context, id, outcome string, automationID *string) {
	if err := a.db.SetDeliveryOutcome(ctx, id, outcome, automationID); err != nil {
		fmt.Fprintf(os.Stderr, "carrier: webhook: route: set outcome %q for delivery %s: %v\n", outcome, id, err)
	}
}

// ── run creation (system actor; same pieces as handleCreateSession) ───────────

// createAutomationRun handles a WEBHOOK-triggered run: it resolves the
// automation's project (system actor — no membership gate), parses the playbook,
// renders the prompt from the delivery payload, and delegates the fork → open →
// session-row → run-row → first-turn sequence to launchRun. Returns the run id.
func (a *API) createAutomationRun(ctx context.Context, auto cp.Automation, dl cp.Delivery, payload map[string]any) (string, error) {
	p, err := a.projectByID(ctx, auto.ProjectID)
	if err != nil {
		return "", fmt.Errorf("project lookup: %w", err)
	}
	if p == nil {
		return "", fmt.Errorf("project %s not found", auto.ProjectID)
	}
	var pb playbookSpec
	if auto.PlaybookJSON != "" {
		if err := json.Unmarshal([]byte(auto.PlaybookJSON), &pb); err != nil {
			return "", fmt.Errorf("parse playbook: %w", err)
		}
	}
	autoID := auto.ID
	return a.launchRun(ctx, runLaunch{
		project:       p,
		playbook:      pb,
		policy:        auto.Policy,
		triggerSource: cp.TriggerWebhook,
		triggerRef:    deriveTriggerRef(payload, dl),
		prompt:        renderPrompt(pb.Prompt, payload, dl),
		createdBy:     "system:automation:" + auto.ID,
		title:         "Automation: " + auto.Name,
		automationID:  &autoID,
	})
}

// createCronRun handles a CRON-triggered run: the same launch path as a webhook
// run but with no delivery/payload (template vars render empty) and
// trigger_source=cron. Returns the run id.
func (a *API) createCronRun(ctx context.Context, auto cp.Automation) (string, error) {
	p, err := a.projectByID(ctx, auto.ProjectID)
	if err != nil {
		return "", fmt.Errorf("project lookup: %w", err)
	}
	if p == nil {
		return "", fmt.Errorf("project %s not found", auto.ProjectID)
	}
	var pb playbookSpec
	if auto.PlaybookJSON != "" {
		if err := json.Unmarshal([]byte(auto.PlaybookJSON), &pb); err != nil {
			return "", fmt.Errorf("parse playbook: %w", err)
		}
	}
	autoID := auto.ID
	return a.launchRun(ctx, runLaunch{
		project:       p,
		playbook:      pb,
		policy:        auto.Policy,
		triggerSource: cp.TriggerCron,
		triggerRef:    "cron:" + auto.ID,
		prompt:        renderPrompt(pb.Prompt, map[string]any{}, cp.Delivery{}),
		createdBy:     "system:cron:" + auto.ID,
		title:         "Cron: " + auto.Name,
		automationID:  &autoID,
	})
}

// runLaunch parameterizes the shared headless-run sequence. project must already
// be resolved by the caller (each trigger source authorizes differently: a
// webhook/cron system actor via projectByID, a /v1/runs api-key via
// projectInOrg). playbook carries the per-run overrides; the remaining fields
// name the run row's provenance.
type runLaunch struct {
	project       *projectRow
	playbook      playbookSpec
	policy        string
	triggerSource string
	triggerRef    string  // "" → NULL trigger_ref
	prompt        string  // first turn; "" (or whitespace) → no turn submitted
	createdBy     string  // session.created_by sentinel (audit)
	title         string  // session title
	automationID  *string // nil for /v1/runs (no automation)
}

// launchRun is the single fork → assemble → open → session-row → run-row →
// first-turn sequence shared by every automatic run creator (webhook, cron, and
// the /v1/runs program API). It does NOT reimplement Server.Open — it calls
// a.rt.Open exactly like handleCreateSession — and it is the ONLY place that
// sequence lives, so the three callers cannot drift.
func (a *API) launchRun(ctx context.Context, rl runLaunch) (string, error) {
	if a.rt == nil || a.ws == nil {
		return "", fmt.Errorf("runtime unavailable")
	}
	p := rl.project
	if p == nil {
		return "", fmt.Errorf("project not found")
	}
	if p.Archived {
		return "", fmt.Errorf("project %s archived", p.ID)
	}

	// Fork an isolated working copy (never the base) — same as handleCreateSession.
	forkID := newID()
	wcPath, err := a.ws.Fork(ctx, p.ID, forkID, p.RepoBound)
	if err != nil {
		return "", fmt.Errorf("workspace fork: %w", err)
	}

	opts, asmPlanMode, err := a.assembleSessionOptions(ctx, p)
	if err != nil {
		_ = os.RemoveAll(wcPath)
		return "", fmt.Errorf("config assembly: %w", err)
	}
	opts.Cwd = wcPath
	opts.PlanMode = asmPlanMode

	// Playbook overrides layered onto the assembled options.
	pb := rl.playbook
	if pb.System != "" {
		opts.System = pb.System
	}
	if pb.Context != "" {
		if opts.Context != "" {
			opts.Context += "\n\n" + pb.Context
		} else {
			opts.Context = pb.Context
		}
	}
	if pb.Model != "" {
		opts.Model = pb.Model
	}
	if pb.MaxTurns != 0 {
		opts.MaxSteps = pb.MaxTurns
	}
	// TODO(plan 03/04): pb.CostCap is not plumbed — SessionOptions has no cost
	// ceiling and the runtime enforces none; wiring it needs a server-side budget
	// field (out of scope for internal/api). Recorded on the struct for Phase 4.
	applyPolicy(rl.policy, &opts)

	sid, err := a.rt.Open(ctx, a.tenant, opts)
	if err != nil {
		_ = os.RemoveAll(wcPath)
		return "", fmt.Errorf("session open: %w", err)
	}

	now := nowFn()
	branch := "carrier/" + forkID
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO session (id, project_id, title, status, plan_mode, created_by, archived, working_copy_path, working_branch, created_at)
		 VALUES (?, ?, ?, 'running', ?, ?, 0, ?, ?, ?)`),
		sid, p.ID, rl.title, boolInt(opts.PlanMode), rl.createdBy, wcPath, branch, now,
	); err != nil {
		return "", fmt.Errorf("session insert: %w", err)
	}

	runID := newID()
	var triggerRef *string
	if rl.triggerRef != "" {
		triggerRef = &rl.triggerRef
	}
	if err := a.db.CreateRun(ctx, cp.Run{
		ID: runID, ProjectID: p.ID, SessionID: &sid,
		TriggerSource: rl.triggerSource, TriggerRef: triggerRef,
		Status:    cp.RunRunning,
		CreatedAt: now, StartedAt: &now,
		AutomationID: rl.automationID,
	}); err != nil {
		return "", fmt.Errorf("run insert: %w", err)
	}

	// Inject the prompt as the first turn. The prompt IS the work — without it the
	// session sits idle and onSessionEnd would finalize the run as succeeded. On
	// submit failure, mark the run failed (terminal, so onSessionEnd skips it) and
	// interrupt the session, then return the runID with an error: the caller
	// records a terminal outcome (a run row exists — do not re-process, which
	// would orphan this one).
	if strings.TrimSpace(rl.prompt) != "" {
		if err := a.rt.SubmitTurn(ctx, sid, rl.prompt, false, server.TurnOptions{}); err != nil {
			if serr := a.db.SetRunStatus(ctx, runID, cp.RunFailed); serr != nil {
				fmt.Fprintf(os.Stderr, "carrier: run: mark run %s failed: %v\n", runID, serr)
			}
			_ = a.rt.Interrupt(ctx, sid)
			return runID, fmt.Errorf("submit prompt: %w", err)
		}
	}
	return runID, nil
}

// projectByID loads a project row WITHOUT a membership gate — the webhook path
// is a system actor scoped by the automation's own project_id (the signature at
// ingress is the authorization), so there is no account to check membership for.
func (a *API) projectByID(ctx context.Context, id string) (*projectRow, error) {
	row := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT `+projectColumns+` FROM project WHERE id = ? LIMIT 1`), id)
	p, err := scanProject(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// loadDelivery reads one delivery row by id. deliveries.go has no single-row
// getter and cp is out of scope for Phase 3, so this uses a raw cp.DB query in
// the api layer (allowed; onSessionEnd and assembly do the same).
func (a *API) loadDelivery(ctx context.Context, id string) (cp.Delivery, bool, error) {
	var dl cp.Delivery
	var sigOK int64
	err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT id, source_id, provider, received_at, signature_ok, event_type, external_id, payload_json, outcome, automation_id
		 FROM delivery WHERE id = ?`), id).Scan(
		&dl.ID, &dl.SourceID, &dl.Provider, &dl.ReceivedAt, &sigOK,
		&dl.EventType, &dl.ExternalID, &dl.PayloadJSON, &dl.Outcome, &dl.AutomationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return cp.Delivery{}, false, nil
	}
	if err != nil {
		return cp.Delivery{}, false, fmt.Errorf("load delivery: %w", err)
	}
	dl.SignatureOK = sigOK != 0
	return dl, true, nil
}

// ── matching helpers ──────────────────────────────────────────────────────────

// eventMatches reports whether a trigger's event constraint is satisfied. An
// empty constraint matches anything. "issues" matches delivery event_type
// "issues". "issues.labeled" (or "issues/labeled") additionally requires the
// payload's "action" to equal "labeled" — the GitHub convention where the coarse
// event is a header and the action is in the body.
func eventMatches(triggerEvent, deliveryEvent string, payload map[string]any) bool {
	if triggerEvent == "" {
		return true
	}
	te := strings.ReplaceAll(triggerEvent, "/", ".")
	base, action, hasAction := strings.Cut(te, ".")
	if !strings.EqualFold(base, deliveryEvent) {
		return false
	}
	if !hasAction {
		return true
	}
	got, _ := extractString(payload, "action")
	return strings.EqualFold(action, got)
}

// evalFilters evaluates the AND-list of predicates against the payload. A
// missing key or an unknown operator fails the filter (fail-closed).
func evalFilters(filters []filterSpec, payload map[string]any) bool {
	for _, f := range filters {
		got, ok := extractString(payload, f.Key)
		if !ok {
			return false
		}
		switch f.Op {
		case "", "=", "==", "eq":
			if got != f.Value {
				return false
			}
		case ">=", "≥", "gte":
			gf, err1 := strconv.ParseFloat(strings.TrimSpace(got), 64)
			vf, err2 := strconv.ParseFloat(strings.TrimSpace(f.Value), 64)
			if err1 != nil || err2 != nil || gf < vf {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// extractValue walks a dotted path (a.b.c) through nested JSON objects.
func extractValue(m map[string]any, path string) (any, bool) {
	var cur any = m
	for _, part := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// extractString resolves a dotted path to its string form (numbers/bools
// stringified; JSON null → ""). ok is false only when the path is absent.
func extractString(m map[string]any, path string) (string, bool) {
	v, ok := extractValue(m, path)
	if !ok {
		return "", false
	}
	switch t := v.(type) {
	case string:
		return t, true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(t), true
	case nil:
		return "", true
	default:
		return fmt.Sprintf("%v", t), true
	}
}

// ── dedup key/window derivation ───────────────────────────────────────────────

// splitDedup parses a "field/window" dedup spec into its parts (both trimmed).
func splitDedup(spec string) (field, window string) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", ""
	}
	field, window, _ = strings.Cut(spec, "/")
	return strings.TrimSpace(field), strings.TrimSpace(window)
}

// dedupKey derives the value used to detect a repeat. The default field
// ("delivery"/"external_id"/empty) keys off the delivery's stored external_id —
// the provider's stable delivery/request id (GitHub's X-GitHub-Delivery is
// constant across redeliveries, so redeliveries dedup naturally). A custom field
// is read from the payload; note that RecentDeliveriesByExternalID matches the
// external_id COLUMN, so payload-field dedup only fires when that field equals
// the stored external_id (a documented limitation — a distinct fingerprint index
// would need a new cp query, out of scope for Phase 3).
func dedupKey(spec string, dl cp.Delivery, payload map[string]any) string {
	field, _ := splitDedup(spec)
	switch field {
	case "", "delivery", "external_id", "external-id":
		if dl.ExternalID != nil {
			return *dl.ExternalID
		}
		return ""
	default:
		v, _ := extractString(payload, field)
		return v
	}
}

// dedupWindow parses the window part of a dedup spec, defaulting to 24h.
func dedupWindow(spec string) time.Duration {
	_, window := splitDedup(spec)
	if d, ok := parseWindow(window); ok {
		return d
	}
	return 24 * time.Hour
}

// parseWindow parses a Go duration, additionally accepting a "d" (day) suffix
// that time.ParseDuration rejects (e.g. "7d").
func parseWindow(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil {
			return time.Duration(n) * 24 * time.Hour, true
		}
		return 0, false
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d, true
	}
	return 0, false
}

// ── playbook prompt binding (allowlist + sanitizer: injection mitigation) ─────

// promptVarAllowlist is the CLOSED set of payload paths a playbook prompt
// template may interpolate. Anything outside this set (any other {{...}}) is
// dropped, so a crafted payload cannot smuggle arbitrary fields — and every
// bound value is length-capped + control-char-stripped by sanitizeVar. This is
// the primary prompt-injection mitigation: the payload is attacker-influenced
// even though its signature is valid, so only a curated, bounded projection of
// it ever reaches the model prompt. The gate policies (applyPolicy) are the
// second line of defense for what the resulting run may DO.
var promptVarAllowlist = map[string]bool{
	// GitHub issues/PRs.
	"issue.number": true, "issue.title": true, "issue.body": true,
	"issue.html_url": true, "issue.url": true,
	"label.name":           true,
	"repository.full_name": true, "repository.name": true, "repository.html_url": true,
	"pull_request.number": true, "pull_request.title": true, "pull_request.html_url": true,
	// Sentry.
	"data.issue.id": true, "data.issue.title": true, "data.issue.culprit": true,
	"level": true, "message": true,
}

// promptVarRe matches {{ dotted.path }} with optional surrounding whitespace.
var promptVarRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.]+)\s*\}\}`)

const maxPromptVarLen = 500

// renderPrompt binds {{...}} template vars in a playbook prompt from the
// delivery. Synthetic vars: {{event}} (delivery event_type), {{delivery}}
// (external id). All other vars must be in promptVarAllowlist; unknown vars
// render as empty. Every bound value is sanitized (see sanitizeVar).
func renderPrompt(template string, payload map[string]any, dl cp.Delivery) string {
	if template == "" {
		return ""
	}
	return promptVarRe.ReplaceAllStringFunc(template, func(m string) string {
		sub := promptVarRe.FindStringSubmatch(m)
		if sub == nil {
			return ""
		}
		key := sub[1]
		var raw string
		switch key {
		case "event":
			raw = dl.EventType
		case "delivery":
			if dl.ExternalID != nil {
				raw = *dl.ExternalID
			}
		default:
			if promptVarAllowlist[key] {
				raw, _ = extractString(payload, key)
			}
		}
		return sanitizeVar(raw)
	})
}

// sanitizeVar bounds an interpolated value: control characters (including
// newlines and tabs) collapse to single spaces so a payload value cannot inject
// extra prompt lines, and the result is truncated to maxPromptVarLen.
func sanitizeVar(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= maxPromptVarLen {
			break
		}
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// deriveTriggerRef picks the most useful external reference for the run's
// trigger_ref (an issue/PR URL if present, else the delivery id).
func deriveTriggerRef(payload map[string]any, dl cp.Delivery) string {
	for _, path := range []string{"issue.html_url", "pull_request.html_url", "issue.url", "repository.html_url"} {
		if v, ok := extractString(payload, path); ok && v != "" {
			return v
		}
	}
	if dl.ExternalID != nil && *dl.ExternalID != "" {
		return *dl.ExternalID
	}
	return dl.ID
}

// ── policy → permissions mapping ──────────────────────────────────────────────

// applyPolicy maps automation.policy onto the session's permission rules.
//
//   - "auto" (or ""): fully autonomous — no gate rule added; the assembled
//     project rules stand as-is.
//   - any gate_* policy: a coarse ask-all rule is APPENDED. Because the runtime
//     resolves same-source rules with a last-match tiebreak (perm.NewRuleSet,
//     all SessionOptions.Permissions are SourceProject — cmd/carrier/session.go:104-111),
//     an appended {"*","*","ask"} overrides earlier allow rules, so every tool
//     call surfaces an approval_request through the HITL approver the runtime
//     already wires per session (internal/server/server.go:456-467). A human or
//     the /approvals API can then approve.
//
// TODO(plan 03/04): distinguishing gate_pr / gate_merge / gate_writes (gate only
// at PR/merge/write time) needs the engine's tool-action taxonomy (internal/perm
// classifier) and the pending GitHub-App PR tool (plan 02 U6) to name the exact
// action to gate. Those live below internal/api and must not be invented here;
// the coarse ask-all is the safe conservative default until then.
func applyPolicy(policy string, opts *server.SessionOptions) {
	switch policy {
	case "", "auto":
		// autonomous: no gate.
	default:
		opts.Permissions = append(opts.Permissions, server.PermissionSpec{
			Action: "*", Pattern: "*", Effect: "ask",
		})
	}
}
