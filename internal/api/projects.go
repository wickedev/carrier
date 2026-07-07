package api

// Project routes, ported from the BFF (web/apps/bff/src/routes/projects.ts).
// Phase U3 scope: create (unbound — repo binding needs the GitHub App, U4+),
// list by org, detail. Archive/bind/permissions land later.

import (
	"net/http"
	"strings"
)

// repoDTO is the contract RepoBindingSchema shape.
type repoDTO struct {
	RepoFullName   string `json:"repoFullName"`
	DefaultBranch  string `json:"defaultBranch"`
	InstallationID int64  `json:"installationId"`
}

// projectDTO is the contract ProjectSchema shape (projects.ts:42-59
// toProjectDto).
type projectDTO struct {
	ID        string   `json:"id"`
	OrgID     string   `json:"orgId"`
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	Archived  bool     `json:"archived"`
	Repo      *repoDTO `json:"repo"`
	CreatedAt string   `json:"createdAt"`
}

func toProjectDTO(p *projectRow) projectDTO {
	dto := projectDTO{
		ID: p.ID, OrgID: p.OrgID, Slug: p.Slug, Name: p.Name,
		Archived: p.Archived, CreatedAt: p.CreatedAt,
	}
	// repo is non-null only when the binding is complete (projects.ts:49-56).
	if p.RepoBound && p.RepoFullName != nil && p.RepoDefaultBranch != nil && p.InstallationID != nil {
		dto.Repo = &repoDTO{
			RepoFullName:   *p.RepoFullName,
			DefaultBranch:  *p.RepoDefaultBranch,
			InstallationID: *p.InstallationID,
		}
	}
	return dto
}

// projectSlug builds the project slug per the BFF: slugify(name) capped at 32
// with fallback "project" (projects.ts:460-468) plus "-" and a random 8-char
// suffix (projects.ts:186, workspace.ts:442-444 randomSlug = uuid.slice(0,8)).
func projectSlug(name string) string {
	s := slugBase(name)
	if len(s) > 32 {
		s = s[:32]
	}
	if s == "" {
		s = "project"
	}
	return s + "-" + newID()[:8]
}

// handleListProjects is GET /api/orgs/{org}/projects (projects.ts:163-173):
// the org's projects, newest first, members only.
func (a *API) handleListProjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	org, _, err := a.resolveOrg(ctx, acct.ID, r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT `+projectColumns+` FROM project WHERE org_id = ? ORDER BY created_at DESC`), org.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	defer rows.Close()
	out := []projectDTO{}
	for rows.Next() {
		p, err := scanProject(rows.Scan)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "project scan failed")
			return
		}
		out = append(out, toProjectDTO(p))
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateProject is POST /api/orgs/{org}/projects (projects.ts:175-205):
// authz (member; manager unless the org is personal), provision the base
// workspace (unbound → git init), insert the row.
func (a *API) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	org, role, err := a.resolveOrg(ctx, acct.ID, r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	// projects.ts:179-181: in a personal org any member creates; in a shared
	// org only owner/admin.
	if !isManager(role) && org.Kind != "personal" {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	// CreateProjectSchema requires a non-empty name (contract index.ts:94).
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if a.ws == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}

	id := newID()
	slug := projectSlug(body.Name)
	// Provision the canonical Project base workspace — unbound only in U3
	// (repo binding needs the GitHub App, U4+): empty cloneURL/branch → git
	// init on main (projects.ts:188-189).
	basePath, err := a.ws.ProvisionBase(ctx, id, "", "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "workspace provisioning failed")
		return
	}
	now := nowFn()
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO project (id, org_id, slug, name, archived, base_path, repo_bound, created_at)
		 VALUES (?, ?, ?, ?, 0, ?, 0, ?)`),
		id, org.ID, slug, body.Name, basePath, now,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "project insert failed")
		return
	}
	writeJSON(w, http.StatusCreated, toProjectDTO(&projectRow{
		ID: id, OrgID: org.ID, Slug: slug, Name: body.Name,
		BasePath: basePath, CreatedAt: now,
	}))
}

// handleGetProject is GET /api/projects/{id} (projects.ts:208-216).
func (a *API) handleGetProject(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, http.StatusOK, toProjectDTO(p))
}

// handleArchiveProject is POST /api/projects/{id}/archive
// (projects.ts:218-230): manager only; answers the updated project DTO.
func (a *API) handleArchiveProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	p, role, err := a.resolveProject(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`UPDATE project SET archived = 1 WHERE id = ?`), p.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "project update failed")
		return
	}
	p.Archived = true
	writeJSON(w, http.StatusOK, toProjectDTO(p))
}

