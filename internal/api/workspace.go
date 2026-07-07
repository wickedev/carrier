package api

// Session working-copy routes, ported from the BFF (web/apps/bff/src/routes/
// sessions.ts:72-115 tree/file/diff, :326-387 promote) over the Go workspace
// manager (internal/cp/files.go). Path errors keep the BFF's mapping
// (sessions.ts:412-417 pathError): traversal → 400 invalid_path, anything
// else unreadable → 404 not_found.

import (
	"errors"
	"net/http"

	"github.com/wickedev/carrier/internal/cp"
)

// treeEntryDTO is the contract TreeEntrySchema shape; git is omitted for
// directories (workspace.ts:209-214).
type treeEntryDTO struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Type string `json:"type"`
	Git  string `json:"git,omitempty"`
}

// fileContentDTO is the contract FileContentSchema shape.
type fileContentDTO struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	Binary    bool   `json:"binary"`
}

// fileDiffDTO is the contract FileDiffSchema shape.
type fileDiffDTO struct {
	Path   string `json:"path"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// resolveSessionWorkspace shares the session-route preamble: resolve + ACL
// (404 for missing OR non-member, authz.ts:1-3) and require the workspace.
// Returns nil after writing the response when the request cannot proceed.
func (a *API) resolveSessionWorkspace(w http.ResponseWriter, r *http.Request) *sessionRow {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, _, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return nil
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return nil
	}
	if a.ws == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return nil
	}
	return sess
}

// writePathError is the BFF's pathError (sessions.ts:412-417).
func writePathError(w http.ResponseWriter, err error) {
	if errors.Is(err, cp.ErrPathTraversal) {
		writeError(w, http.StatusBadRequest, "invalid_path")
		return
	}
	writeError(w, http.StatusNotFound, "not_found")
}

// handleSessionTree is GET /api/sessions/{id}/tree?path=… (sessions.ts:73-86).
func (a *API) handleSessionTree(w http.ResponseWriter, r *http.Request) {
	sess := a.resolveSessionWorkspace(w, r)
	if sess == nil {
		return
	}
	entries, err := a.ws.Tree(r.Context(), sess.WorkingCopyPath, r.URL.Query().Get("path"))
	if err != nil {
		writePathError(w, err)
		return
	}
	out := make([]treeEntryDTO, 0, len(entries))
	for _, e := range entries {
		dto := treeEntryDTO{Path: e.Path, Name: e.Name, Type: "file", Git: e.Git}
		if e.Dir {
			dto.Type = "dir"
			dto.Git = ""
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSessionFile is GET /api/sessions/{id}/file?path=… (sessions.ts:88-101).
func (a *API) handleSessionFile(w http.ResponseWriter, r *http.Request) {
	sess := a.resolveSessionWorkspace(w, r)
	if sess == nil {
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path_required")
		return
	}
	fc, err := a.ws.File(sess.WorkingCopyPath, path)
	if err != nil {
		writePathError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fileContentDTO{
		Path: fc.Path, Content: fc.Content, Truncated: fc.Truncated, Binary: fc.Binary,
	})
}

// handleSessionDiff is GET /api/sessions/{id}/diff?path=… (sessions.ts:103-115).
func (a *API) handleSessionDiff(w http.ResponseWriter, r *http.Request) {
	sess := a.resolveSessionWorkspace(w, r)
	if sess == nil {
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path_required")
		return
	}
	d, err := a.ws.Diff(r.Context(), sess.WorkingCopyPath, path)
	if err != nil {
		writePathError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fileDiffDTO{Path: d.Path, Before: d.Before, After: d.After})
}

// handleSessionPromote is POST /api/sessions/{id}/promote
// (sessions.ts:327-387): commit + merge the session branch into the Project
// base (serialized per project), and — for a verified repo binding — push the
// branch and open a PR through the GitHub App. The binding is re-verified at
// USE time against the project's org (orgOwnsRepo), so a stale/revoked
// binding can never push to another tenant's repo; with the App unconfigured
// that verification fails exactly like the BFF's (403 binding_not_owned).
func (a *API) handleSessionPromote(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	sess, proj, _, err := a.resolveSession(ctx, acct.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if sess.WorkingBranch == nil || *sess.WorkingBranch == "" {
		writeError(w, http.StatusConflict, "no_working_branch")
		return
	}
	if a.ws == nil {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable")
		return
	}

	hasBinding := proj.RepoBound && proj.RepoFullName != nil &&
		proj.RepoDefaultBranch != nil && proj.InstallationID != nil

	// SECURITY: re-verify the stored binding at USE time (sessions.ts:341-358).
	if hasBinding {
		org, oerr := a.orgByID(ctx, proj.OrgID)
		if oerr != nil {
			writeError(w, http.StatusInternalServerError, "org lookup failed")
			return
		}
		allowed := false
		if org != nil {
			allowed, oerr = a.orgOwnsRepo(ctx, org, *proj.InstallationID, *proj.RepoFullName)
			if oerr != nil {
				writeError(w, http.StatusInternalServerError, "installation lookup failed")
				return
			}
		}
		if !allowed {
			writeError(w, http.StatusForbidden, "binding_not_owned")
			return
		}
	}

	message := "Promote session " + sess.ID // sessions.ts:367
	merged, err := a.ws.Promote(ctx, proj.ID, proj.BasePath, sess.WorkingCopyPath, *sess.WorkingBranch, message)
	if errors.Is(err, cp.ErrPromoteConflict) {
		// sessions.ts:381-384: 409 {error:"conflict", message}.
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "conflict", "message": err.Error(),
		})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "promote failed: "+err.Error())
		return
	}

	// Repo-bound with a verified binding: push the branch (best-effort, like
	// the BFF's tokenized push) and open the PR via the App
	// (workspace.ts:348-379 pushAndOpenPullRequest).
	var prURL *string
	if hasBinding {
		cloneURL, cerr := a.githubApp.CloneInfo(ctx, *proj.InstallationID, *proj.RepoFullName)
		if cerr != nil {
			writeError(w, http.StatusInternalServerError, "promote failed: "+cerr.Error())
			return
		}
		a.ws.PushBranch(ctx, sess.WorkingCopyPath, cloneURL, *sess.WorkingBranch)
		url, perr := a.githubApp.OpenPullRequest(ctx, OpenPullRequestInput{
			InstallationID: *proj.InstallationID,
			RepoFullName:   *proj.RepoFullName,
			Head:           *sess.WorkingBranch,
			Base:           *proj.RepoDefaultBranch,
			Title:          message,
			Body:           "Promoted from Carrier session branch `" + *sess.WorkingBranch + "`.",
		})
		if perr != nil {
			writeError(w, http.StatusInternalServerError, "promote failed: "+perr.Error())
			return
		}
		prURL = &url
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "merged": merged, "pullRequestUrl": prURL,
	})
}
