package cp

// Persisted usage accounting (plan 02 Phase U4 step 3). The BFF's UsageStore
// (web/apps/bff/src/usage.ts) tallied per-session token usage in memory only
// — a known gap called out in plan 02 Phase 0. Here usage lives in the usage
// table so rollups survive restarts.
//
// Granularity note: the runtime currently exposes only a per-session
// cumulative cost via the Store's index metadata (store.SessionMeta.Cost) —
// nothing writes per-turn token counts anywhere the control plane can read
// them after the fact (the SSE usage/step_finish frames exist on the wire,
// internal/server/server.go:899-903, but the control plane no longer relays
// that stream, and obs.CostAccumulator is not wired into the serve path). So
// RecordSessionUsage is an UPSERT keyed by session_id: one row per session
// holding the latest cumulative totals, refreshed at every session end.
// TODO(plan 02 U6): per-turn usage rows (real input/output token counts and
// model attribution) need the flight → store usage plumbing scheduled for U6.

import (
	"context"
	"fmt"
)

// UsageRecord is one session's cumulative usage row.
type UsageRecord struct {
	ID           string
	OrgID        string
	ProjectID    string
	SessionID    string
	Model        string // "" until per-turn attribution exists (U6)
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	CreatedAt    string
}

// UsageTotals is an aggregate over usage rows. Field names mirror the BFF's
// UsageSchema (contract index.ts:217-223) minus the cache-token classes,
// which the usage table does not track yet (U6).
type UsageTotals struct {
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
}

// UsageByKey is one group of an aggregate (by project id or by model).
type UsageByKey struct {
	Key string
	UsageTotals
}

// RecordSessionUsage upserts the session's cumulative usage row. A session
// can end more than once (resume-on-demand revives the same sid), and the
// source metric (SessionMeta.Cost) is cumulative — so the row is replaced,
// never summed, to keep org/project aggregates honest across resumes.
func (d *DB) RecordSessionUsage(ctx context.Context, r UsageRecord) error {
	if r.OrgID == "" || r.ProjectID == "" || r.SessionID == "" {
		return fmt.Errorf("cp: record usage: org_id, project_id and session_id are required")
	}
	if r.CreatedAt == "" {
		r.CreatedAt = Now()
	}
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE usage SET model = ?, input_tokens = ?, output_tokens = ?, cost_usd = ? WHERE session_id = ?`),
		r.Model, r.InputTokens, r.OutputTokens, r.CostUSD, r.SessionID,
	)
	if err != nil {
		return fmt.Errorf("cp: record usage: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return nil
	}
	if r.ID == "" {
		return fmt.Errorf("cp: record usage: id is required for a new row")
	}
	if _, err := d.ExecContext(ctx, d.Rebind(
		`INSERT INTO usage (id, org_id, project_id, session_id, model, input_tokens, output_tokens, cost_usd, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		r.ID, r.OrgID, r.ProjectID, r.SessionID, r.Model,
		r.InputTokens, r.OutputTokens, r.CostUSD, r.CreatedAt,
	); err != nil {
		return fmt.Errorf("cp: record usage: %w", err)
	}
	return nil
}

// usageTotalsQuery sums usage rows matching `where` (a single ?-placeholder
// condition). COALESCE keeps an empty match a zero row instead of NULL.
func (d *DB) usageTotals(ctx context.Context, where string, arg any) (UsageTotals, error) {
	var t UsageTotals
	err := d.QueryRowContext(ctx, d.Rebind(
		`SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0), COALESCE(SUM(cost_usd), 0)
		 FROM usage WHERE `+where), arg,
	).Scan(&t.InputTokens, &t.OutputTokens, &t.CostUSD)
	if err != nil {
		return UsageTotals{}, fmt.Errorf("cp: usage totals: %w", err)
	}
	return t, nil
}

// usageGrouped aggregates usage rows for one org grouped by `groupCol`.
func (d *DB) usageGrouped(ctx context.Context, orgID, groupCol string) ([]UsageByKey, error) {
	rows, err := d.QueryContext(ctx, d.Rebind(
		`SELECT `+groupCol+`, COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0), COALESCE(SUM(cost_usd), 0)
		 FROM usage WHERE org_id = ? GROUP BY `+groupCol+` ORDER BY `+groupCol), orgID)
	if err != nil {
		return nil, fmt.Errorf("cp: usage by %s: %w", groupCol, err)
	}
	defer rows.Close()
	var out []UsageByKey
	for rows.Next() {
		var g UsageByKey
		if err := rows.Scan(&g.Key, &g.InputTokens, &g.OutputTokens, &g.CostUSD); err != nil {
			return nil, fmt.Errorf("cp: usage by %s: %w", groupCol, err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cp: usage by %s: %w", groupCol, err)
	}
	return out, nil
}

// OrgUsage returns the org-wide totals plus per-project and per-model
// aggregates. The totals mirror the BFF's org rollup (orgs.ts:42-59); the
// breakdowns are the plan's "aggregate by project/model" addition.
func (d *DB) OrgUsage(ctx context.Context, orgID string) (UsageTotals, []UsageByKey, []UsageByKey, error) {
	totals, err := d.usageTotals(ctx, "org_id = ?", orgID)
	if err != nil {
		return UsageTotals{}, nil, nil, err
	}
	byProject, err := d.usageGrouped(ctx, orgID, "project_id")
	if err != nil {
		return UsageTotals{}, nil, nil, err
	}
	byModel, err := d.usageGrouped(ctx, orgID, "model")
	if err != nil {
		return UsageTotals{}, nil, nil, err
	}
	return totals, byProject, byModel, nil
}

// ProjectUsage returns the project rollup (BFF projects.ts:389-398).
func (d *DB) ProjectUsage(ctx context.Context, projectID string) (UsageTotals, error) {
	return d.usageTotals(ctx, "project_id = ?", projectID)
}

// SessionUsage returns one session's usage (BFF sessions.ts:275-279; zeros
// when nothing recorded).
func (d *DB) SessionUsage(ctx context.Context, sessionID string) (UsageTotals, error) {
	return d.usageTotals(ctx, "session_id = ?", sessionID)
}
