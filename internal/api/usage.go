package api

// Usage endpoints + recording (plan 02 Phase U4 step 3). The BFF accumulated
// usage in memory off the SSE relay (usage.ts UsageStore fed from
// usage/step_finish frames, sessions.ts:205-207) and exposed rollups at
// /orgs/:org/usage, /projects/:id/usage, /sessions/:id/usage — all lost on
// restart, a known gap. Here usage is persisted in the cp usage table.
//
// Recording source — what exists today, and what was chosen:
//   - The SSE stream DOES carry per-turn usage frames (the /v1 DTO maps
//     agent.EvUsage/EvStepFinish token fields, internal/server/server.go:
//     899-903), but the unified control plane no longer relays that stream —
//     it hands the ResponseWriter to the runtime — so tapping it would mean
//     new plumbing, which plan U4 forbids ("do NOT build new plumbing").
//   - The Store's index metadata has a per-session cumulative Cost field
//     (store.SessionMeta.Cost, internal/store/store.go:98). NOTE, honestly:
//     nothing in the serve path writes it yet (obs.CostAccumulator exists but
//     is unwired), so recorded cost is 0.0 until that lands.
//
// Chosen: record at the session-end hook from SessionMeta.Cost via the
// Store's Index (wired by main through SetUsageIndex — internal/server stays
// untouched). One cumulative row per session, upserted so resume→end cycles
// never double-count.
// TODO(plan 02 U6): per-turn granularity — real input/output token counts and
// model attribution need the flight→store usage plumbing scheduled for U6;
// the usage table already carries the columns.

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/store"
)

// UsageIndex is the slice of store.Index the usage recorder needs. main wires
// the runtime Store's Index() here; tests substitute a fake.
type UsageIndex interface {
	Get(ctx context.Context, sid store.SessionID) (store.SessionMeta, bool, error)
}

// SetUsageIndex attaches the session-metadata index used to price a session
// at end time. Optional: without it, usage rows record zero cost.
func (a *API) SetUsageIndex(idx UsageIndex) { a.usageIdx = idx }

// recordSessionUsage persists the session's cumulative usage row at session
// end (called from onSessionEnd).
func (a *API) recordSessionUsage(ctx context.Context, sid string) {
	var projectID, orgID string
	err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT s.project_id, p.org_id FROM session s JOIN project p ON p.id = s.project_id
		 WHERE s.id = ? LIMIT 1`), sid).Scan(&projectID, &orgID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carrier: api: usage %s: session lookup: %v\n", sid, err)
		return
	}
	cost := 0.0
	if a.usageIdx != nil {
		if meta, ok, err := a.usageIdx.Get(ctx, store.SessionID(sid)); err != nil {
			fmt.Fprintf(os.Stderr, "carrier: api: usage %s: index get: %v\n", sid, err)
		} else if ok {
			cost = meta.Cost
		}
	}
	if err := a.db.RecordSessionUsage(ctx, cp.UsageRecord{
		ID: newID(), OrgID: orgID, ProjectID: projectID, SessionID: sid,
		CostUSD: cost,
		// Model + token counts stay zero until per-turn plumbing (U6, see the
		// header note).
	}); err != nil {
		fmt.Fprintf(os.Stderr, "carrier: api: usage %s: record: %v\n", sid, err)
	}
}

// usageDTO mirrors the BFF's UsageSchema (contract index.ts:217-223). The
// cache-token classes are not persisted yet (U6), so they are always 0 —
// kept in the shape so the web client's contract is unchanged.
type usageDTO struct {
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	CacheReadTokens  int64   `json:"cacheReadTokens"`
	CacheWriteTokens int64   `json:"cacheWriteTokens"`
	CostUSD          float64 `json:"costUsd"`
}

func toUsageDTO(t cp.UsageTotals) usageDTO {
	return usageDTO{InputTokens: t.InputTokens, OutputTokens: t.OutputTokens, CostUSD: t.CostUSD}
}

// usageGroupDTO is one aggregate group of the org breakdowns.
type usageGroupDTO struct {
	Key string `json:"key"`
	usageDTO
}

func toUsageGroups(groups []cp.UsageByKey) []usageGroupDTO {
	out := make([]usageGroupDTO, 0, len(groups))
	for _, g := range groups {
		out = append(out, usageGroupDTO{Key: g.Key, usageDTO: toUsageDTO(g.UsageTotals)})
	}
	return out
}

// handleOrgUsage is GET /api/orgs/{org}/usage: the BFF's org rollup shape
// (orgs.ts:42-59) extended with the plan's by-project/by-model aggregates.
func (a *API) handleOrgUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org, _, err := a.resolveOrg(ctx, AccountFrom(ctx).ID, r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	totals, byProject, byModel, err := a.db.OrgUsage(ctx, org.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "usage lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		usageDTO
		ByProject []usageGroupDTO `json:"byProject"`
		ByModel   []usageGroupDTO `json:"byModel"`
	}{toUsageDTO(totals), toUsageGroups(byProject), toUsageGroups(byModel)})
}

// handleProjectUsage is GET /api/projects/{id}/usage (projects.ts:388-398).
func (a *API) handleProjectUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _, err := a.resolveProject(ctx, AccountFrom(ctx).ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	totals, err := a.db.ProjectUsage(ctx, p.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "usage lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, toUsageDTO(totals))
}

// handleSessionUsage is GET /api/sessions/{id}/usage (sessions.ts:274-279).
func (a *API) handleSessionUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess, _, _, err := a.resolveSession(ctx, AccountFrom(ctx).ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	totals, err := a.db.SessionUsage(ctx, sess.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "usage lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, toUsageDTO(totals))
}
