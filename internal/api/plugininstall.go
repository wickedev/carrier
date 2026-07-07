package api

// Plugin install routes (org/project scope — the lockfile), ported from the
// BFF (web/apps/bff/src/routes/plugin-install.ts):
//
//	GET    /api/orgs/{org}/plugins             /api/projects/{id}/plugins
//	POST   /api/orgs/{org}/plugins             /api/projects/{id}/plugins
//	PATCH  /api/orgs/{org}/plugins/{installId} /api/projects/{id}/plugins/{installId}
//	DELETE /api/orgs/{org}/plugins/{installId} /api/projects/{id}/plugins/{installId}
//
// Authz mirrors config CRUD (plugin-install.ts:7-9): GET requires membership
// (404 if not a member); mutations require a manager (owner/admin) → 403.
// Rows are always scoped by (id AND owner_id) so one scope can never touch
// another's install.
//
// Install records a lockfile pinning version + manifest_digest + the
// operator-approved capabilities. It re-verifies the version's detached
// signature (defense in depth) and enforces the org allowlist: if the org has
// ANY org_plugin_allowlist rows and the plugin isn't listed → 403; an empty
// allowlist allows everything (plugin-install.ts:153-166). The BFF exposed no
// allowlist CRUD (rows were seeded directly, marketplace.test.ts:298-301), so
// none is invented here.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// installScope is the resolved owner of a plugin-install request
// (plugin-install.ts:39-45).
type installScope struct {
	Scope   string // "org" | "project"
	OwnerID string
	OrgID   string // the org the install ultimately belongs to (allowlist)
	Manager bool
}

// resolveInstallScope resolves the org or project owner for a request, nil
// when the resource is missing or the caller is not a member.
func (a *API) resolveInstallScope(ctx context.Context, accountID, scope, param string) (*installScope, error) {
	if scope == "org" {
		org, role, err := a.resolveOrg(ctx, accountID, param)
		if err != nil || org == nil {
			return nil, err
		}
		return &installScope{Scope: "org", OwnerID: org.ID, OrgID: org.ID, Manager: isManager(role)}, nil
	}
	p, role, err := a.resolveProject(ctx, accountID, param)
	if err != nil || p == nil {
		return nil, err
	}
	return &installScope{Scope: "project", OwnerID: p.ID, OrgID: p.OrgID, Manager: isManager(role)}, nil
}

// installRow mirrors the BFF's PluginInstallRow.
type installRow struct {
	ID               string
	Scope            string
	OwnerID          string
	PluginName       string
	Version          string
	ManifestDigest   string
	GrantedCapsJSON  string
	AllowPermissions bool
	Enabled          bool
}

const installColumns = `id, scope, owner_id, plugin_name, version, manifest_digest, granted_caps_json, allow_permissions, enabled`

func scanInstall(scan func(dest ...any) error) (*installRow, error) {
	var row installRow
	var allow, enabled int64
	if err := scan(&row.ID, &row.Scope, &row.OwnerID, &row.PluginName, &row.Version,
		&row.ManifestDigest, &row.GrantedCapsJSON, &allow, &enabled); err != nil {
		return nil, err
	}
	row.AllowPermissions = allow != 0
	row.Enabled = enabled != 0
	return &row, nil
}

// installDTO is the contract PluginInstallSchema (index.ts:512-521).
type installDTO struct {
	ID               string   `json:"id"`
	Scope            string   `json:"scope"`
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	ManifestDigest   string   `json:"manifestDigest"`
	GrantedCaps      []string `json:"grantedCaps"`
	AllowPermissions bool     `json:"allowPermissions"`
	Enabled          bool     `json:"enabled"`
}

func toInstallDTO(row *installRow) installDTO {
	return installDTO{
		ID: row.ID, Scope: row.Scope, Name: row.PluginName, Version: row.Version,
		ManifestDigest: row.ManifestDigest, GrantedCaps: parseJSONStringArray(row.GrantedCapsJSON),
		AllowPermissions: row.AllowPermissions, Enabled: row.Enabled,
	}
}

