package api

// /v1/runs — the programmatic run-trigger API (plan 03 Phase 4). This is a
// THIRD, distinct authentication path that coexists with the other two:
//
//   - /api/*        cookie auth (signed session cookie → account → membership).
//                   The browser control plane. See RequireAuth + authz.go.
//   - /v1/*         server bearer-token auth (CARRIER_TOKEN → tenant "default").
//                   The machine session API in internal/server, untouched here.
//   - /v1/runs      api-key bearer auth (Authorization: Bearer <key> →
//                   sha256(key) → api_key row → org + scopes). THIS file.
//
// The three never overlap: /v1/runs is mounted (in cmd/carrier/main.go) as its
// own subtree BEFORE the server's /v1/, exactly like /v1/webhooks/, so the
// server's bearer middleware never sees these requests; and it is outside /api,
// so RequireAuth never sees them either. An api key authorizes an ORG (not an
// account and not a tenant), and every project it can reach must belong to that
// org (projectInOrg) — so an api key can never trigger runs in another org's
// project.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/wickedev/carrier/internal/cp"
)

// hashAPIKey is the one-way digest stored in api_key.key_hash. The plaintext key
// is shown once at creation and never persisted; every request re-derives this
// digest from the presented bearer token and looks the row up by it.
func hashAPIKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// keyScopes parses the opaque scopes_json blob into a set.
func keyScopes(k cp.APIKey) map[string]bool {
	out := map[string]bool{}
	if k.ScopesJSON == "" {
		return out
	}
	var list []string
	if err := json.Unmarshal([]byte(k.ScopesJSON), &list); err != nil {
		return out
	}
	for _, s := range list {
		out[strings.TrimSpace(s)] = true
	}
	return out
}

// authAPIKey resolves + authorizes the bearer api key for the required scope. It
// writes the error response itself (401 for missing/invalid/revoked, 403 for a
// missing scope) and returns nil when it has already answered. On success it
// stamps last_used_at (best-effort) and returns the key.
func (a *API) authAPIKey(w http.ResponseWriter, r *http.Request, scope string) *cp.APIKey {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	token := strings.TrimSpace(strings.TrimPrefix(h, prefix))
	if token == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	key, ok, err := a.db.GetAPIKeyByHash(r.Context(), hashAPIKey(token))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "key_lookup_failed")
		return nil
	}
	if !ok || key.RevokedAt != nil {
		// Unknown or revoked key → 401 (do not distinguish, to avoid an oracle).
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	if !keyScopes(key)[scope] {
		writeError(w, http.StatusForbidden, "forbidden")
		return nil
	}
	if err := a.db.TouchAPIKeyLastUsed(r.Context(), key.ID); err != nil {
		// Non-fatal: the request is authorized regardless of the audit stamp.
		fmt.Fprintf(os.Stderr, "carrier: api: touch api key %s last_used: %v\n", key.ID, err)
	}
	return &key
}

// projectInOrg loads a project by id and returns it only if it belongs to orgID
// (nil = missing OR cross-org, so callers 404 without leaking existence).
func (a *API) projectInOrg(ctx context.Context, projectID, orgID string) (*projectRow, error) {
	p, err := a.projectByID(ctx, projectID)
	if err != nil || p == nil {
		return nil, err
	}
	if p.OrgID != orgID {
		return nil, nil
	}
	return p, nil
}

// programRunRequest is the POST /v1/runs body.
type programRunRequest struct {
	Project  string  `json:"project"`  // project id (must belong to the key's org)
	Prompt   string  `json:"prompt"`   // first turn; required
	Model    string  `json:"model"`    // optional SessionOptions.Model override
	CostCap  float64 `json:"costCap"`  // reserved; not plumbed (see launchRun TODO)
	MaxTurns int     `json:"maxTurns"` // optional SessionOptions.MaxSteps override
	Policy   string  `json:"policy"`   // auto | gate_* (applyPolicy)
}