// handleBindRepo is POST /api/projects/{id}/bind (projects.ts:233-283):
// manager only. SECURITY: the installation + repo must belong to THIS
// project's org — confirmed against GitHub (the App seam), never trusted from
// the request — so a project can't be bound to another tenant's installation.
// With the App unconfigured, every bind answers 403 installation_not_owned,
// the same as the BFF without GITHUB_APP creds.
func (a *API) handleBindRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	p, role, err := a.resolveProject(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	// BindRepoSchema (contract index.ts:99-103).
	var body struct {
		InstallationID *int64 `json:"installationId"`
		RepoFullName   string `json:"repoFullName"`
		DefaultBranch  string `json:"defaultBranch"`
	}
	if err := readJSON(r, &body); err != nil || body.InstallationID == nil || body.RepoFullName == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}

	org, err := a.orgByID(ctx, p.OrgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	owned, err := a.orgInstallations(ctx, org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "installation lookup failed")
		return
	}
	var inst *GithubInstallationRef
	for i := range owned {
		if owned[i].InstallationID == *body.InstallationID {
			inst = &owned[i]
			break
		}
	}
	if inst == nil {
		writeError(w, http.StatusForbidden, "installation_not_owned")
		return
	}
	repos, err := a.githubApp.ListInstallationRepos(ctx, inst.InstallationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "installation lookup failed")
		return
	}
	accessible := false
	for _, rr := range repos {
		if rr.FullName == body.RepoFullName {
			accessible = true
			break
		}
	}
	if !accessible {
		writeError(w, http.StatusForbidden, "repo_not_accessible")
		return
	}

	defaultBranch := body.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "main" // projects.ts:256
	}
	// Re-provision the base as a clone of the bound repo (projects.ts:257-265;
	// idempotent: an already-provisioned base is kept, as in workspace.ts:88).
	if a.ws == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}
	cloneURL, err := a.githubApp.CloneInfo(ctx, inst.InstallationID, body.RepoFullName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "clone info failed: "+err.Error())
		return
	}
	if _, err := a.ws.ProvisionBase(ctx, p.ID, cloneURL, defaultBranch); err != nil {
		writeError(w, http.StatusInternalServerError, "workspace provisioning failed")
		return
	}

	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`UPDATE project SET repo_bound = 1, repo_full_name = ?, repo_default_branch = ?, installation_id = ? WHERE id = ?`),
		body.RepoFullName, defaultBranch, *body.InstallationID, p.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "project update failed")
		return
	}
	p.RepoBound = true
	p.RepoFullName = &body.RepoFullName
	p.RepoDefaultBranch = &defaultBranch
	p.InstallationID = body.InstallationID
	writeJSON(w, http.StatusOK, toProjectDTO(p))
}

// handleUnbindRepo is DELETE /api/projects/{id}/bind (projects.ts:285-307):
// manager only; clears the binding columns.
func (a *API) handleUnbindRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	p, role, err := a.resolveProject(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`UPDATE project SET repo_bound = 0, repo_full_name = NULL, repo_default_branch = NULL, installation_id = NULL WHERE id = ?`),
		p.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "project update failed")
		return
	}
	p.RepoBound = false
	p.RepoFullName, p.RepoDefaultBranch, p.InstallationID = nil, nil, nil
	writeJSON(w, http.StatusOK, toProjectDTO(p))
}

// ── permission rules (projects.ts:400-455) — ported in U4 because config
// assembly attaches them to every session (assembly.go). GET requires
// membership; POST/DELETE require a manager. ──────────────────────────────────

// permissionRuleDTO is the contract PermissionRuleSchema (index.ts:228-233).
type permissionRuleDTO struct {
	ID      string `json:"id"`
	Action  string `json:"action"`
	Pattern string `json:"pattern"`
	Effect  string `json:"effect"`
}

// handleListPermissions is GET /api/projects/{id}/permissions
// (projects.ts:401-419).
func (a *API) handleListPermissions(w http.ResponseWriter, r *http.Request) {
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
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT id, action, pattern, effect FROM permission_rule WHERE project_id = ?`), p.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "permission lookup failed")
		return
	}
	defer rows.Close()
	out := []permissionRuleDTO{}
	for rows.Next() {
		var d permissionRuleDTO
		if err := rows.Scan(&d.ID, &d.Action, &d.Pattern, &d.Effect); err != nil {
			writeError(w, http.StatusInternalServerError, "permission scan failed")
			return
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "permission lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreatePermission is POST /api/projects/{id}/permissions
// (projects.ts:421-439): source is always "user" for API-created rules.
func (a *API) handleCreatePermission(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, role, err := a.resolveProject(ctx, AccountFrom(ctx).ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	var body struct {
		Action  string `json:"action"`
		Pattern string `json:"pattern"`
		Effect  string `json:"effect"`
	}
	if err := readJSON(r, &body); err != nil || body.Action == "" ||
		(body.Effect != "allow" && body.Effect != "deny" && body.Effect != "ask") {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	id := newID()
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO permission_rule (id, project_id, action, pattern, effect, source)
		 VALUES (?, ?, ?, ?, ?, 'user')`),
		id, p.ID, body.Action, body.Pattern, body.Effect,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "permission insert failed")
		return
	}
	writeJSON(w, http.StatusCreated, permissionRuleDTO{
		ID: id, Action: body.Action, Pattern: body.Pattern, Effect: body.Effect,
	})
}

// handleDeletePermission is DELETE /api/projects/{id}/permissions/{ruleId}
// (projects.ts:441-455); idempotent, scoped by project id.
func (a *API) handleDeletePermission(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, role, err := a.resolveProject(ctx, AccountFrom(ctx).ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project lookup failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`DELETE FROM permission_rule WHERE id = ? AND project_id = ?`),
		r.PathValue("ruleId"), p.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "permission delete failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
