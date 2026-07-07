package api

// Config assembly, ported from the BFF (web/apps/bff/src/config-assembly.ts):
// the org layer merged with the project layer (project wins on a name/key
// collision), enabled rows only, secrets decrypted, context docs
// concatenated, the project's permission rules attached, and installed
// plugins folded in (declarative layer merged, active WASM refs appended) —
// producing the server.SessionOptions a created OR resumed session runs with.
// Both handleCreateSession and the resume-on-demand path call this, mirroring
// the BFF's two call sites (projects.ts:351 create, projects.ts:131 heal).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wickedev/carrier/internal/server"
)

// mergeByKey merges two layers: org first, then project ADDS or OVERRIDES.
// Like the BFF's Map-based merge (config-assembly.ts:52-61, JS Map.set keeps
// the FIRST insertion position on override), a project override replaces the
// org row IN PLACE, preserving org-then-project order for unique keys — the
// deterministic context-doc concatenation order depends on it.
func mergeByKey[T any](org, project []T, key func(T) string) []T {
	idx := make(map[string]int, len(org)+len(project))
	out := make([]T, 0, len(org)+len(project))
	for _, row := range org {
		idx[key(row)] = len(out)
		out = append(out, row)
	}
	for _, row := range project {
		if i, ok := idx[key(row)]; ok {
			out[i] = row
			continue
		}
		idx[key(row)] = len(out)
		out = append(out, row)
	}
	return out
}

// appendNew appends items from incoming that don't collide (by key) with
// anything already in existing — explicit config + earlier plugins win
// (config-assembly.ts:247-261).
func appendNew[T any](existing, incoming []T, key func(T) string) []T {
	seen := make(map[string]bool, len(existing))
	for _, row := range existing {
		seen[key(row)] = true
	}
	out := existing
	for _, row := range incoming {
		k := key(row)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, row)
	}
	return out
}

// layeredRows loads the enabled org-layer and project-layer rows of one
// config table (config-assembly.ts:72-94 `layered`).
func (a *API) layeredRows(ctx context.Context, desc configKind, orgID, projectID string) (org, project []map[string]any, err error) {
	org, err = a.scanConfigRows(ctx, desc, `scope = 'org' AND owner_id = ? AND enabled = 1`, orgID)
	if err != nil {
		return nil, nil, err
	}
	project, err = a.scanConfigRows(ctx, desc, `scope = 'project' AND owner_id = ? AND enabled = 1`, projectID)
	if err != nil {
		return nil, nil, err
	}
	return org, project, nil
}

func configKindByName(kind string) configKind {
	for _, desc := range configKinds {
		if desc.kind == kind {
			return desc
		}
	}
	panic("api: unknown config kind " + kind)
}

