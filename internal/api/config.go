package api

// Org- and project-scoped configuration CRUD (agents / skills / mcp / context
// / hooks / env) plus the single-row model-params upsert, ported from the BFF
// (web/apps/bff/src/routes/config.ts):
//
//	Org:     GET|POST     /api/orgs/{org}/config/<kind>
//	         PATCH|DELETE /api/orgs/{org}/config/<kind>/{cid}
//	Project: GET|POST     /api/projects/{id}/config/<kind>
//	         PATCH|DELETE /api/projects/{id}/config/<kind>/{cid}
//	Model:   GET|PUT      /api/orgs/{org}/config/model, /api/projects/{id}/config/model
//
// Authz (config.ts:12-15): GET requires membership (404 if not a member);
// POST/PATCH/PUT/DELETE require a manager (owner/admin) → 403. Rows are
// always scoped by (scope, owner_id) so one scope can never touch another's.
//
// Secret env values are encrypted at rest with AES-256-GCM (crypto.go) and
// are write-only toward the browser: read responses carry value="" plus
// hasValue (config.ts:263-275).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
)

// ── body-field validators (the hand-rolled Zod equivalents) ──────────────────

func fieldString(body map[string]any, key string, min1 bool) (string, bool) {
	v, ok := body[key].(string)
	if !ok || (min1 && v == "") {
		return "", false
	}
	return v, true
}

func fieldBool(body map[string]any, key string) (bool, bool) {
	v, ok := body[key].(bool)
	return v, ok
}