// parseJSONStringArray is the BFF's forgiving parseJsonArray
// (plugin-install.ts:47-55): anything unparsable is [].
func parseJSONStringArray(s string) []string {
	var v []string
	if err := json.Unmarshal([]byte(s), &v); err != nil || v == nil {
		return []string{}
	}
	return v
}

// capabilityViolation bounds the operator-approved capabilities by what the
// SIGNED manifest declares (plugin-install.ts:79-105): a granted capability
// the manifest never requested can never be obtained. Returns "" when every
// grant is within the manifest, or the first over-grant. The manifest is the
// single source of truth — never the install request.
func capabilityViolation(grantedCaps []string, allowPermissions bool, m *pluginManifest) string {
	caps := m.Capabilities
	for _, grant := range grantedCaps {
		switch {
		case grant == "kv":
			if !caps.KV {
				return "kv"
			}
		case strings.HasPrefix(grant, "secret:"):
			if !containsString(caps.Secrets, strings.TrimPrefix(grant, "secret:")) {
				return grant
			}
		case strings.HasPrefix(grant, "network:"):
			if !containsString(caps.Network, strings.TrimPrefix(grant, "network:")) {
				return grant
			}
		default:
			return grant // unknown capability token
		}
	}
	if allowPermissions && !caps.PermissionsAllow {
		return "permissions.allow"
	}
	return ""
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// resolvedVersion is a published version + the publisher key for signature
// re-verification (plugin-install.ts:107-151).
type resolvedVersion struct {
	ManifestDigest string
	Signature      string
	PublicKey      string
	Manifest       *pluginManifest
}

func (a *API) resolveVersion(ctx context.Context, name, version string) (*resolvedVersion, error) {
	var pluginID, publisherID string
	err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT id, publisher_id FROM plugin WHERE name = ? LIMIT 1`), name).Scan(&pluginID, &publisherID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var digest, manifestJSON, signature string
	err = a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT manifest_digest, manifest_json, signature FROM plugin_version WHERE plugin_id = ? AND version = ? LIMIT 1`),
		pluginID, version).Scan(&digest, &manifestJSON, &signature)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var publicKey string
	err = a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT public_key FROM plugin_publisher WHERE id = ? LIMIT 1`), publisherID).Scan(&publicKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m pluginManifest
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return nil, nil // invalid stored manifest → treated as unresolvable (plugin-install.ts:143-144)
	}
	return &resolvedVersion{
		ManifestDigest: digest, Signature: signature, PublicKey: publicKey, Manifest: &m,
	}, nil
}

// allowlisted enforces the org allowlist (plugin-install.ts:153-166).
func (a *API) allowlisted(ctx context.Context, orgID, pluginName string) (bool, error) {
	var total, matched int
	if err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT COUNT(*) FROM org_plugin_allowlist WHERE org_id = ?`), orgID).Scan(&total); err != nil {
		return false, err
	}
	if total == 0 {
		return true, nil // an empty allowlist allows everything
	}
	if err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT COUNT(*) FROM org_plugin_allowlist WHERE org_id = ? AND plugin_name = ?`),
		orgID, pluginName).Scan(&matched); err != nil {
		return false, err
	}
	return matched > 0, nil
}

// ── handlers (shared by both scopes; the scope + path param name differ) ─────

// handleListInstalls is the LIST route (plugin-install.ts:180-194).
func (a *API) handleListInstalls(scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		sc, err := a.resolveInstallScope(ctx, AccountFrom(ctx).ID, scope, r.PathValue(paramName))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "scope lookup failed")
			return
		}
		if sc == nil {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		rows, err := a.db.QueryContext(ctx, a.db.Rebind(
			`SELECT `+installColumns+` FROM plugin_install WHERE scope = ? AND owner_id = ?`),
			sc.Scope, sc.OwnerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "install lookup failed")
			return
		}
		defer rows.Close()
		out := []installDTO{}
		for rows.Next() {
			row, err := scanInstall(rows.Scan)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "install scan failed")
				return
			}
			out = append(out, toInstallDTO(row))
		}
		if err := rows.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, "install lookup failed")
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleInstallPlugin is the INSTALL route (plugin-install.ts:197-250).
func (a *API) handleInstallPlugin(scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		sc, err := a.resolveInstallScope(ctx, AccountFrom(ctx).ID, scope, r.PathValue(paramName))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "scope lookup failed")
			return
		}
		if sc == nil {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		if !sc.Manager {
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		// InstallPluginSchema (index.ts:525-530): grantedCaps defaults [],
		// allowPermissions defaults false.
		var body struct {
			Name             string   `json:"name"`
			Version          string   `json:"version"`
			GrantedCaps      []string `json:"grantedCaps"`
			AllowPermissions bool     `json:"allowPermissions"`
		}
		if err := readJSON(r, &body); err != nil || body.Name == "" || body.Version == "" {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		if body.GrantedCaps == nil {
			body.GrantedCaps = []string{}
		}

		// The pinned version must exist (plugin-install.ts:208-210).
		resolved, err := a.resolveVersion(ctx, body.Name, body.Version)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "version lookup failed")
			return
		}
		if resolved == nil {
			writeError(w, http.StatusBadRequest, "version_not_found")
			return
		}

		// Org allowlist gate (plugin-install.ts:212-215).
		ok, err := a.allowlisted(ctx, sc.OrgID, body.Name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "allowlist lookup failed")
			return
		}
		if !ok {
			writeError(w, http.StatusForbidden, "not_allowlisted")
			return
		}

		// Defense in depth: re-verify the detached signature before recording
		// the install (plugin-install.ts:217-227).
		if !verifyDetachedSignature(resolved.ManifestDigest, resolved.Signature, resolved.PublicKey) {
			writeError(w, http.StatusBadRequest, "bad_signature")
			return
		}

		// Bound the approved capabilities by the signed manifest
		// (plugin-install.ts:229-234).
		if over := capabilityViolation(body.GrantedCaps, body.AllowPermissions, resolved.Manifest); over != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "capability_not_declared", "capability": over,
			})
			return
		}

		capsJSON, _ := json.Marshal(body.GrantedCaps)
		row := &installRow{
			ID: newID(), Scope: sc.Scope, OwnerID: sc.OwnerID,
			PluginName: body.Name, Version: body.Version,
			ManifestDigest:  resolved.ManifestDigest, // lockfile pin
			GrantedCapsJSON: string(capsJSON), AllowPermissions: body.AllowPermissions,
			Enabled: true,
		}
		if _, err := a.db.ExecContext(ctx, a.db.Rebind(
			`INSERT INTO plugin_install (id, scope, owner_id, plugin_name, version, manifest_digest, granted_caps_json, allow_permissions, enabled, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`),
			row.ID, row.Scope, row.OwnerID, row.PluginName, row.Version,
			row.ManifestDigest, row.GrantedCapsJSON, boolInt(row.AllowPermissions), nowFn(),
		); err != nil {
			writeError(w, http.StatusInternalServerError, "install insert failed")
			return
		}
		writeJSON(w, http.StatusCreated, toInstallDTO(row))
	}
}

// handlePatchInstall is the PATCH route (plugin-install.ts:253-343):
// enable/disable, cap edits, or a version upgrade → re-pin digest +
// re-verify signature, always bounding the EFFECTIVE caps by the effective
// version's signed manifest.
func (a *API) handlePatchInstall(scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		sc, err := a.resolveInstallScope(ctx, AccountFrom(ctx).ID, scope, r.PathValue(paramName))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "scope lookup failed")
			return
		}
		if sc == nil {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		if !sc.Manager {
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		installID := r.PathValue("installId")
		row := a.db.QueryRowContext(ctx, a.db.Rebind(
			`SELECT `+installColumns+` FROM plugin_install WHERE id = ? AND owner_id = ? LIMIT 1`),
			installID, sc.OwnerID)
		cur, err := scanInstall(row.Scan)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "install lookup failed")
			return
		}

		// The BFF treated an unparsable body as {} (plugin-install.ts:272-275).
		var body struct {
			Enabled          *bool     `json:"enabled"`
			Version          *string   `json:"version"`
			GrantedCaps      *[]string `json:"grantedCaps"`
			AllowPermissions *bool     `json:"allowPermissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		set := []string{}
		args := []any{}
		if body.Enabled != nil {
			set, args = append(set, "enabled = ?"), append(args, boolInt(*body.Enabled))
			cur.Enabled = *body.Enabled
		}
		if body.GrantedCaps != nil {
			capsJSON, _ := json.Marshal(*body.GrantedCaps)
			set, args = append(set, "granted_caps_json = ?"), append(args, string(capsJSON))
		}
		if body.AllowPermissions != nil {
			set, args = append(set, "allow_permissions = ?"), append(args, boolInt(*body.AllowPermissions))
		}

		changingVersion := body.Version != nil && *body.Version != cur.Version
		changingCaps := body.GrantedCaps != nil || body.AllowPermissions != nil

		// A version or capability change re-resolves the effective version's
		// signed manifest, re-verifies the signature, and bounds the EFFECTIVE
		// (post-patch) caps by it (plugin-install.ts:291-329).
		if changingVersion || changingCaps {
			effectiveVersion := cur.Version
			if changingVersion {
				effectiveVersion = *body.Version
			}
			resolved, err := a.resolveVersion(ctx, cur.PluginName, effectiveVersion)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "version lookup failed")
				return
			}
			if resolved == nil {
				writeError(w, http.StatusBadRequest, "version_not_found")
				return
			}
			if !verifyDetachedSignature(resolved.ManifestDigest, resolved.Signature, resolved.PublicKey) {
				writeError(w, http.StatusBadRequest, "bad_signature")
				return
			}
			effectiveCaps := parseJSONStringArray(cur.GrantedCapsJSON)
			if body.GrantedCaps != nil {
				effectiveCaps = *body.GrantedCaps
			}
			effectiveAllow := cur.AllowPermissions
			if body.AllowPermissions != nil {
				effectiveAllow = *body.AllowPermissions
			}
			if over := capabilityViolation(effectiveCaps, effectiveAllow, resolved.Manifest); over != "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": "capability_not_declared", "capability": over,
				})
				return
			}
			if changingVersion {
				set = append(set, "version = ?", "manifest_digest = ?")
				args = append(args, *body.Version, resolved.ManifestDigest)
				cur.Version, cur.ManifestDigest = *body.Version, resolved.ManifestDigest
			}
			capsJSON, _ := json.Marshal(effectiveCaps)
			cur.GrantedCapsJSON, cur.AllowPermissions = string(capsJSON), effectiveAllow
		}

		if len(set) > 0 {
			args = append(args, installID, sc.OwnerID)
			if _, err := a.db.ExecContext(ctx, a.db.Rebind(
				`UPDATE plugin_install SET `+strings.Join(set, ", ")+` WHERE id = ? AND owner_id = ?`),
				args...); err != nil {
				writeError(w, http.StatusInternalServerError, "install update failed")
				return
			}
		}
		writeJSON(w, http.StatusOK, toInstallDTO(cur))
	}
}

// handleUninstallPlugin is the DELETE route (plugin-install.ts:346-360);
// idempotent like the BFF's.
func (a *API) handleUninstallPlugin(scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		sc, err := a.resolveInstallScope(ctx, AccountFrom(ctx).ID, scope, r.PathValue(paramName))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "scope lookup failed")
			return
		}
		if sc == nil {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		if !sc.Manager {
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		if _, err := a.db.ExecContext(ctx, a.db.Rebind(
			`DELETE FROM plugin_install WHERE id = ? AND owner_id = ?`),
			r.PathValue("installId"), sc.OwnerID); err != nil {
			writeError(w, http.StatusInternalServerError, "uninstall failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}
