package cp

// Run CRUD: execution records for the automation surface (plan 02 Phase U3;
// spec inherited from plan 01 Phase 4). A run tracks one triggered execution
// of a project session: who/what triggered it, its lifecycle status, and its
// outcome. The BFF never had this table — it is new in the Go control plane.

import (
	"context"
	"database/sql"
	"fmt"
)

// Run statuses. Transitions are stamped by SetRunStatus: entering
// RunRunning records started_at (once); entering a terminal status records
// finished_at (once).
const (
	RunQueued           = "queued"
	RunRunning          = "running"
	RunAwaitingApproval = "awaiting_approval"
	RunSucceeded        = "succeeded"
	RunFailed           = "failed"
	RunAborted          = "aborted"
)

// Run trigger sources.
const (
	TriggerManual  = "manual"
	TriggerAPI     = "api"
	TriggerWebhook = "webhook"
	TriggerCron    = "cron"
)

// triggerSources is the set of valid run trigger sources.
var triggerSources = map[string]bool{
	TriggerManual: true, TriggerAPI: true, TriggerWebhook: true, TriggerCron: true,
}

// runStatuses is the set of valid run statuses; the terminal ones stamp
// finished_at.
var runStatuses = map[string]bool{
	RunQueued: false, RunRunning: false, RunAwaitingApproval: false,
	RunSucceeded: true, RunFailed: true, RunAborted: true,
}

// Run is one row of the run table. Nullable columns are pointers (nil = SQL
// NULL); timestamps are TEXT RFC 3339 per the schema conventions (see Now()).
type Run struct {
	ID            string
	ProjectID     string
	SessionID     *string // nil until the run's session is opened
	TriggerSource string  // TriggerManual | TriggerAPI | TriggerWebhook | TriggerCron
	TriggerRef    *string // e.g. the API key id or webhook delivery id
	Status        string
	CreatedAt     string
	StartedAt     *string
	FinishedAt    *string
	CostUSD       *float64
	OutcomeJSON   *string
	AutomationID  *string // nil unless a webhook/cron automation created this run
}

// CreateRun inserts r. Empty CreatedAt defaults to Now(); empty Status
// defaults to RunQueued. ID, ProjectID, and a valid TriggerSource are
// required.
func (d *DB) CreateRun(ctx context.Context, r Run) error {
	if r.ID == "" || r.ProjectID == "" {
		return fmt.Errorf("cp: create run: id and project_id are required")
	}
	if !triggerSources[r.TriggerSource] {
		return fmt.Errorf("cp: create run: invalid trigger_source %q", r.TriggerSource)
	}
	if r.Status == "" {
		r.Status = RunQueued
	}
	if _, ok := runStatuses[r.Status]; !ok {
		return fmt.Errorf("cp: create run: invalid status %q", r.Status)
	}
	if r.CreatedAt == "" {
		r.CreatedAt = Now()
	}
	_, err := d.ExecContext(ctx, d.Rebind(
		`INSERT INTO run (id, project_id, session_id, trigger_source, trigger_ref, status, created_at, started_at, finished_at, cost_usd, outcome_json, automation_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		r.ID, r.ProjectID, r.SessionID, r.TriggerSource, r.TriggerRef,
		r.Status, r.CreatedAt, r.StartedAt, r.FinishedAt, r.CostUSD, r.OutcomeJSON, r.AutomationID,
	)
	if err != nil {
		return fmt.Errorf("cp: create run: %w", err)
	}
	return nil
}

const runColumns = `id, project_id, session_id, trigger_source, trigger_ref, status, created_at, started_at, finished_at, cost_usd, outcome_json, automation_id`

// scanRun scans one run row from a *sql.Row or *sql.Rows.
func scanRun(scan func(dest ...any) error) (Run, error) {
	var r Run
	err := scan(
		&r.ID, &r.ProjectID, &r.SessionID, &r.TriggerSource, &r.TriggerRef,
		&r.Status, &r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.CostUSD, &r.OutcomeJSON, &r.AutomationID,
	)
	return r, err
}

// GetRun returns the run by id; ok is false when it does not exist.
func (d *DB) GetRun(ctx context.Context, id string) (Run, bool, error) {
	row := d.QueryRowContext(ctx, d.Rebind(
		`SELECT `+runColumns+` FROM run WHERE id = ?`), id)
	r, err := scanRun(row.Scan)
	if err == sql.ErrNoRows {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, fmt.Errorf("cp: get run: %w", err)
	}
	return r, true, nil
}

// ListRuns returns the project's runs, newest first (served by the
// (project_id, created_at) index). An empty statusFilter returns every
// status.
func (d *DB) ListRuns(ctx context.Context, projectID, statusFilter string) ([]Run, error) {
	q := `SELECT ` + runColumns + ` FROM run WHERE project_id = ?`
	args := []any{projectID}
	if statusFilter != "" {
		q += ` AND status = ?`
		args = append(args, statusFilter)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := d.QueryContext(ctx, d.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("cp: list runs: %w", err)
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("cp: list runs: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cp: list runs: %w", err)
	}
	return out, nil
}

// SetRunStatus transitions the run to status and stamps the lifecycle
// timestamps: entering RunRunning sets started_at once (a re-entry — e.g.
// awaiting_approval → running — keeps the original start); entering a
// terminal status (succeeded/failed/aborted) sets finished_at once. It
// errors on an unknown status or a missing run.
func (d *DB) SetRunStatus(ctx context.Context, id, status string) error {
	terminal, ok := runStatuses[status]
	if !ok {
		return fmt.Errorf("cp: set run status: invalid status %q", status)
	}
	q := `UPDATE run SET status = ? WHERE id = ?`
	args := []any{status, id}
	switch {
	case status == RunRunning:
		q = `UPDATE run SET status = ?, started_at = COALESCE(started_at, ?) WHERE id = ?`
		args = []any{status, Now(), id}
	case terminal:
		q = `UPDATE run SET status = ?, finished_at = COALESCE(finished_at, ?) WHERE id = ?`
		args = []any{status, Now(), id}
	}
	res, err := d.ExecContext(ctx, d.Rebind(q), args...)
	if err != nil {
		return fmt.Errorf("cp: set run status: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: set run status: no such run %q", id)
	}
	return nil
}