// fieldStringArray requires body[key] to be an array of strings.
func fieldStringArray(body map[string]any, key string) ([]string, bool) {
	raw, ok := body[key].([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, el := range raw {
		s, ok := el.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// fieldInt requires a non-negative JSON integer (Zod z.number().int().min(0)).
func fieldInt(body map[string]any, key string) (int64, bool) {
	f, ok := body[key].(float64)
	if !ok || f < 0 || f != math.Trunc(f) {
		return 0, false
	}
	return int64(f), true
}

func jsonArrayString(v []string) string {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// validEfforts is the contract EffortSchema (index.ts:189).
var validEfforts = map[string]bool{
	"": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// hookEvents is the contract HookEventSchema (index.ts:298-305).
var hookEvents = map[string]bool{
	"PreToolUse": true, "PostToolUse": true, "SessionStart": true,
	"SessionEnd": true, "PreCompact": true, "PostCompact": true,
}

// ── kind descriptors (config.ts:91-285 KINDS) ────────────────────────────────
//
// Rows travel as map[column]any: cols lists the data columns after the shared
// id/scope/owner_id/enabled prefix; the per-kind funcs translate between
// bodies, columns, and DTOs.

type configKind struct {
	kind  string // route segment
	table string
	cols  []string
	// parseCreate validates a create body → column map (nil on failure).
	// enabledRequired mirrors Zod: every Create*Schema requires `enabled`
	// EXCEPT env (EnvVarSchema has no enabled field; config.ts:341-344
	// defaulted it to true).
	enabledRequired bool
	parseCreate     func(a *API, body map[string]any) map[string]any
	// patchColumns applies a partial PATCH body (excluding enabled).
	patchColumns func(a *API, body map[string]any) map[string]any
	// toDTO maps a row (id/scope/enabled + cols) to the contract DTO.
	toDTO func(row map[string]any) map[string]any
}

// rowStr / rowBool read scanned columns (SQLite/pgx both hand back string and
// int64 for TEXT/INTEGER).
func rowStr(row map[string]any, col string) string {
	s, _ := row[col].(string)
	return s
}

func rowNullStr(row map[string]any, col string) *string {
	if s, ok := row[col].(string); ok {
		return &s
	}
	return nil
}

func rowBool(row map[string]any, col string) bool {
	switch v := row[col].(type) {
	case int64:
		return v != 0
	case int:
		return v != 0 // freshly-built rows carry boolInt() values
	case bool:
		return v
	}
	return false
}

var configKinds = []configKind{
	{
		kind: "agents", table: "config_agent",
		cols:            []string{"name", "description", "prompt", "model"},
		enabledRequired: true,
		parseCreate: func(_ *API, b map[string]any) map[string]any {
			name, ok1 := fieldString(b, "name", true)
			desc, ok2 := fieldString(b, "description", false)
			prompt, ok3 := fieldString(b, "prompt", false)
			if !ok1 || !ok2 || !ok3 {
				return nil
			}
			cols := map[string]any{"name": name, "description": desc, "prompt": prompt, "model": nil}
			if m, ok := fieldString(b, "model", false); ok {
				cols["model"] = m
			} else if _, present := b["model"]; present {
				return nil
			}
			return cols
		},
		patchColumns: func(_ *API, b map[string]any) map[string]any {
			out := map[string]any{}
			for _, key := range []string{"name", "description", "prompt"} {
				if v, ok := fieldString(b, key, false); ok {
					out[key] = v
				}
			}
			if _, present := b["model"]; present {
				if v, ok := fieldString(b, "model", false); ok {
					out["model"] = v
				} else {
					out["model"] = nil
				}
			}
			return out
		},
		toDTO: func(row map[string]any) map[string]any {
			dto := map[string]any{
				"id": rowStr(row, "id"), "scope": rowStr(row, "scope"),
				"name": rowStr(row, "name"), "description": rowStr(row, "description"),
				"prompt": rowStr(row, "prompt"), "enabled": rowBool(row, "enabled"),
			}
			if m := rowNullStr(row, "model"); m != nil {
				dto["model"] = *m
			}
			return dto
		},
	},
	{
		kind: "skills", table: "config_skill",
		cols:            []string{"name", "description", "body", "agent", "allowed_tools"},
		enabledRequired: true,
		parseCreate: func(_ *API, b map[string]any) map[string]any {
			name, ok1 := fieldString(b, "name", true)
			desc, ok2 := fieldString(b, "description", false)
			bodyStr, ok3 := fieldString(b, "body", false)
			if !ok1 || !ok2 || !ok3 {
				return nil
			}
			cols := map[string]any{"name": name, "description": desc, "body": bodyStr, "agent": nil, "allowed_tools": nil}
			if v, ok := fieldString(b, "agent", false); ok {
				cols["agent"] = v
			} else if _, present := b["agent"]; present {
				return nil
			}
			if _, present := b["allowedTools"]; present {
				tools, ok := fieldStringArray(b, "allowedTools")
				if !ok {
					return nil
				}
				cols["allowed_tools"] = jsonArrayString(tools)
			}
			return cols
		},
		patchColumns: func(_ *API, b map[string]any) map[string]any {
			out := map[string]any{}
			for _, key := range []string{"name", "description", "body"} {
				if v, ok := fieldString(b, key, false); ok {
					out[key] = v
				}
			}
			if _, present := b["agent"]; present {
				if v, ok := fieldString(b, "agent", false); ok {
					out["agent"] = v
				} else {
					out["agent"] = nil
				}
			}
			if _, present := b["allowedTools"]; present {
				if tools, ok := fieldStringArray(b, "allowedTools"); ok {
					out["allowed_tools"] = jsonArrayString(tools)
				} else {
					out["allowed_tools"] = nil
				}
			}
			return out
		},
		toDTO: func(row map[string]any) map[string]any {
			dto := map[string]any{
				"id": rowStr(row, "id"), "scope": rowStr(row, "scope"),
				"name": rowStr(row, "name"), "description": rowStr(row, "description"),
				"body": rowStr(row, "body"), "enabled": rowBool(row, "enabled"),
			}
			if v := rowNullStr(row, "agent"); v != nil {
				dto["agent"] = *v
			}
			if v := rowNullStr(row, "allowed_tools"); v != nil {
				dto["allowedTools"] = parseJSONStringArray(*v)
			}
			return dto
		},
	},
	{
		kind: "mcp", table: "config_mcp",
		cols:            []string{"name", "command", "args", "env_keys"},
		enabledRequired: true,
		parseCreate: func(_ *API, b map[string]any) map[string]any {
			name, ok1 := fieldString(b, "name", true)
			command, ok2 := fieldString(b, "command", true)
			args, ok3 := fieldStringArray(b, "args")
			envKeys, ok4 := fieldStringArray(b, "envKeys")
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return nil
			}
			return map[string]any{
				"name": name, "command": command,
				"args": jsonArrayString(args), "env_keys": jsonArrayString(envKeys),
			}
		},
		patchColumns: func(_ *API, b map[string]any) map[string]any {
			out := map[string]any{}
			if v, ok := fieldString(b, "name", false); ok {
				out["name"] = v
			}
			if v, ok := fieldString(b, "command", false); ok {
				out["command"] = v
			}
			if _, present := b["args"]; present {
				v, _ := fieldStringArray(b, "args")
				out["args"] = jsonArrayString(v)
			}
			if _, present := b["envKeys"]; present {
				v, _ := fieldStringArray(b, "envKeys")
				out["env_keys"] = jsonArrayString(v)
			}
			return out
		},
		toDTO: func(row map[string]any) map[string]any {
			return map[string]any{
				"id": rowStr(row, "id"), "scope": rowStr(row, "scope"),
				"name": rowStr(row, "name"), "command": rowStr(row, "command"),
				"args":    parseJSONStringArray(rowStr(row, "args")),
				"envKeys": parseJSONStringArray(rowStr(row, "env_keys")),
				"enabled": rowBool(row, "enabled"),
			}
		},
	},
	{
		kind: "context", table: "config_context",
		cols:            []string{"name", "body"},
		enabledRequired: true,
		parseCreate: func(_ *API, b map[string]any) map[string]any {
			name, ok1 := fieldString(b, "name", true)
			bodyStr, ok2 := fieldString(b, "body", false)
			if !ok1 || !ok2 {
				return nil
			}
			return map[string]any{"name": name, "body": bodyStr}
		},
		patchColumns: func(_ *API, b map[string]any) map[string]any {
			out := map[string]any{}
			if v, ok := fieldString(b, "name", false); ok {
				out["name"] = v
			}
			if v, ok := fieldString(b, "body", false); ok {
				out["body"] = v
			}
			return out
		},
		toDTO: func(row map[string]any) map[string]any {
			return map[string]any{
				"id": rowStr(row, "id"), "scope": rowStr(row, "scope"),
				"name": rowStr(row, "name"), "body": rowStr(row, "body"),
				"enabled": rowBool(row, "enabled"),
			}
		},
	},
	{
		kind: "hooks", table: "config_hook",
		cols:            []string{"name", "event", "command", "matcher"},
		enabledRequired: true,
		parseCreate: func(_ *API, b map[string]any) map[string]any {
			name, ok1 := fieldString(b, "name", true)
			event, ok2 := fieldString(b, "event", false)
			command, ok3 := fieldString(b, "command", true)
			if !ok1 || !ok2 || !ok3 || !hookEvents[event] {
				return nil
			}
			cols := map[string]any{"name": name, "event": event, "command": command, "matcher": nil}
			if v, ok := fieldString(b, "matcher", false); ok {
				cols["matcher"] = v
			} else if _, present := b["matcher"]; present {
				return nil
			}
			return cols
		},
		patchColumns: func(_ *API, b map[string]any) map[string]any {
			out := map[string]any{}
			if v, ok := fieldString(b, "name", false); ok {
				out["name"] = v
			}
			if v, ok := fieldString(b, "event", false); ok {
				out["event"] = v
			}
			if v, ok := fieldString(b, "command", false); ok {
				out["command"] = v
			}
			if _, present := b["matcher"]; present {
				if v, ok := fieldString(b, "matcher", false); ok {
					out["matcher"] = v
				} else {
					out["matcher"] = nil
				}
			}
			return out
		},
		toDTO: func(row map[string]any) map[string]any {
			dto := map[string]any{
				"id": rowStr(row, "id"), "scope": rowStr(row, "scope"),
				"name": rowStr(row, "name"), "event": rowStr(row, "event"),
				"command": rowStr(row, "command"), "enabled": rowBool(row, "enabled"),
			}
			if v := rowNullStr(row, "matcher"); v != nil {
				dto["matcher"] = *v
			}
			return dto
		},
	},
	{
		kind: "env", table: "config_env",
		cols:            []string{"key", "value_enc", "secret"},
		enabledRequired: false, // EnvVarSchema has no enabled field
		parseCreate: func(a *API, b map[string]any) map[string]any {
			key, ok1 := fieldString(b, "key", true)
			value, ok2 := fieldString(b, "value", false)
			secret, ok3 := fieldBool(b, "secret")
			if !ok1 || !ok2 || !ok3 {
				return nil
			}
			stored := value
			if secret {
				enc, err := a.crypto.Encrypt(value)
				if err != nil {
					return nil
				}
				stored = enc
			}
			return map[string]any{"key": key, "value_enc": stored, "secret": boolInt(secret)}
		},
		// Only key + secret map here; a value change needs the CURRENT row's
		// secret flag, so the PATCH handler does it (config.ts:277-284,380-386).
		patchColumns: func(_ *API, b map[string]any) map[string]any {
			out := map[string]any{}
			if v, ok := fieldString(b, "key", false); ok {
				out["key"] = v
			}
			if v, ok := fieldBool(b, "secret"); ok {
				out["secret"] = boolInt(v)
			}
			return out
		},
		// Secrets are write-only: value="" + hasValue (config.ts:263-275).
		toDTO: func(row map[string]any) map[string]any {
			secret := rowBool(row, "secret")
			stored := rowStr(row, "value_enc")
			value := stored
			if secret {
				value = ""
			}
			return map[string]any{
				"id": rowStr(row, "id"), "scope": rowStr(row, "scope"),
				"key": rowStr(row, "key"), "value": value,
				"secret": secret, "hasValue": stored != "",
			}
		},
	},
}

// ── shared scope resolution (config.ts:493-531) ──────────────────────────────

type scopeCtx struct {
	Scope   string
	OwnerID string
	Manager bool
}

func (a *API) resolveConfigScope(ctx context.Context, accountID, scope, param string) (*scopeCtx, error) {
	if scope == "org" {
		org, role, err := a.resolveOrg(ctx, accountID, param)
		if err != nil || org == nil {
			return nil, err
		}
		return &scopeCtx{Scope: "org", OwnerID: org.ID, Manager: isManager(role)}, nil
	}
	p, role, err := a.resolveProject(ctx, accountID, param)
	if err != nil || p == nil {
		return nil, err
	}
	return &scopeCtx{Scope: "project", OwnerID: p.ID, Manager: isManager(role)}, nil
}

// resolveConfigRequest resolves the scope and (for mutations) the manager
// gate, writing the error response itself; nil means "already answered".
func (a *API) resolveConfigRequest(w http.ResponseWriter, r *http.Request, scope, paramName string, mutation bool) *scopeCtx {
	ctx := r.Context()
	sc, err := a.resolveConfigScope(ctx, AccountFrom(ctx).ID, scope, r.PathValue(paramName))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "scope lookup failed")
		return nil
	}
	if sc == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return nil
	}
	if mutation && !sc.Manager {
		writeError(w, http.StatusForbidden, "forbidden")
		return nil
	}
	return sc
}

// ── generic row plumbing ──────────────────────────────────────────────────────

// scanConfigRows reads id/scope/enabled + the kind's data columns into maps.
func (a *API) scanConfigRows(ctx context.Context, desc configKind, where string, args ...any) ([]map[string]any, error) {
	q := `SELECT id, scope, enabled, ` + strings.Join(desc.cols, ", ") +
		` FROM ` + desc.table + ` WHERE ` + where
	rows, err := a.db.QueryContext(ctx, a.db.Rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		dest := make([]any, 3+len(desc.cols))
		for i := range dest {
			dest[i] = new(any)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := map[string]any{
			"id":      *dest[0].(*any),
			"scope":   *dest[1].(*any),
			"enabled": *dest[2].(*any),
		}
		for i, col := range desc.cols {
			row[col] = *dest[3+i].(*any)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func decodeBodyMap(r *http.Request) map[string]any {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		return map[string]any{}
	}
	return body
}

// ── kind handlers ─────────────────────────────────────────────────────────────

// handleConfigList is GET .../config/<kind> (config.ts:316-330).
func (a *API) handleConfigList(desc configKind, scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc := a.resolveConfigRequest(w, r, scope, paramName, false)
		if sc == nil {
			return
		}
		rows, err := a.scanConfigRows(r.Context(), desc, `scope = ? AND owner_id = ?`, sc.Scope, sc.OwnerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "config lookup failed")
			return
		}
		out := []map[string]any{}
		for _, row := range rows {
			out = append(out, desc.toDTO(row))
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleConfigCreate is POST .../config/<kind> (config.ts:333-354).
func (a *API) handleConfigCreate(desc configKind, scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc := a.resolveConfigRequest(w, r, scope, paramName, true)
		if sc == nil {
			return
		}
		body := decodeBodyMap(r)
		enabled := true
		if v, ok := fieldBool(body, "enabled"); ok {
			enabled = v
		} else if desc.enabledRequired {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		cols := desc.parseCreate(a, body)
		if cols == nil {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		id := newID()
		names := append([]string{"id", "scope", "owner_id", "enabled"}, desc.cols...)
		args := []any{id, sc.Scope, sc.OwnerID, boolInt(enabled)}
		for _, col := range desc.cols {
			args = append(args, cols[col])
		}
		if _, err := a.db.ExecContext(r.Context(), a.db.Rebind(
			`INSERT INTO `+desc.table+` ("`+strings.Join(names, `", "`)+`") VALUES (`+placeholders(len(names))+`)`),
			args...); err != nil {
			writeError(w, http.StatusInternalServerError, "config insert failed")
			return
		}
		row := map[string]any{"id": id, "scope": sc.Scope, "enabled": int64(boolInt(enabled))}
		for _, col := range desc.cols {
			row[col] = cols[col]
		}
		writeJSON(w, http.StatusCreated, desc.toDTO(row))
	}
}

// handleConfigPatch is PATCH .../config/<kind>/{cid} (config.ts:357-397).
func (a *API) handleConfigPatch(desc configKind, scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc := a.resolveConfigRequest(w, r, scope, paramName, true)
		if sc == nil {
			return
		}
		cid := r.PathValue("cid")
		rows, err := a.scanConfigRows(r.Context(), desc, `id = ? AND owner_id = ?`, cid, sc.OwnerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "config lookup failed")
			return
		}
		if len(rows) == 0 {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		cur := rows[0]
		body := decodeBodyMap(r)
		updates := desc.patchColumns(a, body)
		if v, ok := fieldBool(body, "enabled"); ok {
			updates["enabled"] = boolInt(v)
		}
		// env: keep the stored value and the secret flag consistent.
		if desc.kind == "env" {
			curSecret := rowBool(cur, "secret")
			newSecret, secretChanged := fieldBool(body, "secret")
			effective := curSecret
			if secretChanged {
				effective = newSecret
			}
			if value, ok := fieldString(body, "value", false); ok {
				// A provided value is (re)encrypted under the EFFECTIVE flag —
				// the body's if present, else the current row's
				// (config.ts:378-386).
				stored := value
				if effective {
					enc, err := a.crypto.Encrypt(value)
					if err != nil {
						writeError(w, http.StatusInternalServerError, "encrypt failed")
						return
					}
					stored = enc
				}
				updates["value_enc"] = stored
			} else if secretChanged && newSecret != curSecret {
				// Flag flip WITHOUT a value: re-code the stored value so the
				// flag and the stored form cannot desync — otherwise plaintext
				// gets served as ciphertext to Decrypt (assembly breaks) or
				// ciphertext gets exposed as the plain value. The BFF carried
				// this same latent bug (config.ts:378-386 only handled bodies
				// with a value); fixed here rather than ported.
				//
				// The recode is self-healing for rows already desynced by the
				// pre-fix bug: whether the STORED form is encrypted is decided
				// by whether it decrypts under our key (AES-GCM auth makes a
				// false positive cryptographically implausible), not by the
				// possibly-wrong current flag. So ciphertext-marked-plain is
				// not double-encrypted and plaintext-marked-secret passes
				// through instead of failing the whole PATCH.
				if stored := rowStr(cur, "value_enc"); stored != "" {
					dec, decErr := a.crypto.Decrypt(stored)
					isEncrypted := decErr == nil
					recoded := stored
					if newSecret && !isEncrypted {
						enc, err := a.crypto.Encrypt(stored)
						if err != nil {
							writeError(w, http.StatusInternalServerError, "encrypt failed")
							return
						}
						recoded = enc
					} else if !newSecret && isEncrypted {
						recoded = dec
					}
					updates["value_enc"] = recoded
				}
			}
		}
		if len(updates) > 0 {
			set := make([]string, 0, len(updates))
			args := make([]any, 0, len(updates)+2)
			for col, v := range updates {
				set = append(set, `"`+col+`" = ?`)
				args = append(args, v)
			}
			args = append(args, cid, sc.OwnerID)
			if _, err := a.db.ExecContext(r.Context(), a.db.Rebind(
				`UPDATE `+desc.table+` SET `+strings.Join(set, ", ")+` WHERE id = ? AND owner_id = ?`),
				args...); err != nil {
				writeError(w, http.StatusInternalServerError, "config update failed")
				return
			}
		}
		merged := cur
		for col, v := range updates {
			merged[col] = v
		}
		writeJSON(w, http.StatusOK, desc.toDTO(merged))
	}
}

// handleConfigDelete is DELETE .../config/<kind>/{cid} (config.ts:400-414);
// idempotent.
func (a *API) handleConfigDelete(desc configKind, scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc := a.resolveConfigRequest(w, r, scope, paramName, true)
		if sc == nil {
			return
		}
		if _, err := a.db.ExecContext(r.Context(), a.db.Rebind(
			`DELETE FROM `+desc.table+` WHERE id = ? AND owner_id = ?`),
			r.PathValue("cid"), sc.OwnerID); err != nil {
			writeError(w, http.StatusInternalServerError, "config delete failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// ── model params (single upsert row per scope; config.ts:417-490) ────────────

// modelParamsDTO is the contract ModelParamsSchema (index.ts:334-340).
type modelParamsDTO struct {
	Model         string `json:"model"`
	Effort        string `json:"effort"`
	MaxSteps      int64  `json:"maxSteps"`
	ContextBudget int64  `json:"contextBudget"`
	PlanMode      bool   `json:"planMode"`
}

// defaultModelParams mirrors DEFAULT_MODEL_PARAMS (config.ts:289-295).
var defaultModelParams = modelParamsDTO{Model: "claude-opus-4-8"}

func (a *API) handleModelParamsGet(scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc := a.resolveConfigRequest(w, r, scope, paramName, false)
		if sc == nil {
			return
		}
		var dto modelParamsDTO
		var planMode int64
		err := a.db.QueryRowContext(r.Context(), a.db.Rebind(
			`SELECT model, effort, max_steps, context_budget, plan_mode
			 FROM config_model_params WHERE scope = ? AND owner_id = ? LIMIT 1`),
			sc.Scope, sc.OwnerID,
		).Scan(&dto.Model, &dto.Effort, &dto.MaxSteps, &dto.ContextBudget, &planMode)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusOK, defaultModelParams)
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "model params lookup failed")
			return
		}
		dto.PlanMode = planMode != 0
		writeJSON(w, http.StatusOK, dto)
	}
}

func (a *API) handleModelParamsPut(scope, paramName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc := a.resolveConfigRequest(w, r, scope, paramName, true)
		if sc == nil {
			return
		}
		body := decodeBodyMap(r)
		model, ok1 := fieldString(body, "model", false)
		effort, ok2 := fieldString(body, "effort", false)
		maxSteps, ok3 := fieldInt(body, "maxSteps")
		contextBudget, ok4 := fieldInt(body, "contextBudget")
		planMode, ok5 := fieldBool(body, "planMode")
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !validEfforts[effort] {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		res, err := a.db.ExecContext(r.Context(), a.db.Rebind(
			`UPDATE config_model_params SET model = ?, effort = ?, max_steps = ?, context_budget = ?, plan_mode = ?
			 WHERE scope = ? AND owner_id = ?`),
			model, effort, maxSteps, contextBudget, boolInt(planMode), sc.Scope, sc.OwnerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "model params update failed")
			return
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if _, err := a.db.ExecContext(r.Context(), a.db.Rebind(
				`INSERT INTO config_model_params (id, scope, owner_id, model, effort, max_steps, context_budget, plan_mode)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
				newID(), sc.Scope, sc.OwnerID, model, effort, maxSteps, contextBudget, boolInt(planMode),
			); err != nil {
				writeError(w, http.StatusInternalServerError, "model params insert failed")
				return
			}
		}
		writeJSON(w, http.StatusOK, modelParamsDTO{
			Model: model, Effort: effort, MaxSteps: maxSteps,
			ContextBudget: contextBudget, PlanMode: planMode,
		})
	}
}

// registerConfigRoutes mounts the kind sub-routes + model params for one
// scope (config.ts mountScope).
func (a *API) registerConfigRoutes(authed func(pattern string, h http.HandlerFunc), base, scope, paramName string) {
	for _, desc := range configKinds {
		authed("GET "+base+"/config/"+desc.kind, a.handleConfigList(desc, scope, paramName))
		authed("POST "+base+"/config/"+desc.kind, a.handleConfigCreate(desc, scope, paramName))
		authed("PATCH "+base+"/config/"+desc.kind+"/{cid}", a.handleConfigPatch(desc, scope, paramName))
		authed("DELETE "+base+"/config/"+desc.kind+"/{cid}", a.handleConfigDelete(desc, scope, paramName))
	}
	authed("GET "+base+"/config/model", a.handleModelParamsGet(scope, paramName))
	authed("PUT "+base+"/config/model", a.handleModelParamsPut(scope, paramName))
}
