package api

// Membership-based authorization helpers, ported from the BFF's authz module
// (web/apps/bff/src/routes/authz.ts). As there, resolvers return nil both for
// "does not exist" and "caller is not a member", so handlers answer 404
// without leaking the existence of resources the caller can't see
// (authz.ts:1-3); role gates on top of membership answer 403 (isManager).

import (
	"context"
	"database/sql"
	"errors"
)

// orgRow is the subset of the org table the routes need.
type orgRow struct {
	ID             string
	Kind           string
	Slug           string
	Name           string
	OwnerAccountID string
}

// projectRow mirrors the BFF's ProjectRow (db/schema.ts) over the cp schema.
type projectRow struct {
	ID                string
	OrgID             string
	Slug              string
	Name              string
	Archived          bool
	BasePath          string
	RepoBound         bool
	RepoFullName      *string
	RepoDefaultBranch *string
	InstallationID    *int64
	CreatedAt         string
}

// sessionRow mirrors the BFF's SessionRow. carrier_session_id is deliberately
// absent: in the unified server the control-plane session id IS the runtime
// sid (plan 02: "control-plane session.id == runtime sid"), so that column is
// never read or written.
type sessionRow struct {
	ID              string
	ProjectID       string
	Title           string
	Status          string
	PlanMode        bool
	CreatedBy       string
	Archived        bool
	WorkingCopyPath string
	WorkingBranch   *string
	ForkedFromRev   *string
	CreatedAt       string
}

// isManager reports whether the role may manage the org/project
// (authz.ts:94-96).
func isManager(role string) bool { return role == "owner" || role == "admin" }

// membershipRole returns the account's role in the org, or "" when the
// account is not a member (authz.ts:13-26).
func (a *API) membershipRole(ctx context.Context, accountID, orgID string) (string, error) {
	var role string
	err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT role FROM membership WHERE account_id = ? AND org_id = ? LIMIT 1`),
		accountID, orgID,
	).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return role, nil
}

const orgColumns = `id, kind, slug, name, owner_account_id`

func scanOrg(scan func(dest ...any) error) (*orgRow, error) {
	var o orgRow
	if err := scan(&o.ID, &o.Kind, &o.Slug, &o.Name, &o.OwnerAccountID); err != nil {
		return nil, err
	}
	return &o, nil
}

// resolveOrg resolves an org by id OR slug, returning it (with the caller's
// role) only if the account is a member; (nil, "") otherwise (authz.ts:29-52).
func (a *API) resolveOrg(ctx context.Context, accountID, orgIDOrSlug string) (*orgRow, string, error) {
	row := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT `+orgColumns+` FROM org WHERE id = ? LIMIT 1`), orgIDOrSlug)
	o, err := scanOrg(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		row = a.db.QueryRowContext(ctx, a.db.Rebind(
			`SELECT `+orgColumns+` FROM org WHERE slug = ? LIMIT 1`), orgIDOrSlug)
		o, err = scanOrg(row.Scan)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	role, err := a.membershipRole(ctx, accountID, o.ID)
	if err != nil {
		return nil, "", err
	}
	if role == "" {
		return nil, "", nil
	}
	return o, role, nil
}

// orgByID loads an org row by id WITHOUT a membership gate (authz.ts orgById)
// — for callers whose membership was already established through the project.
func (a *API) orgByID(ctx context.Context, id string) (*orgRow, error) {
	row := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT `+orgColumns+` FROM org WHERE id = ? LIMIT 1`), id)
	o, err := scanOrg(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return o, err
}

const projectColumns = `id, org_id, slug, name, archived, base_path, repo_bound, repo_full_name, repo_default_branch, installation_id, created_at`

func scanProject(scan func(dest ...any) error) (*projectRow, error) {
	var p projectRow
	var archived, repoBound int64
	if err := scan(&p.ID, &p.OrgID, &p.Slug, &p.Name, &archived, &p.BasePath,
		&repoBound, &p.RepoFullName, &p.RepoDefaultBranch, &p.InstallationID, &p.CreatedAt); err != nil {
		return nil, err
	}
	p.Archived = archived != 0
	p.RepoBound = repoBound != 0
	return &p, nil
}

// resolveProject returns the project (with the caller's org role) only if the
// account is a member of the project's org; nil otherwise (authz.ts:60-75).
func (a *API) resolveProject(ctx context.Context, accountID, projectID string) (*projectRow, string, error) {
	row := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT `+projectColumns+` FROM project WHERE id = ? LIMIT 1`), projectID)
	p, err := scanProject(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	role, err := a.membershipRole(ctx, accountID, p.OrgID)
	if err != nil {
		return nil, "", err
	}
	if role == "" {
		return nil, "", nil
	}
	return p, role, nil
}

const sessionColumns = `id, project_id, title, status, plan_mode, created_by, archived, working_copy_path, working_branch, forked_from_rev, created_at`

func scanSession(scan func(dest ...any) error) (*sessionRow, error) {
	var s sessionRow
	var planMode, archived int64
	if err := scan(&s.ID, &s.ProjectID, &s.Title, &s.Status, &planMode, &s.CreatedBy,
		&archived, &s.WorkingCopyPath, &s.WorkingBranch, &s.ForkedFromRev, &s.CreatedAt); err != nil {
		return nil, err
	}
	s.PlanMode = planMode != 0
	s.Archived = archived != 0
	return &s, nil
}

// resolveSession chains session → project → org membership (authz.ts:77-92).
func (a *API) resolveSession(ctx context.Context, accountID, sessionID string) (*sessionRow, *projectRow, string, error) {
	row := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT `+sessionColumns+` FROM session WHERE id = ? LIMIT 1`), sessionID)
	s, err := scanSession(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, "", nil
	}
	if err != nil {
		return nil, nil, "", err
	}
	p, role, err := a.resolveProject(ctx, accountID, s.ProjectID)
	if err != nil {
		return nil, nil, "", err
	}
	if p == nil {
		return nil, nil, "", nil
	}
	return s, p, role, nil
}
