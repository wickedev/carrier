package api

// Org routes, ported from the BFF (web/apps/bff/src/routes/orgs.ts):
// list-my-orgs, org detail, member list (U3), member add/remove (U6a).

import (
	"database/sql"
	"errors"
	"net/http"
)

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

// handleAddMember is POST /api/orgs/{org}/members (orgs.ts:92-148):
// invite/add by GitHub login, owner/admin only, role upserted (no duplicate
// membership rows) — 201 on a fresh membership, 200 on a role update.
func (a *API) handleAddMember(w http.ResponseWriter, r *http.Request) {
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
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	// AddMemberSchema (orgs.ts:28-31): non-empty login + a valid role.
	var body struct {
		Login string `json:"login"`
		Role  string `json:"role"`
	}
	if err := readJSON(r, &body); err != nil || body.Login == "" ||
		(body.Role != "owner" && body.Role != "admin" && body.Role != "member") {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}

	// Resolve the target account by GitHub login (orgs.ts:101-107).
	var target memberDTO
	err = a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT id, login, name, avatar_url FROM account WHERE login = ? LIMIT 1`),
		body.Login,
	).Scan(&target.AccountID, &target.Login, &target.Name, &target.AvatarURL)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "account_not_found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "account lookup failed")
		return
	}
	target.Role = body.Role

	// Upsert the membership row (orgs.ts:109-136).
	existing, err := a.membershipRole(ctx, target.AccountID, org.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "membership lookup failed")
		return
	}
	if existing != "" {
		if _, err := a.db.ExecContext(ctx, a.db.Rebind(
			`UPDATE membership SET role = ? WHERE org_id = ? AND account_id = ?`),
			body.Role, org.ID, target.AccountID); err != nil {
			writeError(w, http.StatusInternalServerError, "membership update failed")
			return
		}
		writeJSON(w, http.StatusOK, target)
		return
	}
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, ?)`),
		target.AccountID, org.ID, body.Role); err != nil {
		writeError(w, http.StatusInternalServerError, "membership insert failed")
		return
	}
	writeJSON(w, http.StatusCreated, target)
}

// handleRemoveMember is DELETE /api/orgs/{org}/members/{accountId}
// (orgs.ts:151-172): owner/admin only; the org owner can never be removed
// (would orphan the org).
func (a *API) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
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
	if !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	targetID := r.PathValue("accountId")
	if targetID == org.OwnerAccountID {
		writeError(w, http.StatusConflict, "cannot_remove_owner")
		return
	}
	if _, err := a.db.ExecContext(ctx, a.db.Rebind(
		`DELETE FROM membership WHERE org_id = ? AND account_id = ?`),
		org.ID, targetID); err != nil {
		writeError(w, http.StatusInternalServerError, "membership delete failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
