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