// assembleSessionOptions builds the effective per-session options for a
// project (org⊕project, secrets resolved) plus the assembled planMode — the
// BFF's assembleSessionConfig (config-assembly.ts:63-214). planMode is
// returned separately because callers OR it with their own source (the
// request body on create, the session row on resume — projects.ts:353,132).
func (a *API) assembleSessionOptions(ctx context.Context, p *projectRow) (server.SessionOptions, bool, error) {
	var opts server.SessionOptions
	orgID, projectID := p.OrgID, p.ID

	// ── env: merged decrypted map, project wins per key (:103-108) ──────────
	envOrg, envProject, err := a.layeredRows(ctx, configKindByName("env"), orgID, projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble env: %w", err)
	}
	envRows := mergeByKey(envOrg, envProject, func(r map[string]any) string { return rowStr(r, "key") })
	envMap := map[string]string{}
	for _, row := range envRows {
		value := rowStr(row, "value_enc")
		if rowBool(row, "secret") {
			plain, err := a.crypto.Decrypt(value)
			if err != nil {
				return opts, false, fmt.Errorf("assemble env %q: %w", rowStr(row, "key"), err)
			}
			value = plain
		}
		envMap[rowStr(row, "key")] = value
	}

	// ── subagents (:110-117) ────────────────────────────────────────────────
	agentOrg, agentProject, err := a.layeredRows(ctx, configKindByName("agents"), orgID, projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble agents: %w", err)
	}
	for _, row := range mergeByKey(agentOrg, agentProject, func(r map[string]any) string { return rowStr(r, "name") }) {
		spec := server.SubagentSpec{
			Name: rowStr(row, "name"), Description: rowStr(row, "description"),
			Prompt: rowStr(row, "prompt"),
		}
		if m := rowNullStr(row, "model"); m != nil {
			spec.Model = *m
		}
		opts.Subagents = append(opts.Subagents, spec)
	}

	// ── skills (:119-130) ───────────────────────────────────────────────────
	skillOrg, skillProject, err := a.layeredRows(ctx, configKindByName("skills"), orgID, projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble skills: %w", err)
	}
	for _, row := range mergeByKey(skillOrg, skillProject, func(r map[string]any) string { return rowStr(r, "name") }) {
		spec := server.SkillSpec{
			Name: rowStr(row, "name"), Description: rowStr(row, "description"),
			Body: rowStr(row, "body"),
		}
		if agent := rowNullStr(row, "agent"); agent != nil {
			spec.Agent = *agent
		}
		if tools := rowNullStr(row, "allowed_tools"); tools != nil {
			if parsed := parseJSONStringArray(*tools); len(parsed) > 0 {
				spec.AllowedTools = parsed
			}
		}
		opts.Skills = append(opts.Skills, spec)
	}

	// ── mcp servers, env resolved per envKey against the merged map (:132-146)
	mcpOrg, mcpProject, err := a.layeredRows(ctx, configKindByName("mcp"), orgID, projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble mcp: %w", err)
	}
	for _, row := range mergeByKey(mcpOrg, mcpProject, func(r map[string]any) string { return rowStr(r, "name") }) {
		serverEnv := map[string]string{}
		for _, key := range parseJSONStringArray(rowStr(row, "env_keys")) {
			if v, ok := envMap[key]; ok {
				serverEnv[key] = v
			}
		}
		opts.MCPServers = append(opts.MCPServers, server.MCPServerSpec{
			Name: rowStr(row, "name"), Command: rowStr(row, "command"),
			Args: parseJSONStringArray(rowStr(row, "args")), Env: serverEnv,
		})
	}

	// ── context: concat enabled docs, org first then project (:148-153) ─────
	ctxOrg, ctxProject, err := a.layeredRows(ctx, configKindByName("context"), orgID, projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble context: %w", err)
	}
	var contextParts []string
	for _, row := range mergeByKey(ctxOrg, ctxProject, func(r map[string]any) string { return rowStr(r, "name") }) {
		if body := rowStr(row, "body"); body != "" {
			contextParts = append(contextParts, body)
		}
	}
	opts.Context = strings.Join(contextParts, "\n\n")

	// ── hooks (:155-162) ────────────────────────────────────────────────────
	hookOrg, hookProject, err := a.layeredRows(ctx, configKindByName("hooks"), orgID, projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble hooks: %w", err)
	}
	for _, row := range mergeByKey(hookOrg, hookProject, func(r map[string]any) string { return rowStr(r, "name") }) {
		spec := server.HookSpec{
			Name: rowStr(row, "name"), Event: rowStr(row, "event"),
			Command: rowStr(row, "command"),
		}
		if m := rowNullStr(row, "matcher"); m != nil {
			spec.Matcher = *m
		}
		opts.Hooks = append(opts.Hooks, spec)
	}

	// ── model params: project row → org row → none (:164-174,190-197) ───────
	planMode := false
	for _, scope := range []struct{ scope, owner string }{
		{"project", projectID}, {"org", orgID},
	} {
		var model, effort string
		var maxSteps, contextBudget, plan int64
		err := a.db.QueryRowContext(ctx, a.db.Rebind(
			`SELECT model, effort, max_steps, context_budget, plan_mode
			 FROM config_model_params WHERE scope = ? AND owner_id = ? LIMIT 1`),
			scope.scope, scope.owner,
		).Scan(&model, &effort, &maxSteps, &contextBudget, &plan)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return opts, false, fmt.Errorf("assemble model params: %w", err)
		}
		opts.Model, opts.Effort = model, effort
		opts.MaxSteps, opts.ContextBudget = int(maxSteps), int(contextBudget)
		planMode = plan != 0
		break
	}

	// ── permissions: the project's rule rows (:176-185) ─────────────────────
	permRows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT action, pattern, effect FROM permission_rule WHERE project_id = ?`), projectID)
	if err != nil {
		return opts, false, fmt.Errorf("assemble permissions: %w", err)
	}
	for permRows.Next() {
		var spec server.PermissionSpec
		if err := permRows.Scan(&spec.Action, &spec.Pattern, &spec.Effect); err != nil {
			permRows.Close()
			return opts, false, fmt.Errorf("assemble permissions: %w", err)
		}
		opts.Permissions = append(opts.Permissions, spec)
	}
	if err := permRows.Err(); err != nil {
		permRows.Close()
		return opts, false, fmt.Errorf("assemble permissions: %w", err)
	}
	permRows.Close()

	// ── plugins: declarative merge + active refs (:205-211,263-369) ─────────
	if err := a.mergePlugins(ctx, orgID, projectID, envMap, &opts); err != nil {
		return opts, false, err
	}

	// The merged env (possibly extended by plugin declarative env) rides on
	// the options only when non-empty (:198).
	if len(envMap) > 0 {
		opts.Env = envMap
	}
	return opts, planMode, nil
}

// enabledInstalls loads one scope's enabled plugin installs
// (config-assembly.ts:269-288).
func (a *API) enabledInstalls(ctx context.Context, scope, ownerID string) ([]*installRow, error) {
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(
		`SELECT `+installColumns+` FROM plugin_install WHERE scope = ? AND owner_id = ? AND enabled = 1`),
		scope, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*installRow
	for rows.Next() {
		row, err := scanInstall(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// manifestForInstall fetches and parses the published manifest an install
// pins; nil when the version is missing or unparsable
// (config-assembly.ts:216-243).
func (a *API) manifestForInstall(ctx context.Context, install *installRow) (*pluginManifest, error) {
	var manifestJSON string
	err := a.db.QueryRowContext(ctx, a.db.Rebind(
		`SELECT v.manifest_json FROM plugin_version v JOIN plugin p ON p.id = v.plugin_id
		 WHERE p.name = ? AND v.version = ? LIMIT 1`),
		install.PluginName, install.Version).Scan(&manifestJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m pluginManifest
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return nil, nil
	}
	return &m, nil
}

// mergePlugins folds enabled installs into the assembled options: the org
// layer first, then the project layer (a project plugin overrides an org
// plugin's active ref because it is applied after it). Each plugin's
// declarative layer merges with explicit config + earlier plugins winning
// (config-assembly.ts:263-369).
func (a *API) mergePlugins(ctx context.Context, orgID, projectID string, envMap map[string]string, opts *server.SessionOptions) error {
	orgInstalls, err := a.enabledInstalls(ctx, "org", orgID)
	if err != nil {
		return fmt.Errorf("assemble plugins: %w", err)
	}
	projectInstalls, err := a.enabledInstalls(ctx, "project", projectID)
	if err != nil {
		return fmt.Errorf("assemble plugins: %w", err)
	}
	for _, install := range append(orgInstalls, projectInstalls...) {
		manifest, err := a.manifestForInstall(ctx, install)
		if err != nil {
			return fmt.Errorf("assemble plugins: %w", err)
		}
		if manifest == nil {
			continue
		}

		// ── declarative merge (explicit config + earlier layers win) ────────
		if decl := manifest.Declarative; decl != nil {
			if decl.Context != "" {
				if opts.Context != "" {
					opts.Context += "\n\n" + decl.Context
				} else {
					opts.Context = decl.Context
				}
			}
			opts.Skills = appendNew(opts.Skills, decl.Skills, func(s server.SkillSpec) string { return s.Name })
			opts.Subagents = appendNew(opts.Subagents, decl.Subagents, func(s server.SubagentSpec) string { return s.Name })
			opts.MCPServers = appendNew(opts.MCPServers, decl.MCPServers, func(m server.MCPServerSpec) string { return m.Name })
			opts.Hooks = appendNew(opts.Hooks, decl.Hooks, func(h server.HookSpec) string { return h.Event + ":" + h.Name })
			// Conservative: plugin rules append AFTER explicit ones — the
			// runtime's ordered policy consults explicit rules first (:328-332).
			opts.Permissions = append(opts.Permissions, decl.Permissions...)
			// Explicit env wins on key collision (:333-336).
			for k, v := range decl.Env {
				if _, exists := envMap[k]; !exists {
					envMap[k] = v
				}
			}
			// model/effort/etc.: fill only when not already set (:337-348).
			if decl.Model != "" && opts.Model == "" {
				opts.Model = decl.Model
			}
			if decl.Effort != "" && opts.Effort == "" {
				opts.Effort = decl.Effort
			}
			if decl.MaxSteps != 0 && opts.MaxSteps == 0 {
				opts.MaxSteps = decl.MaxSteps
			}
			if decl.ContextBudget != 0 && opts.ContextBudget == 0 {
				opts.ContextBudget = decl.ContextBudget
			}
		}

		// ── active (WASM) ref: a later layer replaces a same-named earlier
		// one (:351-367) ─────────────────────────────────────────────────────
		if wasm := manifest.Artifacts.Wasm; wasm != nil {
			ref := server.PluginRef{
				Name: manifest.Name, Version: install.Version,
				ManifestDigest: install.ManifestDigest, WasmDigest: wasm.Digest,
				GrantedCaps:      parseJSONStringArray(install.GrantedCapsJSON),
				AllowPermissions: install.AllowPermissions,
			}
			filtered := opts.Plugins[:0:0]
			for _, existing := range opts.Plugins {
				if existing.Name != ref.Name {
					filtered = append(filtered, existing)
				}
			}
			opts.Plugins = append(filtered, ref)
		}
	}
	return nil
}
