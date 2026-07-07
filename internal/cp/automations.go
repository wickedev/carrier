package cp

// Automation CRUD: trigger→filter→dedup→playbook rules (plan 03 Phase 1). An
// automation binds a trigger definition (trigger_json), an approval policy, and
// a playbook (playbook_json) to a project. The JSON blobs are opaque strings
// here — their structure is parsed by the api layer (Phase 2). This package
// only stores and returns them and maintains the enabled flag + rev counter.

import (
	"context"
	"database/sql"
	"fmt"
)

// Automation is one row of the automation table. enabled is stored as INTEGER
// 0/1; timestamps are TEXT RFC 3339 (see Now()).
type Automation struct {
	ID           string
	OrgID        string
	ProjectID    string
	Name         string
	Enabled      bool
	TriggerJSON  string // opaque: source/event/filters/dedup
	Policy       string // auto | gate_pr | gate_plan | gate_merge | gate_writes
	PlaybookJSON string // opaque: prompt template/model/max_turns/cost_cap
	CreatedAt    string
	UpdatedAt    string
	Rev          int64
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CreateAutomation inserts a. Empty CreatedAt/UpdatedAt default to Now(); Rev
// defaults to 1. ID, OrgID, ProjectID, and Name are required.
func (d *DB) CreateAutomation(ctx context.Context, a Automation) error {
	if a.ID == "" || a.OrgID == "" || a.ProjectID == "" || a.Name == "" {
		return fmt.Errorf("cp: create automation: id, org_id, project_id, and name are required")
	}
	if a.CreatedAt == "" {
		a.CreatedAt = Now()
	}
	if a.UpdatedAt == "" {
		a.UpdatedAt = a.CreatedAt
	}
	if a.Rev == 0 {
		a.Rev = 1
	}
	_, err := d.ExecContext(ctx, d.Rebind(
		`INSERT INTO automation (id, org_id, project_id, name, enabled, trigger_json, policy, playbook_json, created_at, updated_at, rev)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		a.ID, a.OrgID, a.ProjectID, a.Name, boolToInt(a.Enabled),
		a.TriggerJSON, a.Policy, a.PlaybookJSON, a.CreatedAt, a.UpdatedAt, a.Rev,
	)
	if err != nil {
		return fmt.Errorf("cp: create automation: %w", err)
	}
	return nil
}

const automationColumns = `id, org_id, project_id, name, enabled, trigger_json, policy, playbook_json, created_at, updated_at, rev`

func scanAutomation(scan func(dest ...any) error) (Automation, error) {
	var a Automation
	var enabled int64
	err := scan(
		&a.ID, &a.OrgID, &a.ProjectID, &a.Name, &enabled,
		&a.TriggerJSON, &a.Policy, &a.PlaybookJSON, &a.CreatedAt, &a.UpdatedAt, &a.Rev,
	)
	a.Enabled = enabled != 0
	return a, err
}

// GetAutomation returns the automation by id; ok is false when it does not exist.
func (d *DB) GetAutomation(ctx context.Context, id string) (Automation, bool, error) {
	row := d.QueryRowContext(ctx, d.Rebind(
		`SELECT `+automationColumns+` FROM automation WHERE id = ?`), id)
	a, err := scanAutomation(row.Scan)
	if err == sql.ErrNoRows {
		return Automation{}, false, nil
	}
	if err != nil {
		return Automation{}, false, fmt.Errorf("cp: get automation: %w", err)
	}
	return a, true, nil
}

func (d *DB) queryAutomations(ctx context.Context, q string, args ...any) ([]Automation, error) {
	rows, err := d.QueryContext(ctx, d.Rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Automation
	for rows.Next() {
		a, err := scanAutomation(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAutomationsByOrg returns the org's automations, newest first.
func (d *DB) ListAutomationsByOrg(ctx context.Context, orgID string) ([]Automation, error) {
	out, err := d.queryAutomations(ctx,
		`SELECT `+automationColumns+` FROM automation WHERE org_id = ? ORDER BY created_at DESC, id DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("cp: list automations by org: %w", err)
	}
	return out, nil
}

// ListEnabledAutomations returns every enabled automation across orgs, newest
// first. Used by the cron scan and inbound routing.
func (d *DB) ListEnabledAutomations(ctx context.Context) ([]Automation, error) {
	out, err := d.queryAutomations(ctx,
		`SELECT `+automationColumns+` FROM automation WHERE enabled = 1 ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("cp: list enabled automations: %w", err)
	}
	return out, nil
}

// UpdateAutomation overwrites the mutable fields (name, trigger_json, policy,
// playbook_json, enabled), stamps updated_at with Now(), and increments rev. It
// errors on a missing automation.
func (d *DB) UpdateAutomation(ctx context.Context, a Automation) error {
	if a.ID == "" {
		return fmt.Errorf("cp: update automation: id is required")
	}
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE automation SET name = ?, enabled = ?, trigger_json = ?, policy = ?, playbook_json = ?, updated_at = ?, rev = rev + 1 WHERE id = ?`),
		a.Name, boolToInt(a.Enabled), a.TriggerJSON, a.Policy, a.PlaybookJSON, Now(), a.ID,
	)
	if err != nil {
		return fmt.Errorf("cp: update automation: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: update automation: no such automation %q", a.ID)
	}
	return nil
}

// SetAutomationEnabled toggles the enabled flag, stamps updated_at, and
// increments rev. It errors on a missing automation.
func (d *DB) SetAutomationEnabled(ctx context.Context, id string, enabled bool) error {
	res, err := d.ExecContext(ctx, d.Rebind(
		`UPDATE automation SET enabled = ?, updated_at = ?, rev = rev + 1 WHERE id = ?`),
		boolToInt(enabled), Now(), id,
	)
	if err != nil {
		return fmt.Errorf("cp: set automation enabled: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: set automation enabled: no such automation %q", id)
	}
	return nil
}

// DeleteAutomation removes the automation. It errors on a missing automation.
func (d *DB) DeleteAutomation(ctx context.Context, id string) error {
	res, err := d.ExecContext(ctx, d.Rebind(`DELETE FROM automation WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("cp: delete automation: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("cp: delete automation: no such automation %q", id)
	}
	return nil
}