// handleCreateProgramRun is POST /v1/runs: create a headless run in a project of
// the key's org, trigger_source=api.
func (a *API) handleCreateProgramRun(w http.ResponseWriter, r *http.Request) {
	key := a.authAPIKey(w, r, "runs:write")
	if key == nil {
		return
	}
	var body programRunRequest
	if err := readJSON(r, &body); err != nil || body.Project == "" || strings.TrimSpace(body.Prompt) == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if a.rt == nil || a.ws == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	p, err := a.projectInOrg(r.Context(), body.Project, key.OrgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project_lookup_failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	runID, err := a.launchRun(r.Context(), runLaunch{
		project:       p,
		playbook:      playbookSpec{Model: body.Model, MaxTurns: body.MaxTurns, CostCap: body.CostCap},
		policy:        body.Policy,
		triggerSource: cp.TriggerAPI,
		triggerRef:    "apikey:" + key.ID,
		prompt:        body.Prompt,
		createdBy:     "apikey:" + key.ID,
		title:         "API run",
		automationID:  nil,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run_create_failed: "+err.Error())
		return
	}
	run, _, err := a.db.GetRun(r.Context(), runID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run_lookup_failed")
		return
	}
	writeJSON(w, http.StatusCreated, toRunDTO(run))
}

// handleGetProgramRun is GET /v1/runs/{id}: poll one run's status. The run must
// live in a project of the key's org.
func (a *API) handleGetProgramRun(w http.ResponseWriter, r *http.Request) {
	key := a.authAPIKey(w, r, "runs:read")
	if key == nil {
		return
	}
	run, ok, err := a.db.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "run_lookup_failed")
		return
	}
	if ok {
		p, perr := a.projectInOrg(r.Context(), run.ProjectID, key.OrgID)
		if perr != nil {
			writeError(w, http.StatusInternalServerError, "project_lookup_failed")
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

// handleListProgramRuns is GET /v1/runs?automation=<id>&project=<id>: run
// history. An automation filter narrows to that automation's project (verified
// in the key's org); a project filter lists that project's runs; without either
// it lists runs across every project in the key's org.
func (a *API) handleListProgramRuns(w http.ResponseWriter, r *http.Request) {
	key := a.authAPIKey(w, r, "runs:read")
	if key == nil {
		return
	}
	ctx := r.Context()
	status := r.URL.Query().Get("status")

	// automation filter: resolve its project (must be in the key's org).
	if autoID := r.URL.Query().Get("automation"); autoID != "" {
		au, ok, err := a.db.GetAutomation(ctx, autoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "automation_lookup_failed")
			return
		}
		if !ok || au.OrgID != key.OrgID {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		runs, err := a.db.ListRuns(ctx, au.ProjectID, status)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "run_lookup_failed")
			return
		}
		out := make([]runDTO, 0, len(runs))
		for _, run := range runs {
			if run.AutomationID != nil && *run.AutomationID == autoID {
				out = append(out, toRunDTO(run))
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// project filter: verify it is in the key's org.
	if projectID := r.URL.Query().Get("project"); projectID != "" {
		p, err := a.projectInOrg(ctx, projectID, key.OrgID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "project_lookup_failed")
			return
		}
		if p == nil {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		runs, err := a.db.ListRuns(ctx, p.ID, status)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "run_lookup_failed")
			return
		}
		out := make([]runDTO, 0, len(runs))
		for _, run := range runs {
			out = append(out, toRunDTO(run))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// No filter: every project in the org.
	pids, err := a.projectIDsForOrg(ctx, key.OrgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project_lookup_failed")
		return
	}
	out := make([]runDTO, 0)
	for _, pid := range pids {
		runs, err := a.db.ListRuns(ctx, pid, status)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "run_lookup_failed")
			return
		}
		for _, run := range runs {
			out = append(out, toRunDTO(run))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// projectIDsForOrg lists the ids of every (non-archived-agnostic) project in an
// org — a raw cp.DB query in the api layer (cp has no such helper and is out of
// scope here; the loadDelivery precedent applies).
func (a *API) projectIDsForOrg(ctx context.Context, orgID string) ([]string, error) {
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT id FROM project WHERE org_id = ? ORDER BY created_at DESC`), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ProgramHandler returns the /v1/runs mux (api-key bearer auth, enforced per
// handler). Mounted in cmd/carrier/main.go as its own subtree BEFORE the
// server's /v1/, so it is never wrapped in the server's bearer middleware.
func (a *API) ProgramHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", a.handleCreateProgramRun)
	mux.HandleFunc("GET /v1/runs", a.handleListProgramRuns)
	mux.HandleFunc("GET /v1/runs/{id}", a.handleGetProgramRun)
	return mux
}

// newRawKey mints a fresh plaintext api key ("ck_" + 32 random hex bytes). Shown
// to the creator once; only its hash is stored.
func newRawKey() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is catastrophic and unrecoverable — same posture as
		// newID().
		panic("api: cannot generate api key: " + err.Error())
	}
	return "ck_" + hex.EncodeToString(b[:])
}

// newSigningSecret mints a fresh webhook signing secret (64 random hex chars).
func newSigningSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("api: cannot generate signing secret: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
