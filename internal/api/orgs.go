package api

// Org routes, ported from the BFF (web/apps/bff/src/routes/orgs.ts).
// Phase U3 scope: list-my-orgs, org detail, member list. Org member
// management, usage rollups, settings, and plugins land with U4.

import "net/http"

// memberDTO is the BFF's org-member shape (orgs.ts:20-26).
type memberDTO struct {
	AccountID string  `json:"accountId"`
	Login     string  `json:"login"`
	Name      *string `json:"name"`
	AvatarURL string  `json:"avatarUrl"`
	Role      string  `json:"role"`
}

// orgDTO projects an orgRow + the caller's role onto the contract OrgSchema
// shape {id, kind, slug, name, role}. Kind normalization matches
// listOrgsForAccount (anything not "personal" is "org").
func orgDTO(o *orgRow, role string) Org {
	kind := o.Kind
	if kind != "personal" {
		kind = "org"
	}
	return Org{ID: o.ID, Kind: kind, Slug: o.Slug, Name: o.Name, Role: role}
}

// handleListOrgs is GET /api/orgs: the caller's orgs (orgs.ts:36-39), reusing
// the same membership join as /api/me.
func (a *API) handleListOrgs(w http.ResponseWriter, r *http.Request) {
	acct := AccountFrom(r.Context())
	orgs, err := a.listOrgsForAccount(acct.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, orgs)
}

// handleGetOrg is GET /api/orgs/{org} (id or slug): the org, only for
// members — non-members get the same 404 as a missing org (authz.ts:1-3).
func (a *API) handleGetOrg(w http.ResponseWriter, r *http.Request) {
	acct := AccountFrom(r.Context())
	org, role, err := a.resolveOrg(r.Context(), acct.ID, r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	writeJSON(w, http.StatusOK, orgDTO(org, role))
}

// handleOrgMembers is GET /api/orgs/{org}/members (orgs.ts:63-89): every
// membership row joined to its account. Any member may list members.
func (a *API) handleOrgMembers(w http.ResponseWriter, r *http.Request) {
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
		`SELECT a.id, a.login, a.name, a.avatar_url, m.role
		 FROM membership m JOIN account a ON a.id = m.account_id
		 WHERE m.org_id = ?`), org.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "member lookup failed")
		return
	}
	defer rows.Close()
	members := []memberDTO{}
	for rows.Next() {
		var m memberDTO
		if err := rows.Scan(&m.AccountID, &m.Login, &m.Name, &m.AvatarURL, &m.Role); err != nil {
			writeError(w, http.StatusInternalServerError, "member scan failed")
			return
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "member lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, members)
}
